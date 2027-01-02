package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/job"
)

// fakeAria2 is a JSON-RPC stand-in for the aria2 daemon. While down it drops every connection (the client sees
// a transport failure, like a stopped daemon); while up it accepts downloads and reports them active.
type fakeAria2 struct {
	up     atomic.Bool
	mu     sync.Mutex
	adds   []string
	nextID int
	task   map[string]any // answer of tellStatus, nil for a download that runs
}

func (f *fakeAria2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !f.up.Load() {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		ID     string            `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var result any = "OK"
	switch req.Method {
	case "aria2.getVersion":
		result = map[string]any{"version": "1.37.0", "enabledFeatures": []string{}}
	case "aria2.addUri":
		f.mu.Lock()
		f.nextID++
		gid := fmt.Sprintf("%016x", f.nextID)
		if len(req.Params) > 1 {
			f.adds = append(f.adds, string(req.Params[1]))
		}
		f.mu.Unlock()
		result = gid
	case "aria2.tellStatus":
		result = map[string]any{"gid": "1", "status": "active", "totalLength": "1000000", "completedLength": "1000",
			"downloadSpeed": "1000", "files": []any{}}
		if f.task != nil {
			result = f.task
		}
	case "aria2.getGlobalOption", "aria2.getOption":
		result = map[string]string{}
	}
	w.Header().Set("Content-Type", "application/json-rpc")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "jsonrpc": "2.0", "result": result})
}

func (f *fakeAria2) addCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.adds)
}

// End-to-end OBS-1 through the real desktop core (scheduler, manager, aria2 engine and client): queued downloads
// survive an aria2 outage and start on their own when aria2 returns.
func TestFollowups_E2E_EngineOutageHoldsQueueThenResumes(t *testing.T) {
	fake := &fakeAria2{}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	root := t.TempDir()
	cfg := coreTestConfig(t, root)
	cfg.Aria2RPCURL = srv.URL + "/jsonrpc"
	cfg.DirectEngine = "aria2" // this test is about aria2 outages
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		t.Fatalf("startDesktopCore: %v", err)
	}
	t.Cleanup(func() { _ = core.Shutdown(5 * time.Second) })
	if !waitWorkersAlive(core.App(), 2*time.Second) {
		t.Fatalf("workers not alive: %+v", core.App().BackgroundWorkers())
	}

	ctx := context.Background()
	mgr := core.App().Manager()
	var ids []string
	for i := 0; i < 3; i++ {
		j, err := mgr.Create(ctx, fmt.Sprintf("http://127.0.0.1:9/obs1-%d.bin", i))
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		ids = append(ids, j.ID)
	}

	// Outage phase: wait until the dispatcher has tried (reason recorded), then make sure nothing fails across
	// the first backoff window (5 s) and a retry.
	waitFor := func(what string, within time.Duration, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(within)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	snapshot := func() []*job.Job {
		out := make([]*job.Job, 0, len(ids))
		for _, id := range ids {
			j, err := mgr.Get(ctx, id)
			if err != nil {
				t.Fatalf("get %s: %v", id, err)
			}
			out = append(out, j)
		}
		return out
	}
	waitFor("the engine-wait reason", 10*time.Second, func() bool {
		for _, j := range snapshot() {
			if strings.HasPrefix(j.Error, "Waiting for aria2: ") {
				return true
			}
		}
		return false
	})
	time.Sleep(6 * time.Second) // spans the first hold expiry and the retry that follows it
	for _, j := range snapshot() {
		if j.Status != job.StatusQueued {
			t.Fatalf("job %s left QUEUED during the outage: %s (%q)", j.ID, j.Status, j.Error)
		}
	}
	if q, err := mgr.GetQueueSnapshot(ctx); err != nil || q.QueuedDownloads != 3 {
		t.Fatalf("queue during outage: %+v %v", q, err)
	} else {
		for _, item := range q.Items {
			if item.WaitingReason != "waiting_for_engine" {
				t.Fatalf("queue item %s reason %q, want waiting_for_engine", item.JobID, item.WaitingReason)
			}
		}
	}
	if fake.addCount() != 0 {
		t.Fatalf("downloads were added while aria2 was down: %d", fake.addCount())
	}

	// Recovery phase: aria2 returns; every job must start without any user action (hold is at most 20 s here).
	fake.up.Store(true)
	waitFor("all jobs to start after aria2 returned", 30*time.Second, func() bool {
		for _, j := range snapshot() {
			if j.Status != job.StatusDownloading {
				return false
			}
		}
		return true
	})
	for _, j := range snapshot() {
		if j.Error != "" {
			t.Fatalf("job %s still shows a waiting reason after starting: %q", j.ID, j.Error)
		}
	}
	if fake.addCount() != 3 {
		t.Fatalf("expected 3 addUri calls after recovery, got %d", fake.addCount())
	}
}

// End-to-end logging through the desktop setup: the log file is created under the (temporary) APPDATA, carries
// the startup line, and never contains the aria2 secret, URL query tokens or the user profile path.
func TestFollowups_E2E_LogFileRedacted(t *testing.T) {
	appData := t.TempDir()
	t.Setenv("APPDATA", appData)
	t.Setenv("ARIA2_SECRET", "e2e-disposable-secret-42")
	t.Setenv("GODOWNLOADER_LOG", "")
	prevOut, prevFlags := log.Writer(), log.Flags()
	var stderrCapture bytes.Buffer
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })

	if setupDesktopLog() == nil {
		t.Fatal("log file not set up")
	}
	home, _ := os.UserHomeDir()
	log.Printf("probe secret=e2e-disposable-secret-42 rpc params [\"token:e2e-disposable-secret-42\"]")
	log.Printf("source https://cdn.example.com/f.zip?signature=TOPSECRETSIG done")
	log.Printf("writing %s", filepath.Join(home, "AppData", "Roaming", "GoDownloader", "data"))
	log.SetOutput(&stderrCapture) // stop writing to the files, then close them so the temp folder can be removed
	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
	if desktopLogFile != nil {
		_ = desktopLogFile.Close()
		desktopLogFile = nil
	}

	data, err := os.ReadFile(filepath.Join(appData, "GoDownloader", "logs", "godownloader.log"))
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "Desktop: GoDownloader") || !strings.Contains(text, "starting; pid") {
		t.Fatalf("startup line missing:\n%s", text)
	}
	for _, leaked := range []string{"e2e-disposable-secret-42", "TOPSECRETSIG"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("%q leaked into the log:\n%s", leaked, text)
		}
	}
	if home != "" && strings.Contains(strings.ToLower(text), strings.ToLower(home)) {
		t.Fatalf("user profile path leaked into the log:\n%s", text)
	}
	if !strings.Contains(text, `%USERPROFILE%`) || !strings.Contains(text, "?<redacted>") {
		t.Fatalf("expected redaction markers missing:\n%s", text)
	}
	t.Logf("log file content:\n%s", text)
}
