package job_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"downloader/internal/engine/aria2"
	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

const (
	plainLink  = "https://example.com/f.bin"
	driveLink  = "https://drive.google.com/file/d/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO/view"
	choseAria2 = networkpolicy.DirectEngineAria2
	choseOwn   = networkpolicy.DirectEngineNative
)

// The choice for one download wins over the settings, but only for plain web links.
func TestEngineChosenForADownload(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	for _, c := range []struct{ setting, choice, link, want string }{
		{"", "", plainLink, nativehttp.EngineName},
		{"", choseAria2, plainLink, "aria2"},
		{"aria2", "", plainLink, "aria2"},
		{"aria2", choseOwn, plainLink, nativehttp.EngineName},
		{"", choseAria2, "ftp://example.com/f.bin", nativehttp.EngineName},
		{"", choseAria2, driveLink, nativehttp.EngineName},
		{"", choseAria2, "https://vimeo.com/1", "ytdlp"},
	} {
		e.registry.SetDirectEngine(c.setting)
		j, err := e.manager.CreateWithOptions(ctx, c.link, job.CreateOptions{Engine: c.choice})
		if err != nil || j.Engine != c.want {
			t.Errorf("%+v: %+v, %v", c, j, err)
		}
	}
	_, err := e.manager.CreateWithOptions(ctx, plainLink, job.CreateOptions{Engine: "wget"})
	assertRefused(t, err, `unknown download engine "wget": use "native_http" or "aria2"`)
}

func TestEngineChosenForSeveralLinks(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	answer, err := e.manager.CreateBatch(ctx, job.CreateBatchRequest{Engine: choseAria2, Inputs: []job.BatchInput{
		{Source: plainLink}, {Source: driveLink}, {Source: plainLink, Engine: choseOwn}, {Source: plainLink, Engine: "wget"},
	}})
	if err != nil || answer.Created != 3 || answer.Items[3].Error == nil || answer.Items[3].Error.Code != job.ErrInvalidRequest {
		t.Fatalf("%+v, %v", answer, err)
	}
	for i, want := range []string{"aria2", nativehttp.EngineName, nativehttp.EngineName} {
		if got := answer.Items[i].Job.Engine; got != want {
			t.Errorf("link %d: %q, want %q", i, got, want)
		}
	}
}

func TestCapabilitiesOfTheChosenEngine(t *testing.T) {
	e := newNetworkEnv(t, false)
	protocols := func(choice string, links ...string) (int, int) {
		t.Helper()
		caps, err := e.manager.ResolveCapabilities(links, choice)
		if err != nil {
			t.Fatal(err)
		}
		return len(caps.Proxy.SupportedProtocols), caps.DirectLinks
	}
	if types, direct := protocols("", plainLink); types != 3 || direct != 1 {
		t.Errorf("settings: %d proxy types, %d links", types, direct)
	}
	if types, direct := protocols(choseAria2, plainLink, driveLink, plainLink); types != 1 || direct != 2 {
		t.Errorf("aria2: %d proxy types, %d links", types, direct)
	}
	for _, link := range []string{driveLink, "ftp://example.com/f.bin", "https://vimeo.com/1", "magnet:?xt=urn:btih:abc", "sftp://example.com/f", "text"} {
		if _, direct := protocols(choseAria2, link); direct != 0 {
			t.Errorf("the engine of %s cannot be chosen", link)
		}
	}
	if _, err := e.manager.ResolveCapabilities([]string{plainLink}, "wget"); err == nil {
		t.Error("an unknown engine is accepted")
	}
}

func aProxyInWindows(t *testing.T) {
	job.SetWindowsProxyForTest(t, func(*http.Request) (*url.URL, error) { return url.Parse("http://proxy.local:8080") })
}

