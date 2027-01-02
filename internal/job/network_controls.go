package job

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"downloader/internal/networkpolicy"
	appsettings "downloader/internal/settings"
	"downloader/internal/sysproxy"
)

type NetworkLimitUpdate struct {
	DownloadLimitBytesPerSecond *int64 `json:"downloadLimitBytesPerSecond,omitempty"`
	UploadLimitBytesPerSecond   *int64 `json:"uploadLimitBytesPerSecond,omitempty"`
}

func (m *Manager) CapabilityProfiles() map[string]networkpolicy.JobCapabilities {
	result := make(map[string]networkpolicy.JobCapabilities, 3)
	for kind, engineName := range map[string]string{
		TypeDownload: m.directEngineName(), TypeMedia: "ytdlp", TypeTorrent: m.torrentEngineName(),
	} {
		if engine, ok := m.engines.Get(engineName); ok {
			result[kind] = networkpolicy.ProjectCapabilities(engine.Capabilities(), true)
		}
	}
	return result
}

// directEngineName is the engine new plain HTTP(S) downloads use.
func (m *Manager) directEngineName() string {
	if namer, ok := m.engines.(directEngineNamer); ok {
		return namer.DirectEngineName()
	}
	return "aria2"
}

// checkEngineChoice refuses an unknown engine for a download. "" leaves the choice to the settings.
func checkEngineChoice(choice string) error {
	if !networkpolicy.ValidDirectEngine(choice) {
		return &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("unknown download engine %q: use %q or %q",
			choice, networkpolicy.DirectEngineNative, networkpolicy.DirectEngineAria2)}
	}
	return nil
}

// engineFor is the engine for a new download of source. The choice counts only for plain web links.
func (m *Manager) engineFor(source, choice string) string {
	if chooser, ok := m.engines.(directEngineChooser); ok && choice != "" {
		return chooser.DetectWith(source, choice)
	}
	return m.engines.Detect(source)
}

func (m *Manager) engineCanBeChosen(source string) bool {
	if _, err := parseLink(strings.TrimSpace(source)); err != nil {
		return false
	}
	return m.engineFor(source, networkpolicy.DirectEngineAria2) != m.engineFor(source, networkpolicy.DirectEngineNative)
}

// ResolveCapabilities returns what all sources support together when they are added with the chosen engine.
func (m *Manager) ResolveCapabilities(sources []string, engineChoice string) (networkpolicy.JobCapabilities, error) {
	if err := checkEngineChoice(engineChoice); err != nil {
		return networkpolicy.JobCapabilities{}, err
	}
	items := make([]networkpolicy.JobCapabilities, 0, len(sources))
	directLinks := 0
	for _, source := range sources {
		if m.engineCanBeChosen(source) {
			directLinks++
		}
		engineName := m.engineFor(source, engineChoice)
		if engine, ok := m.engines.Get(engineName); ok {
			items = append(items, networkpolicy.ProjectCapabilities(engine.Capabilities(), true))
		}
	}
	result := networkpolicy.IntersectCapabilities(items)
	result.DirectLinks = directLinks
	return result, nil
}

func (m *Manager) JobCapabilities(ctx context.Context, id string) (networkpolicy.JobCapabilities, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return networkpolicy.JobCapabilities{}, err
	}
	engine, ok := m.engines.Get(j.Engine)
	if !ok {
		return networkpolicy.JobCapabilities{}, &AppError{Code: ErrEngineError, Message: "engine not available"}
	}
	mutable := j.Status == StatusQueued || j.Status == StatusDownloading || j.Status == StatusPaused || j.Status == StatusSeeding || j.Status == StatusAwaitingSelection
	result := networkpolicy.ProjectCapabilities(engine.Capabilities(), mutable)
	result.Pause.MutableNow = j.Status == StatusDownloading || j.Status == StatusSeeding
	if j.MediaInfo != nil && j.MediaInfo.IsLive {
		result.Pause = networkpolicy.CapabilityState{Reason: "a live stream cannot be continued where it stopped"}
	}
	result.Resume.MutableNow = j.Status == StatusPaused
	result.Retry.MutableNow = j.Status == StatusFailed
	return result, nil
}

