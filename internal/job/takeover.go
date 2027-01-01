package job

import (
	"context"
	"errors"

	"downloader/internal/networkpolicy"
	"downloader/internal/storage"
)

// CheckTakeover returns nil when a new download of source would begin soon and get the same file of size bytes that a
// browser is downloading. referrer is the Referer that the new download would send, or "".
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
		if err := checkProxySupport(name, engine, runtime.Policy.Proxy); err != nil {
			return err
		}
		if _, own := runtime.HeaderValues["referer"]; !own && referrer != "" && m.settings.CanStoreSecrets() {
			runtime.Policy.HTTPHeaders = append(runtime.Policy.HTTPHeaders[:len(runtime.Policy.HTTPHeaders):len(runtime.Policy.HTTPHeaders)],
				networkpolicy.HTTPHeader{Name: "Referer", Sensitive: true, HasValue: true})
			runtime.HeaderValues["referer"] = referrer
		}
	}
	free, err := storage.NewOSFreeSpaceProvider().FreeBytes(m.GetEffectiveDefaultDownloadDir(ctx))
	if err == nil && free < size {
		return errors.New("there is not enough space")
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
