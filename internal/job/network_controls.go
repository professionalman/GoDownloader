package job

import (
	"context"
	"fmt"
	"strings"
	"time"

	"downloader/internal/networkpolicy"
	appsettings "downloader/internal/settings"
)

type NetworkLimitUpdate struct {
	DownloadLimitBytesPerSecond *int64 `json:"downloadLimitBytesPerSecond,omitempty"`
	UploadLimitBytesPerSecond   *int64 `json:"uploadLimitBytesPerSecond,omitempty"`
}

func (m *Manager) CapabilityProfiles() map[string]networkpolicy.JobCapabilities {
	result := make(map[string]networkpolicy.JobCapabilities, 3)
	direct := "aria2"
	if namer, ok := m.engines.(directEngineNamer); ok {
		direct = namer.DirectEngineName()
	}
	for kind, engineName := range map[string]string{
		TypeDownload: direct, TypeMedia: "ytdlp", TypeTorrent: "qbittorrent",
	} {
		if engine, ok := m.engines.Get(engineName); ok {
			result[kind] = networkpolicy.ProjectCapabilities(engine.Capabilities(), true)
		}
	}
	return result
}

func (m *Manager) ResolveCapabilities(sources []string) networkpolicy.JobCapabilities {
	items := make([]networkpolicy.JobCapabilities, 0, len(sources))
	for _, source := range sources {
		engineName := m.engines.Detect(source)
		if engine, ok := m.engines.Get(engineName); ok {
			items = append(items, networkpolicy.ProjectCapabilities(engine.Capabilities(), true))
		}
	}
	return networkpolicy.IntersectCapabilities(items)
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
	result.Resume.MutableNow = j.Status == StatusPaused
	result.Retry.MutableNow = j.Status == StatusFailed
	return result, nil
}

func (m *Manager) runtimePolicyForJob(ctx context.Context, j *Job) (*networkpolicy.RuntimePolicy, error) {
	if runtime := j.RuntimeNetworkPolicy(); runtime != nil {
		copyRuntime := *runtime
		copyRuntime.Policy = j.NetworkPolicy
		return &copyRuntime, nil
	}
	if m.settings == nil {
		return &networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy, HeaderValues: map[string]string{}}, nil
	}
	runtime, err := m.settings.RuntimePolicyForJob(ctx, j.ID, j.NetworkPolicy)
	if err != nil {
		return nil, &AppError{Code: ErrSecretStorageUnavailable, Message: err.Error()}
	}
	return runtime, nil
}

func (m *Manager) effectiveDownloadLimit(ctx context.Context, desired int64) int64 {
	if m.settings == nil {
		return desired
	}
	st, err := m.settings.GetSettings(ctx)
	if err != nil {
		return desired
	}
	return networkpolicy.EffectiveLimit(st.Network.GlobalDownloadLimitBytesPerSecond, desired)
}

func (m *Manager) prepareNetworkDispatch(ctx context.Context, j *Job, engine IEngine) error {
	runtime, err := m.runtimePolicyForJob(ctx, j)
	if err != nil {
		return err
	}
	effective := m.effectiveDownloadLimit(ctx, j.NetworkPolicy.DownloadLimitBytesPerSecond)
	runtime.Policy.DownloadLimitBytesPerSecond = effective
	j.EffectiveDownloadLimitBytesPerSecond = effective
	j.EffectiveUploadLimitBytesPerSecond = j.NetworkPolicy.UploadLimitBytesPerSecond
	j.SetRuntimeNetworkPolicy(runtime)

	if controller, ok := engine.(IGlobalDownloadLimitController); ok && m.settings != nil {
		st, settingsErr := m.settings.GetSettings(ctx)
		if settingsErr == nil {
			if err := m.applyCachedLimit("global:"+j.Engine, st.Network.GlobalDownloadLimitBytesPerSecond, func() error {
				return controller.SetGlobalDownloadLimit(ctx, st.Network.GlobalDownloadLimitBytesPerSecond)
			}); err != nil {
				if IsEngineUnavailable(err) {
					// OBS-1: keep the error chain so the scheduler holds the engine instead of failing the job.
					return fmt.Errorf("failed to apply global download limit: %w", err)
				}
				// Keep the engine's reason (e.g. aria2 unreachable or rejecting the RPC secret); it never carries secrets.
				return &AppError{Code: ErrNetworkSettingApplicationFailed, Message: fmt.Sprintf("failed to apply global download limit: %v", err)}
			}
		}
	}
	return nil
}