// runtimePolicyForJob is the policy a job starts or continues with, taken from the job and the current Settings.
func (m *Manager) runtimePolicyForJob(ctx context.Context, j *Job) (*networkpolicy.RuntimePolicy, error) {
	if m.settings == nil {
		runtime := networkpolicy.RuntimePolicy{HeaderValues: map[string]string{}}
		if known := j.RuntimeNetworkPolicy(); known != nil {
			runtime = *known
		}
		runtime.Policy = j.NetworkPolicy
		return &runtime, nil
	}
	runtime, err := m.settings.RuntimePolicyForJob(ctx, j.ID, j.NetworkPolicy)
	if err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: "the network settings could not be read: " + err.Error()}
	}
	return runtime, nil
}

// What the user can do when aria2 cannot use the proxy of a download. %s is what aria2 can use.
const (
	proxyAdviceChosenEngine   = "Choose the built-in engine for this download, or use %s."
	proxyAdviceSettingsEngine = "Choose the built-in engine in Settings > Direct Downloads, or use %s."
	proxyAdviceExistingJob    = "Use %s, or add the link again with the built-in engine." // a job keeps its engine
	proxyAdviceOwnProxy       = "This download has its own proxy choice. Add the link again with the built-in engine, or with %s."
)

// windowsProxy finds the proxy that is set in Windows. Tests replace it.
var windowsProxy = sysproxy.Proxy

// windowsProxyTime is how long Windows may take to find it. A script whose server does not answer takes half a minute.
const windowsProxyTime = 40 * time.Second

// checkProxySupport refuses a proxy that the engine cannot use for a download of source. aria2 would silently connect
// without the proxy that is set in Windows.
func checkProxySupport(ctx context.Context, engineName string, engine IEngine, proxy networkpolicy.ProxyPolicy, source, advice string) error {
	if engineName == string(EngineFamilyAria2) && proxy.Mode == networkpolicy.ProxyModeSystem {
		limited, cancel := context.WithTimeout(ctx, windowsProxyTime)
		defer cancel()
		req, err := http.NewRequestWithContext(limited, http.MethodGet, source, nil)
		if err != nil {
			return &AppError{Code: ErrInvalidURL, Message: "the link is not valid"}
		}
		found, err := windowsProxy(req)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			return &AppError{Code: ErrInvalidProxyConfiguration, Message: "GoDownloader could not find out whether a proxy is set in Windows, and aria2 would not use it. " +
				fmt.Sprintf(advice, "another proxy setting")}
		case found != nil:
			return &AppError{Code: ErrInvalidProxyConfiguration, Message: "aria2 does not use the proxy that is set in Windows. " +
				fmt.Sprintf(advice, "another proxy setting")}
		}
	}
	supported := engine.Capabilities().ProxyProtocols
	if proxy.Mode != networkpolicy.ProxyModeCustom || len(supported) == 0 || slices.Contains(supported, proxy.Protocol) {
		return nil
	}
	if isTorrentEngine(engineName) {
		return &AppError{Code: ErrInvalidProxyConfiguration, Message: "Torrents work only with HTTP and SOCKS5 proxies. Choose another proxy for the torrent or in Settings > Network."}
	}
	return &AppError{Code: ErrInvalidProxyConfiguration, Message: engineDisplayName(engineName) + " supports only HTTP proxies. " +
		fmt.Sprintf(advice, "an HTTP proxy")}
}

// globalDownloadLimit is the limit for all downloads together, 0 when there is none or Settings cannot be read.
func (m *Manager) globalDownloadLimit(ctx context.Context) int64 {
	if m.settings == nil {
		return 0
	}
	st, err := m.settings.GetSettings(ctx)
	if err != nil {
		return 0
	}
	return st.Network.GlobalDownloadLimitBytesPerSecond
}

// setEffectiveLimits derives the limits the engine gets from the job's own limits and the global one.
func setEffectiveLimits(j *Job, globalLimit int64) {
	j.EffectiveDownloadLimitBytesPerSecond = networkpolicy.EffectiveLimit(globalLimit, j.NetworkPolicy.DownloadLimitBytesPerSecond)
	j.EffectiveUploadLimitBytesPerSecond = j.NetworkPolicy.UploadLimitBytesPerSecond
}