// With "system", only a proxy that Windows really uses for the address of the download keeps aria2 from loading it.
func TestAria2WithTheProxySettingOfWindows(t *testing.T) {
	ctx := context.Background()
	var fails error
	job.SetWindowsProxyForTest(t, func(r *http.Request) (*url.URL, error) {
		if r.URL.Host == "outside.example" {
			return url.Parse("http://proxy.local:8080")
		}
		return nil, fails
	})
	e := newNetworkEnv(t, true)
	e.registry.SetDirectEngine("aria2")
	e.save(t, `{"network":{"proxy":{"mode":"system"}}}`)
	j, err := e.manager.Create(ctx, plainLink)
	if err != nil {
		t.Fatalf("no proxy is set: %v", err)
	}
	for _, action := range []job.QueueAction{job.QueueActionStart, job.QueueActionResume} {
		if err := e.jobs.Update(ctx, j); err != nil { // queued again
			t.Fatal(err)
		}
		if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: action}); err != nil {
			t.Errorf("%s: %v", action, err)
		}
	}
	if obstacle := e.manager.TakeoverObstacle(ctx); obstacle != "" {
		t.Errorf("downloads of a browser: %q", obstacle)
	}
	_, err = e.manager.Create(ctx, "https://outside.example/f.bin")
	assertRefused(t, err, "aria2 does not use the proxy that is set in Windows. Choose the built-in engine in Settings > Direct Downloads, or use another proxy setting.")
	fails = errors.New("the script is broken")
	_, err = e.manager.Create(ctx, plainLink)
	assertRefused(t, err, "GoDownloader could not find out whether a proxy is set in Windows, and aria2 would not use it. Choose the built-in engine in Settings > Direct Downloads, or use another proxy setting.")
	if obstacle := e.manager.TakeoverObstacle(ctx); obstacle != job.ObstacleAria2Proxy {
		t.Errorf("downloads of a browser: %q", obstacle)
	}
}

// Settings > Network changes nothing for a download that has its own proxy choice. Version 0.9.11 accepted "system" here.
func TestAria2DownloadWithItsOwnProxyChoice(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	j, err := e.manager.CreateWithOptions(ctx, plainLink, job.CreateOptions{Engine: choseAria2})
	if err != nil {
		t.Fatal(err)
	}
	j.NetworkPolicy.Proxy = networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem}
	j.NetworkPolicy.Inherited = []string{networkpolicy.PartUserAgent}
	if err := e.jobs.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	aProxyInWindows(t)
	assertRefused(t, e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: job.QueueActionStart}),
		"aria2 does not use the proxy that is set in Windows. This download has its own proxy choice. Add the link again with the built-in engine, or with another proxy setting.")
}

// The user learns it when aria2 cannot do what is set for the download. Nothing is stored then.
func TestProxyOfTheChosenEngine(t *testing.T) {
	ctx := context.Background()
	const (
		socks   = "aria2 supports only HTTP proxies. Choose the built-in engine for this download, or use an HTTP proxy."
		windows = "aria2 does not use the proxy that is set in Windows. Choose the built-in engine for this download, or use another proxy setting."
	)
	aProxyInWindows(t)
	e := newNetworkEnv(t, true)
	withAria2 := job.CreateOptions{Engine: choseAria2}
	system := &networkpolicy.JobNetworkPolicyOverride{Proxy: &networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem}}
	_, err := e.manager.CreateWithOptions(ctx, plainLink, job.CreateOptions{Engine: choseAria2, NetworkPolicy: system})
	assertRefused(t, err, windows)
	e.save(t, `{"network":{"proxy":{"mode":"system"}}}`)
	_, err = e.manager.CreateWithOptions(ctx, plainLink, withAria2)
	assertRefused(t, err, windows)
	e.save(t, fmt.Sprintf(proxySettings, "socks5", "p.local", "1080", "pw"))
	_, err = e.manager.CreateWithOptions(ctx, plainLink, withAria2)
	assertRefused(t, err, socks)
	if jobs, _ := e.jobs.List(ctx); len(jobs) != 0 {
		t.Fatalf("refused downloads left jobs: %+v", jobs)
	}
	// The same when aria2 comes from the settings: the form then names no engine.
	e.registry.SetDirectEngine("aria2")
	const windowsInSettings = "aria2 does not use the proxy that is set in Windows. Choose the built-in engine in Settings > Direct Downloads, or use another proxy setting."
	_, err = e.manager.CreateWithOptions(ctx, plainLink, job.CreateOptions{NetworkPolicy: system})
	assertRefused(t, err, windowsInSettings)
	e.save(t, `{"network":{"proxy":{"mode":"system"}}}`)
	_, err = e.manager.Create(ctx, plainLink)
	assertRefused(t, err, windowsInSettings)
	e.save(t, fmt.Sprintf(proxySettings, "socks5", "p.local", "1080", "pw"))
	// The engine of the download counts, not the one in the settings.
	e.registry.SetDirectEngine("aria2")
	if _, err = e.manager.CreateWithOptions(ctx, plainLink, job.CreateOptions{Engine: choseOwn}); err != nil {
		t.Fatalf("the built-in engine knows SOCKS5: %v", err)
	}
	if _, err = e.manager.CreateWithOptions(ctx, driveLink, withAria2); err != nil {
		t.Fatalf("this link does not use aria2: %v", err)
	}
}