func (m *Manager) applyCachedLimit(key string, value int64, apply func() error) error {
	m.mu.RLock()
	last, exists := m.appliedLimits[key]
	m.mu.RUnlock()
	if exists && last == value {
		return nil
	}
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
	old := *j
	if update.DownloadLimitBytesPerSecond != nil {
		if err := networkpolicy.ValidateBandwidth(*update.DownloadLimitBytesPerSecond); err != nil {
			return nil, &AppError{Code: ErrInvalidNetworkPolicy, Message: err.Error()}
		}
		j.NetworkPolicy.DownloadLimitBytesPerSecond = *update.DownloadLimitBytesPerSecond
	}
	if update.UploadLimitBytesPerSecond != nil {
		if err := networkpolicy.ValidateBandwidth(*update.UploadLimitBytesPerSecond); err != nil {
			return nil, &AppError{Code: ErrInvalidNetworkPolicy, Message: err.Error()}
		}
		j.NetworkPolicy.UploadLimitBytesPerSecond = *update.UploadLimitBytesPerSecond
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
	active := j.EngineID != "" && (j.Status == StatusDownloading || j.Status == StatusPaused || j.Status == StatusSeeding)
	if active && (capabilities.StartupOnly["downloadLimit"] || capabilities.StartupOnly["uploadLimit"]) {
		return nil, &AppError{Code: ErrCapabilityNotSupported, Message: "this limit is startup-only for the selected job"}
	}
	j.EffectiveDownloadLimitBytesPerSecond = m.effectiveDownloadLimit(ctx, j.NetworkPolicy.DownloadLimitBytesPerSecond)
	j.EffectiveUploadLimitBytesPerSecond = j.NetworkPolicy.UploadLimitBytesPerSecond

	if active {
		if err := m.applyJobLimits(ctx, j, engine, true); err != nil {
			return nil, &AppError{Code: ErrNetworkSettingApplicationFailed, Message: "failed to apply network limit"}
		}
	}
	j.NetworkReconcilePending = false
	j.UpdatedAt = time.Now()
	if err := m.repo.Update(ctx, j); err != nil {
		if active {
			if rollbackErr := m.applyJobLimits(ctx, &old, engine, true); rollbackErr != nil {
				return nil, &AppError{Code: ErrNetworkSettingStateAmbiguous, Message: "persistence and external rollback both failed"}
			}
		}
		return nil, &AppError{Code: ErrInternalError, Message: "failed to persist network policy"}
	}
	m.publishWithData(EventJobNetworkUpdated, j, map[string]any{
		"jobId": id, "networkPolicy": j.NetworkPolicy,
		"effectiveDownloadLimitBytesPerSecond": j.EffectiveDownloadLimitBytesPerSecond,
		"effectiveUploadLimitBytesPerSecond":   j.EffectiveUploadLimitBytesPerSecond,
	})
	return j, nil
}

func (m *Manager) ReconcileNetworkPolicies(ctx context.Context) {
	m.reconcileManagedTorrentProxy(ctx)
	jobs, err := m.repo.List(ctx)
	if err != nil {
		return
	}
	globalApplied := make(map[string]bool)
	for i := range jobs {
		j := &jobs[i]
		if j.Status != StatusDownloading && j.Status != StatusPaused && j.Status != StatusSeeding {
			continue
		}
		engine, ok := m.engines.Get(j.Engine)
		if !ok {
			continue
		}
		if !globalApplied[j.Engine] {
			_ = m.prepareNetworkDispatch(ctx, j, engine)
			globalApplied[j.Engine] = true
		} else {
			j.EffectiveDownloadLimitBytesPerSecond = m.effectiveDownloadLimit(ctx, j.NetworkPolicy.DownloadLimitBytesPerSecond)
			j.EffectiveUploadLimitBytesPerSecond = j.NetworkPolicy.UploadLimitBytesPerSecond
		}
		if engine.Capabilities().StartupOnly["downloadLimit"] {
			continue
		}
		if err := m.applyJobLimits(ctx, j, engine, false); err != nil {
			j.NetworkReconcilePending = true
		} else {
			j.NetworkReconcilePending = false
		}
		j.UpdatedAt = time.Now()
		_ = m.repo.Update(ctx, j)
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

func (m *Manager) ReconcileNetworkPoliciesWithResults(ctx context.Context) []appsettings.ApplicationResult {
	m.ApplyDirectEngineSetting(ctx)
	results := []appsettings.ApplicationResult{{
		Target: "settings", Status: "persisted",
		Message: "desired network settings were persisted",
	}}
	if m.settings == nil {
		return append(results,
			appsettings.ApplicationResult{Target: "aria2", Status: "unavailable", Message: "settings service is unavailable"},
			appsettings.ApplicationResult{Target: "qbittorrent", Status: "unavailable", Message: "settings service is unavailable"},
			appsettings.ApplicationResult{Target: "yt-dlp", Status: "future_jobs_only", Message: "applies when future media processes start"},
		)
	}

	current, settingsErr := m.settings.GetSettings(ctx)
	if settingsErr != nil {
		return append(results,
			appsettings.ApplicationResult{Target: "aria2", Status: "pending", Message: "desired state is awaiting reconciliation"},
			appsettings.ApplicationResult{Target: "qbittorrent", Status: "pending", Message: "desired state is awaiting reconciliation"},
			appsettings.ApplicationResult{Target: "yt-dlp", Status: "future_jobs_only", Message: "applies when future media processes start"},
		)
	}

	if engine, ok := m.engines.Get("aria2"); !ok {
		results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "unavailable", Message: "aria2 is unavailable; desired state remains pending"})
	} else if controller, supported := engine.(IGlobalDownloadLimitController); !supported || !engine.Capabilities().GlobalDownloadLimit {
		results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "unsupported", Message: "aria2 global download limits are unsupported"})
	} else if err := m.applyCachedLimit("global:aria2", current.Network.GlobalDownloadLimitBytesPerSecond, func() error {
		return controller.SetGlobalDownloadLimit(ctx, current.Network.GlobalDownloadLimitBytesPerSecond)
	}); err != nil {
		results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "pending", Message: "aria2 is unavailable; desired state remains pending"})
	} else {
		results = append(results, appsettings.ApplicationResult{Target: "aria2", Status: "applied", Message: "applied to the aria2 daemon aggregate"})
	}

	m.ReconcileNetworkPolicies(ctx)
	if engine, ok := m.engines.Get("qbittorrent"); !ok {
		results = append(results, appsettings.ApplicationResult{Target: "qbittorrent", Status: "unavailable", Message: "qBittorrent is unavailable; desired state remains pending"})
	} else if !engine.Capabilities().PerJobDownloadLimit {
		results = append(results, appsettings.ApplicationResult{Target: "qbittorrent", Status: "unsupported", Message: "owned-torrent limits are unsupported"})
	} else if jobs, err := m.repo.List(ctx); err != nil {
		results = append(results, appsettings.ApplicationResult{Target: "qbittorrent", Status: "pending", Message: "owned-torrent reconciliation is pending"})
	} else {
		owned := 0
		pending := false
		for i := range jobs {
			j := &jobs[i]
			if j.Type != TypeTorrent || j.EngineID == "" ||
				(j.Status != StatusDownloading && j.Status != StatusPaused && j.Status != StatusSeeding) {
				continue
			}
			owned++
			pending = pending || j.NetworkReconcilePending
		}
		if pending {
			results = append(results, appsettings.ApplicationResult{Target: "qbittorrent", Status: "pending", Message: "one or more GoDownloader-owned torrents are awaiting reconciliation"})
		} else {
			results = append(results, appsettings.ApplicationResult{
				Target: "qbittorrent", Status: "applied",
				Message: fmt.Sprintf("applied to %d GoDownloader-owned torrents", owned),
			})
		}
	}

	if _, ok := m.engines.Get("ytdlp"); ok {
		results = append(results, appsettings.ApplicationResult{Target: "yt-dlp", Status: "future_jobs_only", Message: "applies when future media processes start"})
	} else {
		results = append(results, appsettings.ApplicationResult{Target: "yt-dlp", Status: "unavailable", Message: "yt-dlp is unavailable; future jobs retain desired settings"})
	}
	return results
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
