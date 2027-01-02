package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
)

// gatedFileServer serves one file with range support. Until released, it stops after half the file and holds the
// connection open, so a test can restart the application in the middle of a download.
type gatedFileServer struct {
	content  []byte
	mu       sync.Mutex
	released bool
	ranges   []string
	tokens   []string
}

func (g *gatedFileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.ranges = append(g.ranges, r.Header.Get("Range"))
	g.tokens = append(g.tokens, r.Header.Get("X-Token"))
	released := g.released
	g.mu.Unlock()
	start, end := 0, len(g.content)-1
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"e2e"`)
	code := http.StatusOK
	if rg := r.Header.Get("Range"); rg != "" && r.Header.Get("If-Range") == `"e2e"` {
		from, to, _ := strings.Cut(strings.TrimPrefix(rg, "bytes="), "-")
		start, _ = strconv.Atoi(from)
		if e, err := strconv.Atoi(to); err == nil && e < end {
			end = e
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(g.content)))
		code = http.StatusPartialContent
	}
	body := g.content[start : end+1]
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if released {
		_, _ = w.Write(body)
		return
	}
	half := len(g.content)/2 - start
	if half < 0 {
		half = 0
	}
	if half > len(body) {
		half = len(body)
	}
	_, _ = w.Write(body[:half])
	if half == len(body) {
		return // the client may use the connection again, and only a returned handler lets the server read from it
	}
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func (g *gatedFileServer) release() {
	g.mu.Lock()
	g.released = true
	g.mu.Unlock()
}

func (g *gatedFileServer) rangeHeaders() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.ranges...)
}

// HTTP-1 end to end through the real desktop core: with DIRECT_ENGINE=native a plain HTTP download uses the built-in
// engine, survives an application restart in the middle (resuming with a Range request from its checkpoint), and is
// published to the download folder by journaled finalization.
func TestNativeHTTP_E2E_DownloadSurvivesRestartAndIsPublished(t *testing.T) {
	content := make([]byte, 3<<20)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	files := &gatedFileServer{content: content}
	srv := httptest.NewServer(files)
	defer srv.Close()

	root := t.TempDir()
	dbPath := filepath.Join(root, "downloader.db")
	cfg := coreTestConfig(t, root)
	cfg.DirectEngine = "native"
	core, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatalf("startDesktopCore: %v", err)
	}
	ctx := context.Background()
	mgr := core.App().Manager()
	created, err := mgr.Create(ctx, srv.URL+"/releases/tool-1.0.zip")
	if err != nil {
		t.Fatal(err)
	}
	if created.Engine != nativehttp.EngineName || created.WorkDir == "" {
		t.Fatalf("job engine %q, work dir %q", created.Engine, created.WorkDir)
	}

	waitFor := func(what string, within time.Duration, get func() *job.Job, cond func(*job.Job) bool) *job.Job {
		t.Helper()
		deadline := time.Now().Add(within)
		for {
			j := get()
			if j != nil && cond(j) {
				return j
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; last: %+v", what, j)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	getFrom := func(m interface {
		Get(context.Context, string) (*job.Job, error)
	}) func() *job.Job {
		return func() *job.Job {
			j, _ := m.Get(ctx, created.ID)
			return j
		}
	}

	waitFor("half the file", 15*time.Second, getFrom(mgr), func(j *job.Job) bool {
		return j.Status == job.StatusDownloading && j.CompletedBytes >= int64(len(content)/2)
	})
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	// Next application start: recovery re-attaches the download from its checkpoint.
	files.release()
	core2, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	t.Cleanup(func() { _ = core2.Shutdown(5 * time.Second) })
	done := waitFor("completion after restart", 30*time.Second, getFrom(core2.App().Manager()), func(j *job.Job) bool {
		return j.Status == job.StatusCompleted || j.Status == job.StatusFailed
	})
	if done.Status != job.StatusCompleted {
		t.Fatalf("job ended %s: %q", done.Status, done.Error)
	}
	if filepath.Dir(done.FinalPath) != cfg.DownloadDir || filepath.Base(done.FinalPath) != "tool-1.0.zip" {
		t.Fatalf("final path %q (download dir %q)", done.FinalPath, cfg.DownloadDir)
	}
	got, err := os.ReadFile(done.FinalPath)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("published file differs (%d bytes, err %v)", len(got), err)
	}
	ranges := files.rangeHeaders()
	if len(ranges) < 2 || ranges[0] != "" || !strings.HasPrefix(ranges[len(ranges)-1], "bytes=") || ranges[len(ranges)-1] == "bytes=0-" {
		t.Fatalf("requests' Range headers %q: expected a fresh request, then a resume from the checkpoint", ranges)
	}
	// The clean-up follows after the job was reported as completed.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(created.WorkDir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("work directory not cleaned up")
		}
	}
}

// The built-in engine is the default for new plain HTTP links; DIRECT_ENGINE=aria2 restores aria2.
func TestNativeHTTP_DefaultIsBuiltIn(t *testing.T) {
	root := t.TempDir()
	core := startCoreForTest(t, root)
	j, err := core.App().Manager().Create(context.Background(), "http://127.0.0.1:9/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	if j.Engine != nativehttp.EngineName {
		t.Fatalf("engine %q, want %s", j.Engine, nativehttp.EngineName)
	}
	root2 := t.TempDir()
	cfg := coreTestConfig(t, root2)
	cfg.DirectEngine = "aria2"
	core2, err := startDesktopCore(cfg, filepath.Join(root2, "downloader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core2.Shutdown(5 * time.Second) })
	if j, _ := core2.App().Manager().Create(context.Background(), "http://127.0.0.1:9/file.bin"); j.Engine != "aria2" {
		t.Fatalf("DIRECT_ENGINE=aria2: engine %q", j.Engine)
	}
}

// Pause, Resume and Cancel through the Job manager with the built-in engine.
func TestNativeHTTP_E2E_PauseResumeCancel(t *testing.T) {
	content := make([]byte, 2<<20)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	files := &gatedFileServer{content: content}
	srv := httptest.NewServer(files)
	defer srv.Close()

	root := t.TempDir()
	cfg := coreTestConfig(t, root)
	cfg.DirectEngine = "native"
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Shutdown(5 * time.Second) })
	ctx := context.Background()
	mgr := core.App().Manager()
	wait := func(id, what string, cond func(*job.Job) bool) *job.Job {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			j, _ := mgr.Get(ctx, id)
			if j != nil && cond(j) {
				return j
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; last %+v", what, j)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	a, err := mgr.Create(ctx, srv.URL+"/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	wait(a.ID, "half of a", func(j *job.Job) bool { return j.CompletedBytes >= int64(len(content)/2) })
	if _, err := mgr.Pause(ctx, a.ID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	wait(a.ID, "paused", func(j *job.Job) bool { return j.Status == job.StatusPaused })
	files.release()
	if _, err := mgr.Resume(ctx, a.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	done := wait(a.ID, "a completed", func(j *job.Job) bool { return j.Status == job.StatusCompleted || j.Status == job.StatusFailed })
	if done.Status != job.StatusCompleted {
		t.Fatalf("a ended %s: %q", done.Status, done.Error)
	}
	if got, _ := os.ReadFile(done.FinalPath); !bytes.Equal(got, content) {
		t.Fatal("a: published file differs")
	}

	files.mu.Lock()
	files.released = false
	files.mu.Unlock()
	b, err := mgr.Create(ctx, srv.URL+"/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	wait(b.ID, "b started", func(j *job.Job) bool { return j.CompletedBytes > 0 })
	if _, err := mgr.Cancel(ctx, b.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	wait(b.ID, "b cancelled", func(j *job.Job) bool { return j.Status == job.StatusCancelled })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(b.WorkDir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled download's work directory %s still exists", b.WorkDir)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(cfg.DownloadDir, "b.bin")); !os.IsNotExist(err) {
		t.Fatal("cancelled download was published")
	}
}

// A sensitive header (stored encrypted, not in the Job row) is sent on the first request, after Pause/Resume, and
// after an application restart re-attaches the download.
func TestNativeHTTP_E2E_SecretHeaderSurvivesResumeAndRestart(t *testing.T) {
	content := make([]byte, 2<<20)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	files := &gatedFileServer{content: content}
	srv := httptest.NewServer(files)
	defer srv.Close()

	root := t.TempDir()
	dbPath := filepath.Join(root, "downloader.db")
	cfg := coreTestConfig(t, root)
	cfg.DirectEngine = "native"
	core, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	headers := []networkpolicy.HTTPHeader{{Name: "X-Token", Value: "s3cret-value", Sensitive: true}}
	j, err := core.App().Manager().CreateWithOptions(ctx, srv.URL+"/secret.bin", job.CreateOptions{
		NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{HTTPHeaders: &headers},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitJob := func(m interface {
		Get(context.Context, string) (*job.Job, error)
	}, what string, cond func(*job.Job) bool) *job.Job {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			got, _ := m.Get(ctx, j.ID)
			if got != nil && cond(got) {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; last %+v", what, got)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	mgr := core.App().Manager()
	waitJob(mgr, "half", func(x *job.Job) bool { return x.CompletedBytes >= int64(len(content)/2) })
	if _, err := mgr.Pause(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(mgr, "paused", func(x *job.Job) bool { return x.Status == job.StatusPaused })
	if _, err := mgr.Resume(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(mgr, "resumed", func(x *job.Job) bool { return x.Status == job.StatusDownloading })
	deadline := time.Now().Add(10 * time.Second)
	for len(files.rangeHeaders()) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	files.release()
	core2, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core2.Shutdown(5 * time.Second) })
	done := waitJob(core2.App().Manager(), "completed", func(x *job.Job) bool { return x.Status == job.StatusCompleted || x.Status == job.StatusFailed })
	if done.Status != job.StatusCompleted {
		t.Fatalf("ended %s: %q", done.Status, done.Error)
	}
	files.mu.Lock()
	tokens := append([]string(nil), files.tokens...)
	files.mu.Unlock()
	if len(tokens) < 3 {
		t.Fatalf("expected first request, resume and re-attach; got %d requests", len(tokens))
	}
	for i, tok := range tokens {
		if tok != "s3cret-value" {
			t.Fatalf("request %d sent X-Token %q", i, tok)
		}
	}
	stored, _ := core2.App().Manager().Get(ctx, j.ID)
	for _, h := range stored.NetworkPolicy.HTTPHeaders {
		if h.Value != "" {
			t.Fatalf("secret header value stored in the job row: %+v", h)
		}
	}
}

// Changing the overall download limit in Settings reaches the built-in engine while one of its downloads is active.
func TestNativeHTTP_E2E_GlobalLimitFromSettings(t *testing.T) {
	files := &gatedFileServer{content: make([]byte, 1<<20)}
	srv := httptest.NewServer(files)
	t.Cleanup(srv.Close) // registered first, so it runs after the core (and its open download) has shut down
	root := t.TempDir()
	cfg := coreTestConfig(t, root)
	cfg.DirectEngine = "native"
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Shutdown(5 * time.Second) })
	ctx := context.Background()
	mgr := core.App().Manager()
	j, err := mgr.Create(ctx, srv.URL+"/g.bin")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		got, _ := mgr.Get(ctx, j.ID)
		if got != nil && got.Status == job.StatusDownloading && got.CompletedBytes > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("download did not start: %+v", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var req settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(`{"network":{"globalDownloadLimitBytesPerSecond":123456}}`), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := core.App().Settings().UpdatePowerSettings(ctx, &req); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	mgr.ReconcileNetworkPoliciesWithResults(ctx)
	eng, ok := core.App().Registry().Get(nativehttp.EngineName)
	if !ok {
		t.Fatal("built-in engine not registered")
	}
	got, err := eng.(job.IGlobalDownloadLimitController).GetGlobalDownloadLimit(ctx)
	if err != nil || got != 123456 {
		t.Fatalf("built-in engine global limit = %d, %v; want 123456", got, err)
	}
	files.release()
}

// HTTP-2 end to end: a per-Job connection setting splits the download into ranges; an application restart in the
// middle resumes every unfinished range from the checkpoint, and the published file is byte-identical.
func TestNativeHTTP_E2E_MultiConnectionSurvivesRestart(t *testing.T) {
	content := make([]byte, 8<<20+11)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	files := &gatedFileServer{content: content}
	srv := httptest.NewServer(files)
	t.Cleanup(srv.Close)

	root := t.TempDir()
	dbPath := filepath.Join(root, "downloader.db")
	cfg := coreTestConfig(t, root)
	cfg.DirectEngine = "native"
	core, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	conns := networkpolicy.DirectConnectionPolicy{Split: 4, MaxConnectionsPerServer: 4, MinSplitSizeBytes: 1 << 20}
	j, err := core.App().Manager().CreateWithOptions(ctx, srv.URL+"/multi.iso", job.CreateOptions{
		NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{DirectConnections: &conns},
	})
	if err != nil {
		t.Fatal(err)
	}
	wait := func(m interface {
		Get(context.Context, string) (*job.Job, error)
	}, what string, cond func(*job.Job) bool) *job.Job {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			got, _ := m.Get(ctx, j.ID)
			if got != nil && cond(got) {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; last %+v", what, got)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	wait(core.App().Manager(), "the first half", func(x *job.Job) bool { return x.CompletedBytes >= int64(len(content)/2) })
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	before := len(files.rangeHeaders())
	files.release()
	core2, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core2.Shutdown(5 * time.Second) })
	done := wait(core2.App().Manager(), "completion", func(x *job.Job) bool { return x.Status == job.StatusCompleted || x.Status == job.StatusFailed })
	if done.Status != job.StatusCompleted {
		t.Fatalf("ended %s: %q", done.Status, done.Error)
	}
	got, err := os.ReadFile(done.FinalPath)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("published file differs (%d bytes, %v)", len(got), err)
	}
	// Several connections before the restart, and only missing parts after it. How many requests that takes depends on
	// the speed of this machine: a connection that is early reads on into the next range.
	ranges := files.rangeHeaders()
	if before < 2 || len(ranges) == before {
		t.Fatalf("%d requests before the restart, all: %q", before, ranges)
	}
	for i, r := range ranges {
		if i > 0 && (!strings.HasPrefix(r, "bytes=") || strings.HasPrefix(r, "bytes=0-")) {
			t.Fatalf("request %d asks for the beginning again: %q", i+1, ranges)
		}
	}
}

// The Settings switch: choosing the built-in engine affects new downloads at once and after a restart; existing
// downloads keep their engine.
func TestNativeHTTP_E2E_SettingsSwitch(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "downloader.db")
	cfg := coreTestConfig(t, root) // startup default: built-in engine
	core, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	setEngine := func(c *desktopCore, v string) {
		t.Helper()
		var req settings.UpdateSettingsRequest
		if err := json.Unmarshal([]byte(`{"network":{"directEngine":"`+v+`"}}`), &req); err != nil {
			t.Fatal(err)
		}
		if _, err := c.App().Settings().UpdatePowerSettings(ctx, &req); err != nil {
			t.Fatal(err)
		}
		c.App().Manager().ReconcileNetworkPoliciesWithResults(ctx) // what the Settings save path runs
	}
	create := func(c *desktopCore, name string) *job.Job {
		t.Helper()
		j, err := c.App().Manager().Create(ctx, "http://127.0.0.1:9/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	before := create(core, "a.bin")
	setEngine(core, "aria2")
	after := create(core, "b.bin")
	if before.Engine != "native_http" || after.Engine != "aria2" {
		t.Fatalf("engines %q then %q", before.Engine, after.Engine)
	}
	if got, _ := core.App().Manager().Get(ctx, before.ID); got.Engine != "native_http" {
		t.Fatalf("existing job switched engine: %q", got.Engine)
	}
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	core2, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core2.Shutdown(5 * time.Second) })
	if j := create(core2, "c.bin"); j.Engine != "aria2" {
		t.Fatalf("choice not applied at startup: %q", j.Engine)
	}
	setEngine(core2, "")
	if j := create(core2, "d.bin"); j.Engine != "native_http" {
		t.Fatalf("default not restored: %q", j.Engine)
	}
}

// aria2 is chosen for one download while the settings say built-in. The download waits for aria2, also after a restart.
func TestEngineOfOneDownload_E2E(t *testing.T) {
	root := t.TempDir()
	core := startCoreForTest(t, root)
	svc := NewDesktopService(core.App(), root)
	const link = "http://127.0.0.1:9/a.bin"
	_, err := svc.CreateJob(link, "", "", "", "", "", "", nil, "wget")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	j, err := svc.CreateJob(link, "", "", "", "", "", "", nil, "aria2")
	if err != nil {
		t.Fatal(err)
	}
	waitsForAria2 := func(c *desktopCore) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			got, err := c.App().Manager().Get(context.Background(), j.ID)
			if err == nil && got.Engine == "aria2" && got.Status == job.StatusQueued && strings.HasPrefix(got.Error, "Waiting for aria2: aria2 is not reachable at ") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%+v, %v", got, err)
			}
		}
	}
	waitsForAria2(core)
	st, err := svc.GetSettings()
	if err != nil || st.DirectEngineAutomatic != nativehttp.EngineName || st.Aria2 == nil || st.Aria2.Ready || st.Aria2.CheckedAt.IsZero() {
		t.Fatalf("settings: %+v, %v", st, err)
	}
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	again := startCoreForTest(t, root)
	if st, err := again.App().Settings().GetSettings(context.Background()); err != nil || st.Aria2 == nil || st.Aria2.Ready {
		t.Fatalf("known from the start: %+v, %v", st, err)
	}
	waitsForAria2(again)
}
