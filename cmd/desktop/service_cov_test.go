package main

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/app"
	"downloader/internal/config"
	"downloader/internal/job"
	"downloader/internal/mediaauth"
	"downloader/internal/supportbundle"
	"downloader/internal/toolmanager"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// isolateCovEnv points every external dependency of the runtime at in-process fakes: aria2 and qBittorrent at a
// loopback httptest server that always fails, PATH at an empty directory (so no yt-dlp/ffmpeg/node can be probed)
// and APPDATA/USERPROFILE at temp directories (so the real %APPDATA%\GoDownloader is never touched).
func isolateCovEnv(t *testing.T) (root string, failing *httptest.Server) {
	t.Helper()
	root = t.TempDir()
	failing = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)
	emptyBin := filepath.Join(root, "emptybin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("ARIA2_RPC_URL", failing.URL+"/jsonrpc")
	t.Setenv("QBIT_URL", failing.URL)
	t.Setenv("YTDLP_PATH", filepath.Join(root, "missing-yt-dlp.exe"))
	t.Setenv("FFMPEG_PATH", filepath.Join(root, "missing-ffmpeg.exe"))
	return root, failing
}

func covConfig(root string) *config.Config {
	cfg := config.New()
	cfg.DownloadDir = filepath.Join(root, "downloads")
	cfg.DataDir = filepath.Join(root, "data")
	return cfg
}