func (m *Manager) prepareNetworkDispatch(ctx context.Context, j *Job, engine IEngine) error {
	runtime, err := m.runtimePolicyForJob(ctx, j)
	if err != nil {
		return err
	}
	advice := proxyAdviceExistingJob
	if !j.NetworkPolicy.Inherits(networkpolicy.PartProxy) {
		advice = proxyAdviceOwnProxy // Settings > Network does not change it
	}
	if err := checkProxySupport(ctx, j.Engine, engine, runtime.Policy.Proxy, j.Source, advice); err != nil {
		return err
	}
	setEffectiveLimits(j, m.globalDownloadLimit(ctx))
	runtime.Policy.DownloadLimitBytesPerSecond = j.EffectiveDownloadLimitBytesPerSecond
	j.SetRuntimeNetworkPolicy(runtime)
	if receiver, ok := engine.(ITorrentPolicyReceiver); ok {
		if err := receiver.SetTorrentPolicy(ctx, j.ID, runtime); err != nil {
			return fmt.Errorf("the network settings could not be applied to the torrent: %w", err)
		}
	}

	m.forgetGlobalLimit(j.Engine) // the program could have been restarted since
	if err := m.applyGlobalLimit(ctx, j.Engine, engine); err != nil {
		if IsEngineUnavailable(err) {
			// OBS-1: keep the error chain so the scheduler holds the engine instead of failing the job.
			return fmt.Errorf("failed to apply global download limit: %w", err)
		}
		// Keep the engine's reason (e.g. aria2 unreachable or rejecting the RPC secret); it never carries secrets.
		return &AppError{Code: ErrNetworkSettingApplicationFailed, Message: fmt.Sprintf("failed to apply global download limit: %v", err)}
	}
	return nil
}

// applyGlobalLimit gives an engine that supports it the limit for all of its downloads together.
func (m *Manager) applyGlobalLimit(ctx context.Context, name string, engine IEngine) error {
	controller, ok := engine.(IGlobalDownloadLimitController)
	if !ok || m.settings == nil {
		return nil
	}
	st, err := m.settings.GetSettings(ctx)
	if err != nil {
		return nil // unknown for the moment; the reconciler applies it later
	}
	limit := st.Network.GlobalDownloadLimitBytesPerSecond
	return m.applyCachedLimit("global:"+name, limit, func() error {
		return controller.SetGlobalDownloadLimit(ctx, limit)
	})
}

// forgetGlobalLimit has the limit for all downloads sent to the engine again. A restarted aria2 does not have it.
func (m *Manager) forgetGlobalLimit(engine string) {
	m.mu.Lock()
	delete(m.appliedLimits, "global:"+engine)
	m.mu.Unlock()
}

func (m *Manager) applyCachedLimit(key string, value int64, apply func() error) error {
	m.mu.RLock()
	last, exists := m.appliedLimits[key]
	m.mu.RUnlock()
	if exists && last == value {
		return nil
	}
	return m.applyLimit(key, value, apply)
}

// applyLimit sends a limit even when the engine should have it already. A failure leaves the remembered one as it is.
func (m *Manager) applyLimit(key string, value int64, apply func() error) error {
	if err := apply(); err != nil {
		return err
	}
	m.mu.Lock()
	m.appliedLimits[key] = value
	m.mu.Unlock()
	return nil
}

