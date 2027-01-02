package job

import (
	"context"
	"errors"
	"slices"

	"downloader/internal/networkpolicy"
)

// CheckTakeover returns nil when a new download of source would begin as soon as a place is free and get the same file of
// size bytes that a browser is downloading. referrer is the Referer that the new download would send, or "".
func (m *Manager) CheckTakeover(ctx context.Context, source, referrer string, size int64) error {
	name := m.engines.Detect(source)
	engine, ok := m.engines.Get(name)
	if !ok || !isDirectHTTPEngine(name) {
		return errors.New("this is no plain download")
	}
	runtime := &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}}
	if m.settings != nil {
		if m.scheduler != nil && !m.settings.DownloadHours(ctx).Open(m.scheduler.now()) {
			return errors.New("the download would wait for the download times")
		}
		var err error
		runtime, err = m.settings.RuntimePolicyForJob(ctx, "", networkpolicy.JobNetworkPolicy{Inherited: []string{
			networkpolicy.PartProxy, networkpolicy.PartUserAgent, networkpolicy.PartHTTPHeaders,
			networkpolicy.PartRetryPolicy, networkpolicy.PartTimeoutPolicy,
		}})
		if err != nil {
			return err
		}
		// A web page can begin a download without a click, and its server must not get these.
		if hasSecretHeader(runtime.Policy.HTTPHeaders) {
			return errors.New("the settings contain a secret header")
		}
		if err := checkProxySupport(name, engine, runtime.Policy.Proxy, proxyAdviceSettingsEngine); err != nil {
			return err
		}
		if _, own := runtime.HeaderValues["referer"]; !own && referrer != "" && m.settings.CanStoreSecrets() {
			runtime.Policy.HTTPHeaders = append(runtime.Policy.HTTPHeaders[:len(runtime.Policy.HTTPHeaders):len(runtime.Policy.HTTPHeaders)],
				networkpolicy.HTTPHeader{Name: "Referer", Sensitive: true, HasValue: true})
			runtime.HeaderValues["referer"] = referrer
		}
	}
	if m.storageService != nil { // as at the start of the download
		j := &Job{ID: "job_takeover", Type: TypeDownload}
		res, err := m.resolveJobStorage(ctx, "", "", "", j.ID, true)
		if err != nil {
			return err
		}
		j.WorkDir = res.WorkDir
		if err := m.preflight(ctx, j, res.DestinationDir, size, 0); err != nil {
			return err
		}
	}
	if name == "aria2" {
		if err := answers(ctx, engine); err != nil {
			return err
		}
	}
	native, _ := m.engines.Get(string(EngineFamilyNativeHTTP))
	checker, ok := native.(interface {
		CheckOffer(ctx context.Context, runtime *networkpolicy.RuntimePolicy, source string, size int64) error
	})
	if !ok {
		return errors.New("the built-in engine is not available")
	}
	return checker.CheckOffer(ctx, runtime, source, size)
}

func hasSecretHeader(headers []networkpolicy.HTTPHeader) bool {
	return slices.ContainsFunc(headers, func(h networkpolicy.HTTPHeader) bool {
		return h.Sensitive || networkpolicy.IsSensitiveHeader(h.Name)
	})
}

// SecretHeaderSet reports whether the settings contain a secret header, which keeps all downloads of a browser there.
func (m *Manager) SecretHeaderSet(ctx context.Context) bool {
	if m.settings == nil {
		return false
	}
	st, err := m.settings.GetSettings(ctx)
	return err == nil && hasSecretHeader(st.Network.HTTPHeaders)
}

// CanStartNow reports whether a new download of source would begin at once instead of waiting for others.
func (m *Manager) CanStartNow(ctx context.Context, source string) bool {
	governor := m.GetResourceGovernor()
	if governor == nil || m.queueRepo == nil {
		return false
	}
	// Before the places: a download takes its place while it is still in the queue.
	if waiting, err := m.queueRepo.ListRunnable(ctx); err != nil || len(waiting) > 0 {
		return false
	}
	free, _ := governor.CanAdmit(ResourceRequirements{Engine: m.engines.Detect(source)})
	return free
}

// answers returns nil when the program behind engine is running. Otherwise a download would wait until somebody starts it.
func answers(ctx context.Context, engine IEngine) error {
	controller, ok := engine.(IGlobalDownloadLimitController)
	if !ok {
		return nil
	}
	answer := make(chan error, 1)
	go func() {
		_, err := controller.GetGlobalDownloadLimit(ctx)
		answer <- err
	}()
	select {
	case err := <-answer:
		if IsEngineUnavailable(err) {
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
