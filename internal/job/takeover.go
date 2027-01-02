package job

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"downloader/internal/networkpolicy"
)

// What keeps all downloads of a browser there at the moment.
const (
	ObstacleSecretHeader  = "secret_header"  // the settings contain one
	ObstacleDownloadTimes = "download_times" // they do not allow a download now
	ObstacleAria2Proxy    = "aria2_proxy"    // aria2 is chosen and cannot use the proxy
	ObstacleAria2Closed   = "aria2_closed"   // aria2 is chosen and does not answer
)

// TakeoverObstacle returns what keeps all downloads of a browser there at the moment, or "".
func (m *Manager) TakeoverObstacle(ctx context.Context) string {
	obstacle := m.takeoverObstacle(ctx, "https://example.com/") // stands for any file
	if obstacle == ObstacleAria2Proxy && ctx.Err() != nil {
		return "" // Windows was too slow to tell the proxy
	}
	return obstacle
}

func (m *Manager) takeoverObstacle(ctx context.Context, source string) string {
	name := m.engines.Detect(source)
	engine, ok := m.engines.Get(name)
	if !ok {
		return ""
	}
	if m.settings != nil {
		if m.scheduler != nil && !m.settings.DownloadHours(ctx).Open(m.scheduler.now()) {
			return ObstacleDownloadTimes
		}
		if st, err := m.settings.GetSettings(ctx); err == nil {
			// A web page can begin a download without a click, and its server must not get these.
			if slices.ContainsFunc(st.Network.HTTPHeaders, func(h networkpolicy.HTTPHeader) bool {
				return h.Sensitive || networkpolicy.IsSensitiveHeader(h.Name)
			}) {
				return ObstacleSecretHeader
			}
			if checkProxySupport(ctx, name, engine, st.Network.Proxy, source, proxyAdviceSettingsEngine) != nil {
				return ObstacleAria2Proxy
			}
		}
	}
	if name == string(EngineFamilyAria2) && answers(ctx, engine) != nil {
		return ObstacleAria2Closed
	}
	return ""
}

// CheckTakeover returns nil when a new download of source would begin as soon as a place is free and get the same file of
// size bytes that a browser is downloading. referrer is the Referer that the new download would send, or "".
func (m *Manager) CheckTakeover(ctx context.Context, source, referrer string, size int64) error {
	if !isDirectHTTPEngine(m.engines.Detect(source)) {
		return errors.New("this is no plain download")
	}
	if obstacle := m.takeoverObstacle(ctx, source); obstacle != "" {
		return errors.New("no download can be taken over now: " + obstacle)
	}
	runtime := &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}}
	if m.settings != nil {
		var err error
		runtime, err = m.settings.RuntimePolicyForJob(ctx, "", networkpolicy.JobNetworkPolicy{Inherited: []string{
			networkpolicy.PartProxy, networkpolicy.PartUserAgent, networkpolicy.PartHTTPHeaders,
			networkpolicy.PartRetryPolicy, networkpolicy.PartTimeoutPolicy,
		}})
		if err != nil {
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
	native, _ := m.engines.Get(string(EngineFamilyNativeHTTP))
	checker, ok := native.(interface {
		CheckOffer(ctx context.Context, runtime *networkpolicy.RuntimePolicy, source string, size int64) error
	})
	if !ok {
		return errors.New("the built-in engine is not available")
	}
	return checker.CheckOffer(ctx, runtime, source, size)
}

// CanStartNow reports whether a new download of source would begin at once instead of waiting for others.
func (m *Manager) CanStartNow(ctx context.Context, source string) bool {
	governor := m.GetResourceGovernor()
	if governor == nil || m.queueRepo == nil || m.scheduler == nil {
		return false
	}
	now := m.scheduler.now()
	// Before the places: a download takes its place while it is still in the queue.
	waiting, err := m.queueRepo.ListRunnable(ctx, now)
	if err != nil {
		return false
	}
	for i := range waiting {
		next := &waiting[i]
		if governor.GetLease(next.JobID) != nil || m.scheduler.mustWait(next, now) {
			continue
		}
		if first, _ := governor.CanAdmit(m.scheduler.requirementsOf(&next.Job)); first {
			return false
		}
	}
	engine := m.engines.Detect(source)
	free, _ := governor.CanAdmit(ResourceRequirements{Engine: engine})
	return free && !m.scheduler.engineHeld(engine)
}

// AwaitStart waits until the new download id has left the queue.
func (m *Manager) AwaitStart(ctx context.Context, id string) {
	_ = m.await(ctx, id, func(j *Job) (bool, error) { return j.Status != StatusQueued, nil })
}

// AwaitFile returns nil as soon as the server sends the new download id a file of size bytes.
func (m *Manager) AwaitFile(ctx context.Context, id string, size int64) error {
	return m.await(ctx, id, func(j *Job) (bool, error) {
		switch {
		case j.Status == StatusQueued:
			return false, nil
		case j.Status == StatusFailed || j.Status == StatusPaused || j.Status == StatusCancelled:
			return false, fmt.Errorf("the download is %s: %s", j.Status, j.Error)
		case j.TotalBytes > 0 && j.TotalBytes != size:
			return false, fmt.Errorf("the server sends %d bytes instead of %d", j.TotalBytes, size)
		}
		return j.TotalBytes == size, nil
	})
}

// await looks at the download id until done returns true or an error.
func (m *Manager) await(ctx context.Context, id string, done func(*Job) (bool, error)) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		m.mu.RLock()
		var current *Job
		if active := m.activeJobs[id]; active != nil { // the progress is stored only now and then
			current = &Job{Status: active.Status, TotalBytes: active.TotalBytes, Error: active.Error}
		}
		m.mu.RUnlock()
		if current == nil {
			var err error
			if current, err = m.repo.GetByID(ctx, id); err != nil {
				return err
			} else if current == nil {
				return errors.New("the download was deleted")
			}
		}
		if ok, err := done(current); ok || err != nil {
			return err
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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