func (m *Manager) applyJobLimits(ctx context.Context, j *Job, engine IEngine, force bool) error {
	if controller, ok := engine.(IDownloadLimitController); ok && j.EngineID != "" {
		key := "download:" + j.Engine + ":" + j.ID
		if force {
			m.mu.Lock()
			delete(m.appliedLimits, key)
			m.mu.Unlock()
		}
		if err := m.applyCachedLimit(key, j.EffectiveDownloadLimitBytesPerSecond, func() error {
			return controller.SetDownloadLimit(ctx, j, j.EffectiveDownloadLimitBytesPerSecond)
		}); err != nil {
			return err
		}
	}
	if controller, ok := engine.(IUploadLimitController); ok && j.EngineID != "" {
		key := "upload:" + j.Engine + ":" + j.ID
		if force {
			m.mu.Lock()
			delete(m.appliedLimits, key)
			m.mu.Unlock()
		}
		if err := m.applyCachedLimit(key, j.EffectiveUploadLimitBytesPerSecond, func() error {
			return controller.SetUploadLimit(ctx, j, j.EffectiveUploadLimitBytesPerSecond)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) UpdateNetworkLimits(ctx context.Context, id string, update NetworkLimitUpdate) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}
	if update.DownloadLimitBytesPerSecond == nil && update.UploadLimitBytesPerSecond == nil {
		return nil, &AppError{Code: ErrInvalidNetworkPolicy, Message: "at least one limit is required"}
	}
	for _, limit := range []*int64{update.DownloadLimitBytesPerSecond, update.UploadLimitBytesPerSecond} {
		if limit == nil {
			continue
		}
		if err := networkpolicy.ValidateBandwidth(*limit); err != nil {
			return nil, &AppError{Code: ErrInvalidNetworkPolicy, Message: err.Error()}
		}
	}
	engine, ok := m.engines.Get(j.Engine)
	if !ok {
		return nil, &AppError{Code: ErrEngineError, Message: "engine not available"}
	}
	capabilities := engine.Capabilities()
	if update.DownloadLimitBytesPerSecond != nil && !capabilities.PerJobDownloadLimit {
		return nil, &AppError{Code: ErrCapabilityNotSupported, Message: "per-job download limits are unsupported"}
	}
	if update.UploadLimitBytesPerSecond != nil && !capabilities.PerJobUploadLimit {
		return nil, &AppError{Code: ErrCapabilityNotSupported, Message: "per-job upload limits are unsupported"}
	}
	active := limitsApplyNow(j)
	if active && (capabilities.StartupOnly["downloadLimit"] || capabilities.StartupOnly["uploadLimit"]) {
		return nil, &AppError{Code: ErrCapabilityNotSupported, Message: "this limit is startup-only for the selected job"}
	}

	globalLimit := m.globalDownloadLimit(ctx)
	setLimits := func(j *Job) {
		if update.DownloadLimitBytesPerSecond != nil {
			j.NetworkPolicy.DownloadLimitBytesPerSecond = *update.DownloadLimitBytesPerSecond
		}
		if update.UploadLimitBytesPerSecond != nil {
			j.NetworkPolicy.UploadLimitBytesPerSecond = *update.UploadLimitBytesPerSecond
		}
		setEffectiveLimits(j, globalLimit)
	}
	old := *j
	if active {
		setLimits(j)
		// A paused download gets its limits when it continues, also when its engine is closed or has forgotten it.
		if err := m.applyJobLimits(ctx, j, engine, true); err != nil && j.Status != StatusPaused {
			return nil, &AppError{Code: ErrNetworkSettingApplicationFailed, Message: "failed to apply network limit"}
		}
	}
	saved, err := m.mutateJob(ctx, id, userActionWait, func(j *Job) (bool, error) {
		setLimits(j)
		j.NetworkReconcilePending = false
		j.UpdatedAt = time.Now()
		return true, nil
	})
	if err != nil {
		if active {
			if rollbackErr := m.applyJobLimits(ctx, &old, engine, true); rollbackErr != nil && !errors.Is(err, errJobBusy) {
				return nil, &AppError{Code: ErrNetworkSettingStateAmbiguous, Message: "persistence and external rollback both failed"}
			}
		}
		var appErr *AppError
		if errors.As(err, &appErr) {
			return nil, appErr
		}
		return nil, &AppError{Code: ErrInternalError, Message: "failed to persist network policy"}
	}
	if limitsApplyNow(saved) && !capabilities.StartupOnly["downloadLimit"] && !capabilities.StartupOnly["uploadLimit"] {
		// Reaches the engine only when the job started running after it was read above.
		if err := m.applyJobLimits(ctx, saved, engine, false); err != nil {
			log.Printf("UpdateNetworkLimits: limits of job %s not applied yet: %v", id, err)
		}
	}
	m.publishWithData(EventJobNetworkUpdated, saved, map[string]any{
		"jobId": id, "networkPolicy": saved.NetworkPolicy,
		"effectiveDownloadLimitBytesPerSecond": saved.EffectiveDownloadLimitBytesPerSecond,
		"effectiveUploadLimitBytesPerSecond":   saved.EffectiveUploadLimitBytesPerSecond,
	})
	return saved, nil
}

// limitsApplyNow reports whether an engine works on the job, so that a changed limit has to reach it.
func limitsApplyNow(j *Job) bool {
	return j.EngineID != "" && hasLiveEngineTask(j.Status)
}

func hasLiveEngineTask(status JobStatus) bool {
	return status == StatusDownloading || status == StatusPaused || status == StatusSeeding
}

// ReconcileNetworkPolicies brings the engines in line with the current limits.
func (m *Manager) ReconcileNetworkPolicies(ctx context.Context) {
	m.reconcileManagedTorrentProxy(ctx)
	jobs, err := m.repo.ListRecoverable(ctx) // not the whole list: this runs every few seconds
	if err != nil {
		return
	}
	globalLimit := m.globalDownloadLimit(ctx)
	globalApplied := make(map[string]bool)
	for i := range jobs {
		j := &jobs[i]
		if !hasLiveEngineTask(j.Status) {
			continue
		}
		engine, ok := m.engines.Get(j.Engine)
		if !ok {
			continue
		}
		if !globalApplied[j.Engine] {
			globalApplied[j.Engine] = true
			_ = m.applyGlobalLimit(ctx, j.Engine, engine) // a failed attempt is repeated in the next round
		}
		if engine.Capabilities().StartupOnly["downloadLimit"] {
			continue
		}
		m.reconcileJobLimits(ctx, j, engine, globalLimit)
	}
}

// reconcileJobLimits applies the limits of one job and stores the outcome. j was read earlier, so only the limit
// fields are written, into the current row; a job that is being saved is left to the next round.
func (m *Manager) reconcileJobLimits(ctx context.Context, j *Job, engine IEngine, globalLimit int64) {
	for attempt := 0; attempt < 2; attempt++ {
		setEffectiveLimits(j, globalLimit)
		pending := m.applyJobLimits(ctx, j, engine, false) != nil
		stored, err := m.mutateJob(ctx, j.ID, 0, func(stored *Job) (bool, error) {
			if !hasLiveEngineTask(stored.Status) {
				return false, nil
			}
			before := *stored
			setEffectiveLimits(stored, globalLimit)
			stored.NetworkReconcilePending = pending
			return stored.EffectiveDownloadLimitBytesPerSecond != before.EffectiveDownloadLimitBytesPerSecond ||
				stored.EffectiveUploadLimitBytesPerSecond != before.EffectiveUploadLimitBytesPerSecond ||
				stored.NetworkReconcilePending != before.NetworkReconcilePending, nil
		})
		if err != nil || !hasLiveEngineTask(stored.Status) ||
			(stored.EffectiveDownloadLimitBytesPerSecond == j.EffectiveDownloadLimitBytesPerSecond &&
				stored.EffectiveUploadLimitBytesPerSecond == j.EffectiveUploadLimitBytesPerSecond) {
			return
		}
		j = stored // the user changed a limit since j was read: the engine gets the new one
	}
}

// ApplyDirectEngineSetting applies the Settings choice of engine for new plain HTTP(S) downloads. Existing Jobs keep
// their engine.
func (m *Manager) ApplyDirectEngineSetting(ctx context.Context) {
	setter, ok := m.engines.(directEngineSetter)
	if !ok || m.settings == nil {
		return
	}
	st, err := m.settings.GetSettings(ctx)
	if err != nil {
		return
	}
	setter.SetDirectEngine(st.Network.DirectEngine)
}

// ReconcileNetworkPoliciesWithResults applies the saved network settings and says for each engine what they reach. The
// messages are shown to the user.
func (m *Manager) ReconcileNetworkPoliciesWithResults(ctx context.Context) []appsettings.ApplicationResult {
	const (
		notYet      = "Not applied yet. GoDownloader tries again automatically."
		futureMedia = "Applies to video and audio downloads that start from now on."
	)
	m.ApplyDirectEngineSetting(ctx)
	m.ApplyTorrentEngineSetting(ctx)
	results := []appsettings.ApplicationResult{{
		Target: "settings", Status: "persisted",
		Message: "Saved.",
	}}
	torrentTarget := torrentResultTarget(m.torrentEngineName())
	if m.settings == nil {
		return append(results,
			appsettings.ApplicationResult{Target: "aria2", Status: "unavailable", Message: "The settings are not available."},
			appsettings.ApplicationResult{Target: torrentTarget, Status: "unavailable", Message: "The settings are not available."},
			appsettings.ApplicationResult{Target: "yt-dlp", Status: "future_jobs_only", Message: futureMedia},
		)
	}

	st, err := m.settings.GetSettings(ctx)
	if err != nil {
		return append(results,
			appsettings.ApplicationResult{Target: "aria2", Status: "pending", Message: notYet},
			appsettings.ApplicationResult{Target: torrentTarget, Status: "pending", Message: notYet},
			appsettings.ApplicationResult{Target: "yt-dlp", Status: "future_jobs_only", Message: futureMedia},
		)
	}

	jobs, listErr := m.repo.List(ctx)
	if engine, ok := m.engines.Get(string(EngineFamilyNativeHTTP)); ok {
		result := appsettings.ApplicationResult{Target: "Built-in engine", Status: "applied",
			Message: "The global download limit applies now. Other changes apply to downloads that start or resume from now on."}
		if err := m.applyGlobalLimit(ctx, string(EngineFamilyNativeHTTP), engine); err != nil {
			result.Status, result.Message = "pending", notYet
		}
		results = append(results, result)
	}
	// aria2 matters only to someone who uses it.
	if m.directEngineName() == "aria2" || slices.ContainsFunc(jobs, func(j Job) bool { return j.Engine == "aria2" && !isTerminalStatus(j.Status) }) {
		limit := st.Network.GlobalDownloadLimitBytesPerSecond
		if engine, ok := m.engines.Get("aria2"); !ok {
			results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "unavailable", Message: "aria2 is not available. Your settings are saved."})
		} else if controller, supported := engine.(IGlobalDownloadLimitController); !supported || !engine.Capabilities().GlobalDownloadLimit {
			results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "unsupported", Message: "aria2 cannot use the global download limit."})
		} else if err := m.applyLimit("global:aria2", limit, func() error { return controller.SetGlobalDownloadLimit(ctx, limit) }); err != nil {
			// Always sent, so that the answer says whether aria2 runs now.
			results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "pending", Message: "aria2 is not reachable. GoDownloader tries again automatically."})
		} else {
			results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "applied",
				Message: "The global download limit applies now. Other changes apply to downloads that start or resume from now on."})
		}
	}

	m.ReconcileNetworkPolicies(ctx)
	if listErr == nil {
		jobs, listErr = m.repo.List(ctx) // with the outcome of the reconciliation
	}
	// Each torrent engine matters only to someone who uses it.
	for _, name := range []string{string(EngineFamilyTorrent), string(EngineFamilyQBittorrent)} {
		if m.torrentEngineName() == name || hasUnfinishedTorrentIn(jobs, name) {
			results = append(results, m.torrentApplicationResult(name, jobs, listErr, notYet))
		}
	}

	if _, ok := m.engines.Get("ytdlp"); ok {
		results = append(results, appsettings.ApplicationResult{Target: "yt-dlp", Status: "future_jobs_only", Message: futureMedia})
	} else {
		results = append(results, appsettings.ApplicationResult{Target: "yt-dlp", Status: "unavailable", Message: "yt-dlp is not available. Your settings are saved."})
	}
	return results
}