// newCovService starts an isolated core and wraps it in a DesktopService. started=false leaves the scheduler off so
// seeded job states stay deterministic.
func newCovService(t *testing.T, started bool) (*DesktopService, *app.App, string) {
	t.Helper()
	root, _ := isolateCovEnv(t)
	cfg := covConfig(root)
	a, err := app.New(context.Background(), cfg, app.WithDBPath(filepath.Join(root, "cov.db")))
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	if err := cfg.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	if started {
		if err := a.Start(context.Background()); err != nil {
			t.Fatalf("start: %v", err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.Shutdown(ctx)
	})
	return NewDesktopService(a, root), a, root
}

func seedCovJob(t *testing.T, a *app.App, id string, status job.JobStatus, typ string) {
	t.Helper()
	j := &job.Job{ID: id, Source: "https://example.com/" + id + ".bin", Status: status, Type: typ, Engine: "aria2",
		Priority: job.JobPriorityNormal, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := a.Repo().Create(context.Background(), j); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

func wantIPCCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), "["+code+"]") {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func TestCovDesktopJobIPC(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	seedCovJob(t, a, "done", job.StatusCompleted, job.TypeDownload)
	seedCovJob(t, a, "paused", job.StatusPaused, job.TypeDownload)
	seedCovJob(t, a, "failed", job.StatusFailed, job.TypeDownload)

	t.Run("create validation", func(t *testing.T) {
		_, err := svc.CreateJob("", "", "", "", "", "", "", nil, "")
		wantIPCCode(t, err, job.ErrInvalidRequest)
		_, err = svc.CreateJob("https://example.com/a", "urgent", "", "", "", "", "", nil, "")
		wantIPCCode(t, err, job.ErrInvalidPriority)
		_, err = svc.CreateJob("https://example.com/a", "", "", "", "", "{", "", nil, "")
		wantIPCCode(t, err, job.ErrInvalidNetworkPolicy)
		_, err = svc.CreateJob("https://example.com/a", "", "", "", "", "", "{", nil, "")
		wantIPCCode(t, err, job.ErrInvalidSeedingPolicy)
		_, err = svc.CreateJob("not a url", "", "", "", "", "", "", nil, "")
		if err == nil || !strings.HasPrefix(err.Error(), "[") {
			t.Fatalf("manager rejection not mapped: %v", err)
		}
	})

	t.Run("create success", func(t *testing.T) {
		j, err := svc.CreateJob("https://example.com/file.bin", "high", "", "", "", `{}`, `{"mode":"none"}`, nil, "")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if j.Priority != job.JobPriorityHigh || j.Source != "https://example.com/file.bin" {
			t.Fatalf("created job %+v", j)
		}
		got, err := svc.GetJob(j.ID)
		if err != nil || got.ID != j.ID {
			t.Fatalf("GetJob: %v %+v", err, got)
		}
	})

	t.Run("batch", func(t *testing.T) {
		_, err := svc.CreateBatchJobs("{")
		wantIPCCode(t, err, job.ErrInvalidRequest)
		_, err = svc.CreateBatchJobs(`{"sources":[]}`)
		if err == nil {
			t.Fatal("empty batch accepted")
		}
		resp, err := svc.CreateBatchJobs(`{"sources":["https://example.com/b1.bin","https://example.com/b2.bin"]}`)
		if err != nil || resp == nil {
			t.Fatalf("batch: %v", err)
		}
	})

	t.Run("state transitions", func(t *testing.T) {
		_, err := svc.PauseJob("done")
		wantIPCCode(t, err, job.ErrInvalidJobState)
		_, err = svc.CancelJob("missing")
		wantIPCCode(t, err, job.ErrJobNotFound)
		_, err = svc.ResumeJob("done")
		wantIPCCode(t, err, job.ErrInvalidJobState)
		_, err = svc.RetryJob("done")
		wantIPCCode(t, err, job.ErrInvalidJobState)
		_, err = svc.StopSeeding("missing")
		wantIPCCode(t, err, job.ErrJobNotFound)
		_, err = svc.ReplaceJobLink("missing", "https://example.com/new.bin")
		wantIPCCode(t, err, job.ErrJobNotFound)

		resumed, err := svc.ResumeJob("paused")
		if err != nil || resumed.Status == job.StatusPaused {
			t.Fatalf("resume paused: %v %+v", err, resumed)
		}
		retried, err := svc.RetryJob("failed")
		if err != nil || retried.Status == job.StatusFailed {
			t.Fatalf("retry failed: %v %+v", err, retried)
		}
	})

	t.Run("priority and bulk", func(t *testing.T) {
		_, err := svc.SetJobPriority("done", "urgent")
		wantIPCCode(t, err, job.ErrInvalidPriority)
		_, err = svc.SetJobPriority("missing", "high")
		wantIPCCode(t, err, job.ErrJobNotFound)
		resp, err := svc.BulkAction("pause", []string{"missing"})
		if err != nil || len(resp.Results) != 1 || resp.Results[0].Success {
			t.Fatalf("bulk: %v %+v", err, resp)
		}
		_, err = svc.BulkAction("explode", []string{"done"})
		if err == nil {
			t.Fatal("invalid bulk action accepted")
		}
	})

	t.Run("format", func(t *testing.T) {
		_, err := svc.SelectFormat("missing", "22", `{"languages":["en"]}`)
		wantIPCCode(t, err, job.ErrJobNotFound)
	})

	t.Run("delete", func(t *testing.T) {
		if err := svc.DeleteJob("missing", false); err == nil {
			t.Fatal("delete missing succeeded")
		}
		if err := svc.DeleteJob("done", false); err != nil {
			t.Fatalf("delete completed: %v", err)
		}
		if j, err := svc.GetJob("done"); err == nil && j != nil {
			t.Fatalf("deleted job still present: %+v", j)
		}
	})

	t.Run("queue", func(t *testing.T) {
		if err := svc.ReorderQueue("urgent", nil); err == nil {
			t.Fatal("invalid priority accepted")
		}
		if err := svc.ReorderQueue("low", []string{}); err != nil {
			t.Fatalf("reorder empty lane: %v", err)
		}
		if err := svc.ReorderQueue("low", []string{"ghost"}); err == nil {
			t.Fatal("reorder with unknown id accepted")
		}
		snap, err := svc.GetQueueSnapshot()
		if err != nil || snap == nil {
			t.Fatalf("snapshot: %v", err)
		}
	})
}

func TestCovDesktopTorrentAndCapabilityIPC(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	seedCovJob(t, a, "dl", job.StatusCompleted, job.TypeDownload)
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	uploads := []struct {
		name, filename, data, priority string
		code                           string
	}{
		{"extension", "a.txt", b64("d4:infoe"), "", job.ErrInvalidTorrentFile},
		{"base64", "a.torrent", "!!!", "", job.ErrInvalidTorrentFile},
		{"empty", "a.torrent", "", "", job.ErrInvalidTorrentFile},
		{"not bencoded", "a.torrent", b64("xyz"), "", job.ErrInvalidTorrentFile},
		{"priority", "a.torrent", b64("d4:infoe"), "urgent", job.ErrInvalidPriority},
	}
	for _, tc := range uploads {
		t.Run("upload "+tc.name, func(t *testing.T) {
			_, err := svc.UploadTorrent(tc.filename, tc.data, tc.priority, "", "", "", "", nil)
			wantIPCCode(t, err, tc.code)
		})
	}
	t.Run("upload accepted while engine unreachable cleans temp copy", func(t *testing.T) {
		// A private temp directory makes the leak check exact and independent of other processes.
		tmp := t.TempDir()
		t.Setenv("TMP", tmp)
		t.Setenv("TEMP", tmp)
		t.Setenv("TMPDIR", tmp)
		j, err := svc.UploadTorrent("a.torrent", b64("d8:announce0:e"), "high", "", "", `{}`, `{"mode":"none"}`, []string{"udp://t.example:80"})
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		if j.Type != job.TypeTorrent || j.Priority != job.JobPriorityHigh {
			t.Fatalf("uploaded job %+v", j)
		}
		if left, _ := filepath.Glob(filepath.Join(tmp, "godownloader-*.torrent")); len(left) != 0 {
			t.Fatalf("temp torrent leaked: %v", left)
		}
	})

	_, err := svc.GetTorrentFiles("dl")
	wantIPCCode(t, err, job.ErrInvalidJobState)
	_, err = svc.StartTorrent("dl", "{", "")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	_, err = svc.StartTorrent("dl", "[]", "")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	_, err = svc.StartTorrent("missing", `[{"index":0,"priority":"normal"}]`, `{"mode":"unlimited"}`)
	wantIPCCode(t, err, job.ErrJobNotFound)

	caps, err := svc.GetJobCapabilities("dl")
	if err != nil || caps.Pause.MutableNow {
		t.Fatalf("capabilities: %v %+v", err, caps)
	}
	_, err = svc.GetJobCapabilities("missing")
	wantIPCCode(t, err, job.ErrJobNotFound)
	if profiles := svc.GetCapabilities()["profiles"]; profiles == nil {
		t.Fatal("capability profiles missing")
	}

	for _, src := range []string{`"https://example.com/a.bin"`, `["https://example.com/a.bin"]`} {
		if _, err := svc.ResolveCapabilities(src, ""); err != nil {
			t.Fatalf("resolve %s: %v", src, err)
		}
	}
	for _, bad := range []string{`42`, `""`, `[]`} {
		_, err := svc.ResolveCapabilities(bad, "")
		wantIPCCode(t, err, job.ErrInvalidRequest)
	}

	_, err = svc.UpdateJobNetwork("dl", "{")
	wantIPCCode(t, err, job.ErrInvalidNetworkPolicy)
	_, err = svc.UpdateJobNetwork("dl", "{}")
	wantIPCCode(t, err, job.ErrInvalidNetworkPolicy)
	_, err = svc.AddTorrentTrackers("dl", []string{"udp://t.example:80"})
	wantIPCCode(t, err, job.ErrInvalidJobState)
	_, err = svc.UpdateSeedingPolicy("dl", "{")
	wantIPCCode(t, err, job.ErrInvalidSeedingPolicy)
	_, err = svc.UpdateSeedingPolicy("missing", `{"mode":"none"}`)
	wantIPCCode(t, err, job.ErrJobNotFound)
}

func TestCovDesktopSettingsIPC(t *testing.T) {
	svc, _, root := newCovService(t, false)
	_, err := svc.UpdateSettings("{")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	_, err = svc.UpdateSettings(`{"queue":{"maxConcurrentDownloads":-3}}`)
	wantIPCCode(t, err, job.ErrInvalidRequest)

	st, err := svc.UpdateSettings(`{}`)
	if err != nil || st == nil {
		t.Fatalf("empty update: %v", err)
	}
	st, err = svc.UpdateSettings(`{"queue":{"maxConcurrentDownloads":2}}`)
	if err != nil || st.Queue.MaxConcurrentDownloads != 2 {
		t.Fatalf("queue update: %v %+v", err, st)
	}
	newDir := filepath.Join(root, "elsewhere")
	body, _ := json.Marshal(map[string]any{"storage": map[string]any{"defaultDownloadDirectory": newDir}})
	st, err = svc.UpdateSettings(string(body))
	if err != nil || st.Storage.DefaultDownloadDirectory != newDir {
		t.Fatalf("storage update: %v %+v", err, st)
	}
	st, err = svc.UpdateSettings(`{"network":{"globalDownloadLimitBytesPerSecond":4096}}`)
	if err != nil || st.Network.GlobalDownloadLimitBytesPerSecond != 4096 {
		t.Fatalf("network update: %v", err)
	}
	got, err := svc.GetSettings()
	if err != nil || got.Network.GlobalDownloadLimitBytesPerSecond != 4096 {
		t.Fatalf("settings not persisted: %v", err)
	}
}

func TestCovDesktopCategoryIPC(t *testing.T) {
	svc, _, root := newCovService(t, false)
	rel, err := svc.CreateCategory("CovRel", "covrel")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasSuffix(rel.ResolvedDirectory, "covrel") || !filepath.IsAbs(rel.ResolvedDirectory) {
		t.Fatalf("relative category resolved to %q", rel.ResolvedDirectory)
	}
	absDir := filepath.Join(root, "abs")
	abs, err := svc.CreateCategory("CovAbs", absDir)
	if err != nil || abs.ResolvedDirectory != absDir {
		t.Fatalf("create abs: %v %+v", err, abs)
	}
	_, err = svc.CreateCategory("CovRel", "dup")
	wantIPCCode(t, err, job.ErrCategoryNameConflict)

	_, err = svc.UpdateCategory("", "x", "y")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	_, err = svc.UpdateCategory("missing", "x", "y")
	wantIPCCode(t, err, job.ErrCategoryNotFound)
	_, err = svc.UpdateCategory(rel.ID, "CovAbs", "covrel")
	wantIPCCode(t, err, job.ErrCategoryNameConflict)
	upd, err := svc.UpdateCategory(rel.ID, "CovRel2", absDir)
	if err != nil || upd.Name != "CovRel2" || upd.ResolvedDirectory != absDir {
		t.Fatalf("update: %v %+v", err, upd)
	}
	upd, err = svc.UpdateCategory(rel.ID, "CovRel3", "again")
	if err != nil || !strings.HasSuffix(upd.ResolvedDirectory, "again") {
		t.Fatalf("update relative: %v %+v", err, upd)
	}

	if err := svc.DeleteCategory(""); err == nil {
		t.Fatal("empty id delete accepted")
	}
	if err := svc.DeleteCategory("missing"); err == nil {
		t.Fatal("missing delete accepted")
	}
	if err := svc.DeleteCategory(abs.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	cats, err := svc.GetCategories()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cats {
		if c.ID == abs.ID {
			t.Fatal("deleted category still listed")
		}
	}
}

func TestCovDesktopTrackerIPC(t *testing.T) {
	svc, _, _ := newCovService(t, false)
	list := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("udp://tracker.example:80/announce\n"))
	}))
	defer list.Close()

	_, err := svc.CreateTrackerSource("", "ftp://x", true, 10)
	if err == nil {
		t.Fatal("invalid tracker source accepted")
	}
	src, err := svc.CreateTrackerSource("Cov", list.URL+"/list.txt", true, 3600)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	upd, err := svc.UpdateTrackerSource(src.ID, "Cov2", list.URL+"/list.txt", true, 3600)
	if err != nil || upd.Name != "Cov2" {
		t.Fatalf("update: %v %+v", err, upd)
	}
	_, err = svc.UpdateTrackerSource("missing", "x", list.URL, true, 3600)
	if err == nil {
		t.Fatal("update missing succeeded")
	}
	refreshed, err := svc.RefreshTrackerSource(src.ID)
	if err != nil || refreshed.ID != src.ID {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := svc.RefreshTrackerSource("missing"); err == nil {
		t.Fatal("refresh missing succeeded")
	}
	sum, err := svc.RefreshAllTrackerSources()
	if err != nil || sum.FailureCount != 0 {
		t.Fatalf("refresh all: %v %+v", err, sum)
	}
	all, err := svc.GetTrackerSources()
	if err != nil || len(all) != 1 {
		t.Fatalf("list: %v %d", err, len(all))
	}
	if err := svc.DeleteTrackerSource(src.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := svc.DeleteTrackerSource(src.ID); err == nil {
		t.Fatal("double delete succeeded")
	}
}

func TestCovDesktopMediaAuthIPC(t *testing.T) {
	svc, _, _ := newCovService(t, false)
	st, err := svc.GetMediaAuthSettings()
	if err != nil || st == nil {
		t.Fatalf("get: %v", err)
	}
	_, err = svc.UpdateMediaAuthSettings("{")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	_, err = svc.UpdateMediaAuthSettings(`{"mode":"nonsense"}`)
	wantIPCCode(t, err, job.ErrInvalidRequest)

	_, err = svc.ImportMediaCookies(strings.Repeat("x", mediaauth.MaxCookieFileSize+1))
	wantIPCCode(t, err, job.ErrInvalidRequest)
	_, err = svc.ImportMediaCookies("definitely not cookies")
	if err == nil {
		t.Fatal("invalid cookie content accepted")
	}
	st, err = svc.DeleteMediaCookies()
	if err != nil || st == nil {
		t.Fatalf("delete cookies: %v", err)
	}
}

func TestCovDesktopSyncAndEvents(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	snap, err := svc.GetSyncSnapshot()
	if err != nil || snap == nil {
		t.Fatalf("snapshot: %v", err)
	}
	cur := a.Manager().GetCurrentCursor(context.Background())
	res, err := svc.GetEventsAfter(cur + 5)
	if err != nil || !res.GapDetected || len(res.Events) != 0 {
		t.Fatalf("future cursor: %v %+v", err, res)
	}
	if _, err := svc.CreateJob("https://example.com/evt.bin", "", "", "", "", "", "", nil, ""); err != nil {
		t.Fatal(err)
	}
	svc.EmitDiagnosticEvent("tok-1")
	res, err = svc.GetEventsAfter(cur)
	if err != nil || res.CurrentCursor <= 0 {
		t.Fatalf("replay: %v %+v", err, res)
	}
	if !res.GapDetected && len(res.Events) == 0 {
		t.Fatalf("replay returned neither events nor a gap: %+v", res)
	}
	svc.RecordDiagnosticDelivery("other-token")
	if svc.GetDiagnosticEventDeliveryCount() != 0 {
		t.Fatal("delivery with mismatched token counted")
	}
	svc.RecordDiagnosticDelivery("tok-1")
	if svc.GetDiagnosticEventDeliveryCount() != 1 {
		t.Fatal("matching delivery not counted")
	}
}

func readStatusFile(t *testing.T, root string) SingleInstanceStatus {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "single_instance_status.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st SingleInstanceStatus
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestCovDesktopTrayCountersAndWailsNilSafety(t *testing.T) {
	root := t.TempDir()
	svc := NewDesktopService(nil, root)
	svc.setWailsContext(nil, nil)
	svc.recordTrayShow()
	svc.recordTrayShow()
	svc.recordTrayQuit()
	st := readStatusFile(t, root)
	if st.TrayShowCount != 2 || st.TrayQuitCount != 1 || !st.CloseToTray {
		t.Fatalf("persisted status %+v", st)
	}
	svc.setAutostartController(&testAutostartController{enabled: true})
	svc.persistStatus()
	if st := readStatusFile(t, root); !st.AutostartEnabled {
		t.Fatal("autostart state not persisted")
	}
	// No Wails app: dialogs and window calls are safe no-ops.
	svc.ShowNativeDialog("t", "m")
	svc.ReloadMainWindow()

	if sum, err := svc.GetRecoverySummary(); err != nil || sum == nil {
		t.Fatalf("recovery summary without core: %v", err)
	}
	_, err := svc.GetEventsAfter(0)
	wantIPCCode(t, err, job.ErrInternalError)
	_, err = svc.SetCloseToTray(true)
	wantIPCCode(t, err, job.ErrInvalidRequest)
	prefs, err := svc.GetDesktopPreferences()
	if err != nil || !prefs.CloseToTray || !prefs.AutostartEnabled {
		t.Fatalf("prefs without core: %v %+v", err, prefs)
	}
	_, err = svc.ExportSupportBundle()
	wantIPCCode(t, err, job.ErrInternalError)
	svc.Quit() // no lifecycle, no core, no Wails app: must not panic
}

func TestCovDesktopToolIPC(t *testing.T) {
	noCore := NewDesktopService(nil, "")
	checks := map[string]func() error{
		"status":  func() error { _, err := noCore.GetYtdlpToolStatus(); return err },
		"deps":    func() error { _, err := noCore.GetMediaDependencyStatus(); return err },
		"install": func() error { _, err := noCore.InstallYtdlp(); return err },
		"update":  func() error { _, err := noCore.UpdateYtdlp(); return err },
		"check":   func() error { _, err := noCore.CheckYtdlpUpdate(); return err },
	}
	for name, fn := range checks {
		if err := fn(); err == nil || !strings.HasPrefix(err.Error(), "[TOOLS_UNAVAILABLE]") {
			t.Fatalf("%s without core: %v", name, err)
		}
	}

	for _, tc := range []struct {
		err  error
		code string
	}{
		{toolmanager.ErrUnsupportedPlatform, "UNSUPPORTED_PLATFORM"},
		{toolmanager.ErrToolInUse, "TOOL_IN_USE"},
		{errors.New("other"), "ACTIVATION_FAILED"},
	} {
		got := toolIPCError(tc.err)
		if !strings.HasPrefix(got.Error(), "["+tc.code+"] ") {
			t.Fatalf("toolIPCError(%v) = %v", tc.err, got)
		}
	}

	svc, _, root := newCovService(t, false)
	status, err := svc.GetYtdlpToolStatus()
	if err != nil || status.Tool != "yt-dlp" || status.Available {
		t.Fatalf("status with missing yt-dlp: %v %+v", err, status)
	}
	deps, err := svc.GetMediaDependencyStatus()
	if err != nil || deps == nil {
		t.Fatalf("deps: %v", err)
	}
	raw, _ := json.Marshal(deps)
	if strings.Contains(string(raw), strings.ReplaceAll(root, `\`, `\\`)) {
		t.Fatalf("dependency status leaks local paths: %s", raw)
	}
}

func TestCovDesktopExportSupportBundleDefaultBuilder(t *testing.T) {
	svc, _, root := newCovService(t, false)
	lc := NewDesktopLifecycle()
	lc.SetCloseToTray(false)
	svc.setLifecycle(lc)
	svc.setAutostartController(&testAutostartController{enabled: true})

	dest := filepath.Join(root, "bundle.zip")
	svc.setSaveDialogRunner(func(string) (string, error) { return dest, nil })
	res, err := svc.ExportSupportBundle()
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if res.Status != "saved" || res.FileName != "bundle.zip" {
		t.Fatalf("result %+v", res)
	}
	zr, err := zip.OpenReader(dest)
	if err != nil {
		t.Fatalf("bundle is not a zip: %v", err)
	}
	defer zr.Close()
	if len(zr.File) == 0 {
		t.Fatal("bundle is empty")
	}

	svc.setBundleBuilder(func(context.Context, string, supportbundle.HostSnapshot) (supportbundle.SupportBundleExportResult, error) {
		return supportbundle.SupportBundleExportResult{}, errors.New("disk full at " + dest)
	})
	_, err = svc.ExportSupportBundle()
	wantIPCCode(t, err, job.ErrInternalError)
	if strings.Contains(err.Error(), dest) {
		t.Fatalf("export error leaks destination path: %v", err)
	}
}

func TestCovDesktopServiceAfterQuitReportsErrors(t *testing.T) {
	svc, a, _ := newCovService(t, true)
	if !waitWorkersAlive(a, 2*time.Second) {
		t.Fatal("workers not alive")
	}
	svc.Quit() // no lifecycle: shuts the core down directly
	if waitWorkersAlive(a, 20*time.Millisecond) {
		t.Fatal("workers still alive after Quit")
	}
	if _, err := svc.GetJobs(); err == nil {
		t.Fatal("GetJobs after shutdown succeeded")
	}
	if _, err := svc.GetJob("x"); err == nil {
		t.Fatal("GetJob after shutdown succeeded")
	}
	if _, err := svc.GetQueueSnapshot(); err == nil {
		t.Fatal("GetQueueSnapshot after shutdown succeeded")
	}
	if _, err := svc.GetSyncSnapshot(); err == nil {
		t.Fatal("GetSyncSnapshot after shutdown succeeded")
	}
	if _, err := svc.GetCategories(); err == nil {
		t.Fatal("GetCategories after shutdown succeeded")
	}
	if _, err := svc.GetTrackerSources(); err == nil {
		t.Fatal("GetTrackerSources after shutdown succeeded")
	}
	if _, err := svc.GetMediaAuthSettings(); err == nil {
		t.Fatal("GetMediaAuthSettings after shutdown succeeded")
	}
	if _, err := svc.DeleteMediaCookies(); err == nil {
		t.Fatal("DeleteMediaCookies after shutdown succeeded")
	}
	if _, err := svc.SetCloseToTray(false); err == nil {
		t.Fatal("SetCloseToTray after shutdown succeeded")
	}
}

func TestCovLifecycleHelpers(t *testing.T) {
	l := NewDesktopLifecycle()
	if l.IsTrayConfigured() {
		t.Fatal("tray configured by default")
	}
	l.SetTrayConfigured(true)
	if !l.IsTrayConfigured() {
		t.Fatal("SetTrayConfigured not recorded")
	}
	// Hide-to-tray cancels the close event.
	ev := application.NewWindowEvent()
	l.HandleWindowClosing(ev, nil)
	if !ev.IsCancelled() {
		t.Fatal("close event not cancelled while hiding to tray")
	}
	l.SetCloseToTray(false)
	ev = application.NewWindowEvent()
	l.HandleWindowClosing(ev, nil)
	if ev.IsCancelled() {
		t.Fatal("close event cancelled with close-to-tray disabled")
	}
	l.ShowMainWindow() // nil window: no-op
	showMainWindow(nil)
}

func TestCovDesktopSuccessPathsOnSeededJobs(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	ctx := context.Background()
	seedCovJob(t, a, "q1", job.StatusQueued, job.TypeDownload)
	seedCovJob(t, a, "q2", job.StatusQueued, job.TypeDownload)
	seedCovJob(t, a, "p1", job.StatusPaused, job.TypeDownload)

	paused, err := svc.PauseJob("q1")
	if err != nil || paused.Status != job.StatusPaused {
		t.Fatalf("pause queued: %v %+v", err, paused)
	}
	cancelled, err := svc.CancelJob("q2")
	if err != nil || cancelled.Status != job.StatusCancelled {
		t.Fatalf("cancel queued: %v %+v", err, cancelled)
	}
	if stored, _ := a.Repo().GetByID(ctx, "q2"); stored.Status != job.StatusCancelled {
		t.Fatalf("cancel not persisted: %s", stored.Status)
	}
	high, err := svc.SetJobPriority("p1", "high")
	if err != nil || high.Priority != job.JobPriorityHigh {
		t.Fatalf("priority: %v %+v", err, high)
	}
	limited, err := svc.UpdateJobNetwork("p1", `{"downloadLimitBytesPerSecond":1024}`)
	if err != nil {
		t.Fatalf("network limit on paused job: %v", err)
	}
	if limited.NetworkPolicy.DownloadLimitBytesPerSecond != 1024 {
		t.Fatalf("limit not applied: %+v", limited.NetworkPolicy)
	}
	link := &job.Job{ID: "l1", Source: "https://example.com/old.bin", Status: job.StatusPaused, Type: job.TypeDownload, Engine: "native_http",
		Priority: job.JobPriorityNormal, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := a.Repo().Create(ctx, link); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	if got, err := svc.ReplaceJobLink("l1", server.URL+"/new.bin"); err != nil || got.Source != server.URL+"/new.bin" || got.Status == job.StatusPaused {
		t.Fatalf("new link: %v %+v", err, got)
	}
	link.ID, link.Status, link.FinalPath = "f1", job.StatusCompleted, filepath.Join(t.TempDir(), "abc.txt")
	if err := errors.Join(os.WriteFile(link.FinalPath, []byte("abc"), 0o600), a.Repo().Create(ctx, link)); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.CompareJobChecksum(ctx, "f1", "900150983cd24fb0d6963f7d28e17f72"); err != nil || !got.Matches || got.Algorithm != "MD5" {
		t.Fatalf("checksum: %v %+v", err, got)
	}
	_, err = svc.CompareJobChecksum(ctx, "f1", "abc")
	wantIPCCode(t, err, job.ErrInvalidRequest)
	if toIPCError(nil) != nil {
		t.Fatal("toIPCError(nil) must be nil")
	}
}

func TestCovDesktopMediaAuthSuccess(t *testing.T) {
	svc, _, _ := newCovService(t, false)
	st, err := svc.UpdateMediaAuthSettings(`{"mode":"none"}`)
	if err != nil || st.Mode != mediaauth.ModeNone {
		t.Fatalf("update none: %v %+v", err, st)
	}
	cookies := "# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\tname\tvalue\n"
	st, err = svc.ImportMediaCookies(cookies)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !st.HasCookieFile {
		t.Fatalf("cookies not recorded: %+v", st)
	}
	st, err = svc.DeleteMediaCookies()
	if err != nil || st.HasCookieFile {
		t.Fatalf("delete: %v %+v", err, st)
	}
}

func TestCovDesktopQuitDelegatesToLifecycle(t *testing.T) {
	svc := NewDesktopService(nil, "")
	lc := NewDesktopLifecycle()
	svc.setLifecycle(lc)
	svc.Quit()
	if !lc.IsQuitting() {
		t.Fatal("Quit did not delegate to the lifecycle coordinator")
	}
	// A second Quit is idempotent.
	svc.Quit()
}