// A download keeps its engine when the setting changes, and through a pause and a retry.
func TestDownloadKeepsTheChosenEngine(t *testing.T) {
	aProxyInWindows(t)
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	j, err := e.manager.CreateWithOptions(ctx, plainLink, job.CreateOptions{Engine: choseAria2})
	if err != nil {
		t.Fatal(err)
	}
	dispatch := func(action job.QueueAction) error {
		return e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: action})
	}
	stored := func() *job.Job {
		t.Helper()
		got, err := e.jobs.GetByID(ctx, j.ID)
		if err != nil || got.Engine != "aria2" {
			t.Fatalf("%+v, %v", got, err)
		}
		return got
	}
	if err := dispatch(job.QueueActionStart); err != nil || len(e.aria2.started) != 1 {
		t.Fatalf("started %d times: %v", len(e.aria2.started), err)
	}
	e.save(t, `{"network":{"directEngine":"native_http"}}`)
	e.manager.ApplyDirectEngineSetting(ctx)

	got := stored()
	got.Status = job.StatusPaused
	if err := e.jobs.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if _, err := e.manager.Resume(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := dispatch(job.QueueActionResume); err != nil || len(e.aria2.resumed) != 1 {
		t.Fatalf("resumed %d times: %v", len(e.aria2.resumed), err)
	}

	got = stored()
	got.Status = job.StatusFailed
	if err := e.jobs.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if _, err := e.manager.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	// The rules for proxies follow the engine of the download too.
	for _, c := range []struct{ proxy, want string }{
		{fmt.Sprintf(proxySettings, "socks5", "p.local", "1080", "pw"), "aria2 supports only HTTP proxies. Use an HTTP proxy, or add the link again with the built-in engine."},
		{`{"network":{"proxy":{"mode":"system"}}}`, "aria2 does not use the proxy that is set in Windows. Use another proxy setting, or add the link again with the built-in engine."},
	} {
		e.save(t, c.proxy)
		assertRefused(t, dispatch(job.QueueActionStart), c.want)
		assertRefused(t, dispatch(job.QueueActionResume), c.want)
	}
	e.save(t, `{"network":{"proxy":{"mode":"disabled"}}}`)
	if err := dispatch(job.QueueActionStart); err != nil || len(e.aria2.started) != 2 {
		t.Fatalf("started %d times: %v", len(e.aria2.started), err)
	}
	stored()

	if caps, err := e.manager.JobCapabilities(ctx, j.ID); err != nil || len(caps.Proxy.SupportedProtocols) != 1 {
		t.Fatalf("capabilities: %+v, %v", caps, err)
	}
	_, err = e.manager.ReplaceLink(ctx, j.ID, plainLink+"?2")
	assertRefused(t, err, "Only a download with the built-in engine can get a new link.")
}

// aria2 is chosen but does not run: that download waits and says why, the others go on.
func TestChosenAria2DoesNotRun(t *testing.T) {
	ctx := context.Background()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("content")) }))
	defer files.Close()

	e := newNetworkEnv(t, false)
	e.registry.Register("aria2", aria2.NewEngine(closed.URL, ""))
	e.manager.SetResourceGovernor(job.NewResourceGovernor(job.ResourceGovernorConfig{}))
	waits, err := e.manager.CreateWithOptions(ctx, files.URL+"/a.bin", job.CreateOptions{Engine: choseAria2})
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.manager.Create(ctx, files.URL+"/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.waitCompleted(t, other.ID)
	want := "Waiting for aria2: aria2 is not reachable at " + closed.URL + " (is the aria2 daemon running?). GoDownloader retries automatically."
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		j, _ := e.jobs.GetByID(ctx, waits.ID)
		if j != nil && j.Status == job.StatusQueued && j.Engine == "aria2" && j.Error == want {
			return
		}
		if time.Now().After(deadline) {
			shown, _ := json.Marshal(j)
			t.Fatalf("the download does not wait: %s", shown)
		}
	}
}

// Saving the settings says whether aria2 runs now, not whether it ran the last time.
func TestSavingAsksAria2Again(t *testing.T) {
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"result":"OK"}`)) }))
	e := newNetworkEnv(t, false)
	e.registry.Register("aria2", aria2.NewEngine(rpc.URL, ""))
	e.save(t, `{"network":{"directEngine":"aria2"}}`)
	status := func() string {
		for _, r := range e.manager.ReconcileNetworkPoliciesWithResults(context.Background()) {
			if r.Target == "aria2" {
				return r.Status
			}
		}
		return ""
	}
	if got := status(); got != "applied" {
		t.Fatalf("aria2 runs: %q", got)
	}
	rpc.Close()
	if got := status(); got != "pending" {
		t.Fatalf("aria2 was closed: %q", got)
	}
}