func torrentResultTarget(engine string) string {
	if engine == string(EngineFamilyTorrent) {
		return "Built-in torrent engine"
	}
	return engine
}

// torrentApplicationResult says what the saved settings reach in one torrent engine.
func (m *Manager) torrentApplicationResult(name string, jobs []Job, listErr error, notYet string) appsettings.ApplicationResult {
	result := appsettings.ApplicationResult{Target: torrentResultTarget(name)}
	engine, ok := m.engines.Get(name)
	switch {
	case !ok:
		result.Status, result.Message = "unavailable", engineSentenceName(name)+" is not available. Your settings are saved."
	case !engine.Capabilities().PerJobDownloadLimit:
		result.Status, result.Message = "unsupported", "Speed limits for torrents are not supported."
	case listErr != nil:
		result.Status, result.Message = "pending", notYet
	case slices.ContainsFunc(jobs, func(j Job) bool {
		return j.Type == TypeTorrent && torrentEngineOf(&j) == name && limitsApplyNow(&j) && j.NetworkReconcilePending
	}):
		result.Status, result.Message = "pending", "Not applied to every torrent yet. GoDownloader tries again automatically."
	case name == string(EngineFamilyTorrent):
		result.Status, result.Message = "applied", "The global download limit applies now. Other changes apply to torrents that start or resume from now on."
	default:
		result.Status, result.Message = "applied", "The global download limit applies to torrents added with GoDownloader."
	}
	return result
}

func (m *Manager) reconcileManagedTorrentProxy(ctx context.Context) {
	// ExternalUserManaged mode: daemon-global settings mutation is disabled in shared mode.
	// GoDownloader must never mutate the user's shared qBittorrent daemon proxy settings.
	return
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (m *Manager) runNetworkReconciler(ctx context.Context) {
	m.reconcilerRunning.Store(true)
	defer m.reconcilerRunning.Store(false)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ReconcileNetworkPolicies(ctx)
		}
	}
}

func normalizeSourceList(source any) ([]string, error) {
	switch value := source.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("source is required")
		}
		return []string{value}, nil
	case []string:
		if len(value) == 0 {
			return nil, fmt.Errorf("at least one source is required")
		}
		return value, nil
	default:
		return nil, fmt.Errorf("source must be a string or string array")
	}
}
