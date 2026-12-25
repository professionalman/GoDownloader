package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/config"
	"downloader/internal/database"
	"downloader/internal/engine"
	"downloader/internal/events"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
	"downloader/internal/storage"
	"downloader/internal/toolmanager"
	"downloader/internal/tracker"

	"github.com/gorilla/mux"
)

// covEnv is a fully wired router over a real temp SQLite database with auth disabled.
type covEnv struct {
	router  http.Handler
	db      *database.DB
	jobs    *database.SQLiteJobRepository
	queue   *database.SQLiteQueueRepository
	mgr     *job.Manager
	cfg     *config.Config
	catRepo storage.ICategoryRepository
}

func newCovEnv(t *testing.T, extra ...any) *covEnv {
	t.Helper()
	tempDir := t.TempDir()
	db, err := database.New(filepath.Join(tempDir, "cov.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	jobRepo := database.NewSQLiteJobRepository(db)
	queueRepo := database.NewSQLiteQueueRepository(db)
	settingsRepo := database.NewSQLiteSettingsRepository(db)
	catRepo := storage.NewSQLiteCategoryRepository(db.Conn())
	downloadDir := filepath.Join(tempDir, "downloads")
	dataDir := filepath.Join(tempDir, "data")
	webDir := filepath.Join(tempDir, "web")
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html>spa-index</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	settingsSvc := settings.NewSettingsService(settingsRepo, downloadDir, dataDir)
	storageSvc := storage.NewStorageService(catRepo, settingsSvc, storage.NewOSFreeSpaceProvider(), downloadDir, dataDir)
	bus := events.NewInMemoryBus()
	registry := engine.NewRegistry()
	deps := []any{catRepo}
	for _, dep := range extra {
		if reg, ok := dep.(*engine.Registry); ok {
			registry = reg
			continue
		}
		deps = append(deps, dep)
	}
	mgr := job.NewManager(jobRepo, registry, bus, downloadDir, nil, dataDir)
	mgr.SetQueueRepository(queueRepo)
	mgr.SetSettingsService(settingsSvc)
	mgr.SetStorageService(storageSvc)
	cfg := &config.Config{DownloadDir: downloadDir, DataDir: dataDir, WebDir: webDir, DisableAuth: true}
	router := NewRouter(cfg, mgr, events.NewSSEHandler(bus), settingsSvc, deps...)
	return &covEnv{router: router, db: db, jobs: jobRepo, queue: queueRepo, mgr: mgr, cfg: cfg, catRepo: catRepo}
}

func (e *covEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func (e *covEnv) seed(t *testing.T, id string, status job.JobStatus, typ string) *job.Job {
	t.Helper()
	j := &job.Job{ID: id, Source: "https://example.com/" + id + ".zip", Status: status, Type: typ,
		Priority: job.JobPriorityNormal, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.jobs.Create(context.Background(), j); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
	return j
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

type routeCase struct {
	name, method, path, body string
	status                   int
	code                     string // expected error code when non-empty
}

func runRouteCases(t *testing.T, env *covEnv, cases []routeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(t, tc.method, tc.path, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("%s %s: status %d, want %d; body=%s", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
			}
			if tc.code != "" {
				if got := errorCode(t, rec); got != tc.code {
					t.Fatalf("%s %s: code %q, want %q", tc.method, tc.path, got, tc.code)
				}
			}
		})
	}
}

func TestCovJobRoutes_ErrorMapping(t *testing.T) {
	env := newCovEnv(t)
	env.seed(t, "done", job.StatusCompleted, job.TypeDownload)
	runRouteCases(t, env, []routeCase{
		{"get missing", "GET", "/api/v1/jobs/missing", "", 404, job.ErrJobNotFound},
		{"pause missing", "POST", "/api/v1/jobs/missing/pause", "", 404, job.ErrJobNotFound},
		{"resume missing", "POST", "/api/v1/jobs/missing/resume", "", 404, job.ErrJobNotFound},
		{"retry missing", "POST", "/api/v1/jobs/missing/retry", "", 404, job.ErrJobNotFound},
		{"cancel missing", "POST", "/api/v1/jobs/missing/cancel", "", 404, job.ErrJobNotFound},
		{"stop seeding missing", "POST", "/api/v1/jobs/missing/stop-seeding", "", 404, job.ErrJobNotFound},
		{"torrent files missing", "GET", "/api/v1/jobs/missing/torrent/files", "", 404, job.ErrJobNotFound},
		{"torrent files non torrent", "GET", "/api/v1/jobs/done/torrent/files", "", 409, job.ErrInvalidJobState},
		{"pause completed", "POST", "/api/v1/jobs/done/pause", "", 409, job.ErrInvalidJobState},
		{"capabilities missing", "GET", "/api/v1/jobs/missing/capabilities", "", 404, job.ErrJobNotFound},
		{"capabilities no engine", "GET", "/api/v1/jobs/done/capabilities", "", 503, job.ErrEngineError},
		{"network bad body", "PUT", "/api/v1/jobs/done/network", `{"bogus":1}`, 400, job.ErrInvalidNetworkPolicy},
		{"network missing job", "PUT", "/api/v1/jobs/missing/network", `{"downloadLimitBytesPerSecond":1}`, 404, job.ErrJobNotFound},
		{"network empty update", "PUT", "/api/v1/jobs/done/network", `{}`, 400, job.ErrInvalidNetworkPolicy},
		{"trackers bad body", "POST", "/api/v1/jobs/done/torrent/trackers", `[`, 400, job.ErrInvalidTrackerURL},
		{"trackers non torrent", "POST", "/api/v1/jobs/done/torrent/trackers", `{"trackers":["udp://t.example:80"]}`, 409, job.ErrInvalidJobState},
		{"seeding bad body", "PUT", "/api/v1/jobs/done/torrent/seeding-policy", `{"x":1}`, 400, job.ErrInvalidSeedingPolicy},
		{"seeding missing job", "PUT", "/api/v1/jobs/missing/torrent/seeding-policy", `{"mode":"none"}`, 404, job.ErrJobNotFound},
		{"priority bad body", "PUT", "/api/v1/jobs/done/priority", `{`, 400, job.ErrInvalidRequest},
		{"priority invalid", "PUT", "/api/v1/jobs/done/priority", `{"priority":"urgent"}`, 400, job.ErrInvalidPriority},
		{"priority missing job", "PUT", "/api/v1/jobs/missing/priority", `{"priority":"high"}`, 404, job.ErrJobNotFound},
		{"start torrent missing job", "POST", "/api/v1/jobs/missing/torrent/start", `{"files":[{"index":0,"priority":"normal"}]}`, 404, job.ErrJobNotFound},
		{"select format bad body", "POST", "/api/v1/jobs/done/format", `{`, 400, job.ErrInvalidRequest},
		{"create bad body", "POST", "/api/v1/jobs", `{"unknown":true}`, 400, job.ErrInvalidRequest},
		{"create empty source", "POST", "/api/v1/jobs", `{"source":""}`, 400, job.ErrInvalidRequest},
		{"create invalid priority", "POST", "/api/v1/jobs", `{"source":"https://example.com/a.zip","priority":"urgent"}`, 400, job.ErrInvalidPriority},
		{"batch bad body", "POST", "/api/v1/jobs/batch", `{"nope":1}`, 400, job.ErrInvalidRequest},
		{"bulk bad body", "POST", "/api/v1/jobs/bulk", `{`, 400, job.ErrInvalidRequest},
		{"reorder bad body", "PUT", "/api/v1/queue/reorder", `{`, 400, job.ErrInvalidRequest},
		{"reorder invalid priority", "PUT", "/api/v1/queue/reorder", `{"priority":"urgent","jobIds":[]}`, 400, job.ErrInvalidPriority},
		{"resolve empty", "POST", "/api/v1/capabilities/resolve", `{}`, 400, job.ErrInvalidRequest},
		{"resolve wrong type", "POST", "/api/v1/capabilities/resolve", `{"source":42}`, 400, job.ErrInvalidRequest},
		{"resolve empty string", "POST", "/api/v1/capabilities/resolve", `{"source":""}`, 400, job.ErrInvalidRequest},
		{"folder without link", "POST", "/api/v1/folders/list", `{}`, 400, job.ErrInvalidRequest},
		{"folder of another site", "POST", "/api/v1/folders/list", `{"source":"https://example.com/"}`, 400, job.ErrInvalidURL},
		{"resolve empty array", "POST", "/api/v1/capabilities/resolve", `{"source":[]}`, 400, job.ErrInvalidRequest},
		{"tracker sources unavailable", "GET", "/api/v1/tracker-sources", "", 500, job.ErrInternalError},
		{"tracker create unavailable", "POST", "/api/v1/tracker-sources", `{}`, 500, job.ErrInternalError},
		{"tracker update unavailable", "PUT", "/api/v1/tracker-sources/x", `{}`, 500, job.ErrInternalError},
		{"tracker delete unavailable", "DELETE", "/api/v1/tracker-sources/x", "", 500, job.ErrInternalError},
		{"tracker refresh unavailable", "POST", "/api/v1/tracker-sources/x/refresh", "", 500, job.ErrInternalError},
		{"tracker refresh all unavailable", "POST", "/api/v1/tracker-sources/refresh", "", 500, job.ErrInternalError},
		{"media auth get unavailable", "GET", "/api/v1/media-auth", "", 500, job.ErrInternalError},
		{"media auth put unavailable", "PUT", "/api/v1/media-auth", `{}`, 500, job.ErrInternalError},
		{"media cookies import unavailable", "POST", "/api/v1/media-auth/cookies", "", 500, job.ErrInternalError},
		{"media cookies delete unavailable", "DELETE", "/api/v1/media-auth/cookies", "", 500, job.ErrInternalError},
		{"settings bad body", "PUT", "/api/v1/settings", `{"nope":1}`, 400, job.ErrInvalidRequest},
	})
}

func TestCovJobRoutes_SuccessPaths(t *testing.T) {
	env := newCovEnv(t)
	ctx := context.Background()
	env.seed(t, "q1", job.StatusQueued, job.TypeDownload)
	env.seed(t, "q2", job.StatusQueued, job.TypeDownload)
	env.seed(t, "f1", job.StatusFailed, job.TypeDownload)

	decode := func(t *testing.T, rec *httptest.ResponseRecorder, v any) {
		t.Helper()
		if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
	}

	t.Run("get job", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/jobs/q1", "")
		var j job.Job
		decode(t, rec, &j)
		if rec.Code != 200 || j.ID != "q1" {
			t.Fatalf("status %d job %+v", rec.Code, j)
		}
	})

	t.Run("pause queued persists paused", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/jobs/q1/pause", "")
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		stored, _ := env.jobs.GetByID(ctx, "q1")
		if stored.Status != job.StatusPaused {
			t.Fatalf("stored status %s", stored.Status)
		}
	})

	t.Run("set priority", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/jobs/q2/priority", `{"priority":"high"}`)
		var j job.Job
		decode(t, rec, &j)
		if rec.Code != 200 || j.Priority != job.JobPriorityHigh {
			t.Fatalf("status %d priority %s body %s", rec.Code, j.Priority, rec.Body.String())
		}
	})

	t.Run("cancel queued", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/jobs/q2/cancel", "")
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		stored, _ := env.jobs.GetByID(ctx, "q2")
		if stored.Status != job.StatusCancelled {
			t.Fatalf("stored status %s", stored.Status)
		}
	})

	t.Run("bulk returns per item results", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/jobs/bulk", `{"jobIds":["missing"],"action":"pause"}`)
		var resp job.BulkActionResponse
		decode(t, rec, &resp)
		if rec.Code != 200 || len(resp.Results) != 1 || resp.Results[0].Success {
			t.Fatalf("status %d resp %+v", rec.Code, resp)
		}
	})

	t.Run("queue snapshot", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/queue", "")
		if rec.Code != 200 || !json.Valid(rec.Body.Bytes()) {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("reorder empty lane", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/queue/reorder", `{"priority":"low","jobIds":[]}`)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("get settings", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/settings", "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "queue") {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("update settings no sections returns current", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/settings", `{}`)
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("update queue settings", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/settings", `{"queue":{"maxConcurrentDownloads":2}}`)
		var st settings.AppSettings
		decode(t, rec, &st)
		if rec.Code != 200 || st.Queue.MaxConcurrentDownloads != 2 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("update queue settings invalid", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/settings", `{"queue":{"maxConcurrentDownloads":-5}}`)
		if rec.Code != 400 || errorCode(t, rec) != job.ErrInvalidRequest {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("capabilities profiles", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/capabilities", "")
		// No engines are registered, so the profile map is present but empty.
		var body map[string]map[string]any
		decode(t, rec, &body)
		if profiles, ok := body["profiles"]; rec.Code != 200 || !ok || profiles == nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	for _, src := range []string{`"https://example.com/a.zip"`, `["https://example.com/a.zip","magnet:?xt=urn:btih:abc"]`} {
		t.Run("resolve "+src, func(t *testing.T) {
			rec := env.do(t, "POST", "/api/v1/capabilities/resolve", `{"source":`+src+`}`)
			if rec.Code != 200 || !json.Valid(rec.Body.Bytes()) {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("config exposes download dir", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/config", "")
		var body map[string]string
		decode(t, rec, &body)
		if rec.Code != 200 || body["downloadDir"] != env.cfg.DownloadDir {
			t.Fatalf("status %d: %v", rec.Code, body)
		}
	})

	t.Run("spa static index", func(t *testing.T) {
		rec := env.do(t, "GET", "/", "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "spa-index") {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("categories nil repo returns empty list", func(t *testing.T) {
		h := NewHandler(env.mgr)
		rec := httptest.NewRecorder()
		h.GetCategories(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestCovCreateJob_ManagerError(t *testing.T) {
	env := newCovEnv(t)
	rec := env.do(t, "POST", "/api/v1/jobs", `{"source":"not a url"}`)
	if rec.Code < 400 || rec.Code >= 600 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code == "" {
		t.Fatalf("missing error code: %s", rec.Body.String())
	}
}

func TestCovBatch_ManagerError(t *testing.T) {
	env := newCovEnv(t)
	rec := env.do(t, "POST", "/api/v1/jobs/batch", `{"sources":[]}`)
	if rec.Code != 400 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCovStorageFailuresReturn500(t *testing.T) {
	env := newCovEnv(t)
	env.db.Close()
	runRouteCases(t, env, []routeCase{
		{"jobs", "GET", "/api/v1/jobs", "", 500, job.ErrInternalError},
		{"snapshot", "GET", "/api/v1/sync/snapshot", "", 500, job.ErrInternalError},
		{"categories", "GET", "/api/v1/categories", "", 500, job.ErrInternalError},
		{"queue", "GET", "/api/v1/queue", "", 500, job.ErrInternalError},
	})
}

func TestCovSettingsUnavailable(t *testing.T) {
	h := NewHandler(nil)
	for name, fn := range map[string]http.HandlerFunc{"get": h.GetSettings, "update": h.UpdateSettings} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest("PUT", "/", strings.NewReader(`{}`)))
		if rec.Code != 500 || errorCode(t, rec) != job.ErrInternalError {
			t.Fatalf("%s: status %d: %s", name, rec.Code, rec.Body.String())
		}
	}
	// SetSettingsService wires the dependency later.
	env := newCovEnv(t)
	settingsSvc := settings.NewSettingsService(database.NewSQLiteSettingsRepository(env.db), env.cfg.DownloadDir, env.cfg.DataDir)
	h.SetSettingsService(settingsSvc)
	rec := httptest.NewRecorder()
	h.GetSettings(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 {
		t.Fatalf("after SetSettingsService: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCovCategories_ErrorPaths(t *testing.T) {
	env := newCovEnv(t)
	runRouteCases(t, env, []routeCase{
		{"create bad json", "POST", "/api/v1/categories", `{`, 400, job.ErrInvalidRequest},
		{"create empty name", "POST", "/api/v1/categories", `{"name":"","directory":"x"}`, 400, job.ErrCategoryNameConflict},
		{"update bad json", "PUT", "/api/v1/categories/abc", `{`, 400, job.ErrInvalidRequest},
		{"update missing", "PUT", "/api/v1/categories/abc", `{"name":"n","directory":"d"}`, 404, job.ErrCategoryNotFound},
		{"delete missing", "DELETE", "/api/v1/categories/abc", "", 404, job.ErrCategoryNotFound},
	})

	// Absolute directory is reported unchanged as the resolved directory.
	absDir := filepath.Join(t.TempDir(), "abs")
	body, _ := json.Marshal(map[string]string{"name": "Abs", "directory": absDir})
	rec := env.do(t, "POST", "/api/v1/categories", string(body))
	var created storage.CategoryResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if rec.Code != 201 || created.ResolvedDirectory != absDir {
		t.Fatalf("create abs: %d %s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, "POST", "/api/v1/categories", `{"name":"Rel","directory":"rel"}`)
	var rel storage.CategoryResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &rel)
	if rec.Code != 201 {
		t.Fatalf("create rel: %d %s", rec.Code, rec.Body.String())
	}
	// Renaming onto an existing name conflicts.
	rec = env.do(t, "PUT", "/api/v1/categories/"+rel.ID, `{"name":"Abs","directory":"rel"}`)
	if rec.Code != 400 || errorCode(t, rec) != job.ErrCategoryNameConflict {
		t.Fatalf("update conflict: %d %s", rec.Code, rec.Body.String())
	}
	// Updating to an absolute directory keeps it as resolved.
	body, _ = json.Marshal(map[string]string{"name": "Rel2", "directory": absDir})
	rec = env.do(t, "PUT", "/api/v1/categories/"+rel.ID, string(body))
	var updated storage.CategoryResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if rec.Code != 200 || updated.ResolvedDirectory != absDir || updated.Name != "Rel2" {
		t.Fatalf("update abs: %d %s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, "GET", "/api/v1/categories", "")
	var list []storage.CategoryResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != 200 || len(list) < 2 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range list {
		want := c.Directory
		if !filepath.IsAbs(c.Directory) {
			want = filepath.Join(env.cfg.DownloadDir, c.Directory)
		}
		if c.ResolvedDirectory != want {
			t.Fatalf("category %s resolved to %q, want %q", c.Name, c.ResolvedDirectory, want)
		}
		if (c.Name == "Abs" || c.Name == "Rel2") && c.ResolvedDirectory != absDir {
			t.Fatalf("absolute category %s resolved to %q", c.Name, c.ResolvedDirectory)
		}
	}
}

func TestCovCategories_NilRepoAndEmptyID(t *testing.T) {
	h := NewHandler(nil)
	for name, fn := range map[string]http.HandlerFunc{"create": h.CreateCategory, "update": h.UpdateCategory, "delete": h.DeleteCategory} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest("POST", "/", strings.NewReader(`{}`)))
		if rec.Code != 500 || errorCode(t, rec) != job.ErrInternalError {
			t.Fatalf("%s nil repo: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	env := newCovEnv(t)
	h.SetCategoryRepository(env.catRepo)
	for name, fn := range map[string]http.HandlerFunc{"update": h.UpdateCategory, "delete": h.DeleteCategory} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest("PUT", "/", strings.NewReader(`{}`)))
		if rec.Code != 400 || errorCode(t, rec) != job.ErrInvalidRequest {
			t.Fatalf("%s empty id: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// --- torrent upload ---

func multipartBody(t *testing.T, filename string, content []byte, fields map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if filename != "" {
		fw, err := mw.CreateFormFile("torrent", filename)
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(content)
	}
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	mw.Close()
	return &buf, mw.FormDataContentType()
}

func TestCovCreateTorrentJob_Validation(t *testing.T) {
	env := newCovEnv(t)
	valid := []byte("d8:announce0:e")
	cases := []struct {
		name     string
		filename string
		content  []byte
		fields   map[string]string
		raw      string
		status   int
		code     string
	}{
		{name: "not multipart", raw: "plain", status: 400, code: job.ErrInvalidRequest},
		{name: "missing file", fields: map[string]string{"priority": "high"}, status: 400, code: job.ErrInvalidTorrentFile},
		{name: "empty file", filename: "a.torrent", content: nil, status: 400, code: job.ErrInvalidTorrentFile},
		{name: "wrong extension", filename: "a.txt", content: valid, status: 400, code: job.ErrInvalidTorrentFile},
		{name: "not bencoded", filename: "a.torrent", content: []byte("xyz"), status: 400, code: job.ErrInvalidTorrentFile},
		{name: "bad network policy", filename: "a.torrent", content: valid, fields: map[string]string{"networkPolicy": `{"x":1}`}, status: 400, code: job.ErrInvalidNetworkPolicy},
		{name: "bad seeding policy", filename: "a.torrent", content: valid, fields: map[string]string{"seedingPolicy": `{"x":1}`}, status: 400, code: job.ErrInvalidSeedingPolicy},
		{name: "bad trackers", filename: "a.torrent", content: valid, fields: map[string]string{"trackers": `{}`}, status: 400, code: job.ErrInvalidTrackerURL},
		{name: "bad priority", filename: "a.torrent", content: valid, fields: map[string]string{"priority": "urgent"}, status: 400, code: job.ErrInvalidPriority},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req *http.Request
			if tc.raw != "" {
				req = httptest.NewRequest("POST", "/api/v1/jobs/torrent", strings.NewReader(tc.raw))
				req.Header.Set("Content-Type", "text/plain")
			} else {
				body, ct := multipartBody(t, tc.filename, tc.content, tc.fields)
				req = httptest.NewRequest("POST", "/api/v1/jobs/torrent", body)
				req.Header.Set("Content-Type", ct)
			}
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			if rec.Code != tc.status || errorCode(t, rec) != tc.code {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestCovCreateTorrentJob_ManagerRejection(t *testing.T) {
	env := newCovEnv(t)
	before := tempTorrentFiles(t)
	body, ct := multipartBody(t, "x.torrent", []byte("d8:announce0:e"), map[string]string{
		"priority":      "high",
		"networkPolicy": `{}`,
		"seedingPolicy": `{"mode":"none"}`,
		"trackers":      `["udp://tracker.example:80/announce"]`,
	})
	req := httptest.NewRequest("POST", "/api/v1/jobs/torrent", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	// No qBittorrent engine is registered: the manager rejects the job and the temp copy is removed.
	if rec.Code < 400 {
		t.Fatalf("expected an error without a torrent engine, got %d %s", rec.Code, rec.Body.String())
	}
	after := tempTorrentFiles(t)
	if after > before {
		t.Fatalf("temp torrent leaked: before %d after %d", before, after)
	}
}

func tempTorrentFiles(t *testing.T) int {
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "godownloader-*.torrent"))
	return len(matches)
}

// --- writeAppError / acquisition errors ---

func TestCovWriteAppErrorStatusTable(t *testing.T) {
	cases := map[string]int{
		job.ErrJobNotFound:                     404,
		job.ErrInternalError:                   500,
		job.ErrEngineError:                     503,
		job.ErrCapabilityNotSupported:          422,
		job.ErrPrivateTorrentTrackerRejected:   422,
		job.ErrInvalidJobState:                 409,
		job.ErrNetworkSettingStateAmbiguous:    409,
		job.ErrSeedingPolicyStateAmbiguous:     409,
		job.ErrTorrentAlreadyManaged:           409,
		job.ErrTorrentAlreadyExistsExternally:  409,
		job.ErrYtDlpUnavailable:                409,
		job.ErrYtDlpRestartRequired:            409,
		job.ErrNetworkSettingApplicationFailed: 503,
		job.ErrSeedingPolicyApplicationFailed:  503,
		job.ErrSecretStorageUnavailable:        503,
		job.ErrInsufficientDiskSpace:           507,
		job.ErrStorageError:                    500,
		job.ErrInvalidURL:                      400,
	}
	for code, status := range cases {
		rec := httptest.NewRecorder()
		writeAppError(rec, &job.AppError{Code: code, Message: "m-" + code})
		if rec.Code != status || errorCode(t, rec) != code || !strings.Contains(rec.Body.String(), "m-"+code) {
			t.Fatalf("%s: status %d body %s", code, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	writeAppError(rec, fmt.Errorf("secret path C:\\x"))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret path") {
		t.Fatalf("unhandled error leaked: %s", rec.Body.String())
	}
}

type covToolService struct {
	err     error
	updates int
}

func (c *covToolService) YtdlpStatus(context.Context) toolmanager.ManagedToolStatus {
	return toolmanager.ManagedToolStatus{Tool: "yt-dlp", Version: "v1"}
}
func (c *covToolService) InstallYtdlp(context.Context) (*toolmanager.AcquisitionResult, error) {
	return nil, c.err
}
func (c *covToolService) UpdateYtdlp(context.Context) (*toolmanager.AcquisitionResult, error) {
	c.updates++
	if c.err != nil {
		return nil, c.err
	}
	return &toolmanager.AcquisitionResult{Tool: "yt-dlp", Version: "v2", Status: "updated"}, nil
}
func (c *covToolService) CheckYtdlpUpdate(context.Context) (*toolmanager.UpdateCheckResult, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &toolmanager.UpdateCheckResult{Tool: "yt-dlp", LatestVersion: "v2"}, nil
}
func (c *covToolService) MediaDependencies(context.Context) toolmanager.MediaDependencyStatus {
	return toolmanager.MediaDependencyStatus{}
}

func TestCovToolHandlers(t *testing.T) {
	t.Run("unavailable", func(t *testing.T) {
		h := NewHandler(nil)
		for name, fn := range map[string]http.HandlerFunc{
			"status": h.GetYtdlpTool, "deps": h.GetMediaDependencies, "install": h.InstallYtdlpTool,
			"update": h.UpdateYtdlpTool, "check": h.CheckYtdlpToolUpdate,
		} {
			rec := httptest.NewRecorder()
			fn(rec, httptest.NewRequest("POST", "/", nil))
			if rec.Code != 503 || errorCode(t, rec) != "TOOLS_UNAVAILABLE" {
				t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
			}
		}
	})
	t.Run("update success and check", func(t *testing.T) {
		svc := &covToolService{}
		h := NewHandler(nil)
		h.SetManagedToolService(svc)
		rec := httptest.NewRecorder()
		h.UpdateYtdlpTool(rec, httptest.NewRequest("POST", "/", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"v2"`) || svc.updates != 1 {
			t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
		}
		rec = httptest.NewRecorder()
		h.CheckYtdlpToolUpdate(rec, httptest.NewRequest("POST", "/", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"v2"`) {
			t.Fatalf("check: %d %s", rec.Code, rec.Body.String())
		}
	})
	errCases := []struct {
		err    error
		status int
		code   string
	}{
		{toolmanager.ErrUnsupportedPlatform, 501, "UNSUPPORTED_PLATFORM"},
		{toolmanager.ErrToolInUse, 409, "TOOL_IN_USE"},
		{toolmanager.ErrActivationFailed, 500, "ACTIVATION_FAILED"},
		{toolmanager.ErrHashMismatch, 502, "HASH_MISMATCH"},
	}
	for _, tc := range errCases {
		t.Run("errors "+tc.code, func(t *testing.T) {
			h := NewHandler(nil)
			h.SetManagedToolService(&covToolService{err: tc.err})
			for name, fn := range map[string]http.HandlerFunc{"update": h.UpdateYtdlpTool, "check": h.CheckYtdlpToolUpdate, "install": h.InstallYtdlpTool} {
				rec := httptest.NewRecorder()
				fn(rec, httptest.NewRequest("POST", "/", nil))
				if rec.Code != tc.status || errorCode(t, rec) != tc.code {
					t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

// --- tracker handlers with an in-memory repository ---

func TestCovTrackerHandlers(t *testing.T) {
	repo := &trackerRouteRepository{source: &networkpolicy.TrackerSource{ID: "one", Name: "One", URL: "https://trackers.example/list.txt"}}
	h := trackerHandler(repo)

	rec := httptest.NewRecorder()
	h.GetTrackerSources(rec, httptest.NewRequest("GET", "/", nil))
	var list []networkpolicy.TrackerSource
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != 200 || len(list) != 1 || list[0].ID != "one" {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}

	req, rec := trackerRequest("POST", "/", "", `{`)
	h.CreateTrackerSource(rec, req)
	if rec.Code != 400 || errorCode(t, rec) != job.ErrInvalidRequest {
		t.Fatalf("create bad: %d %s", rec.Code, rec.Body.String())
	}
	req, rec = trackerRequest("POST", "/", "", `{"name":"","url":"ftp://x","enabled":true,"refreshIntervalSeconds":3600}`)
	h.CreateTrackerSource(rec, req)
	if rec.Code != 400 || errorCode(t, rec) != job.ErrInvalidRequest {
		t.Fatalf("create invalid: %d %s", rec.Code, rec.Body.String())
	}

	req, rec = trackerRequest("PUT", "/", "one", `{`)
	h.UpdateTrackerSource(rec, req)
	if rec.Code != 400 {
		t.Fatalf("update bad: %d %s", rec.Code, rec.Body.String())
	}

	req, rec = trackerRequest("DELETE", "/", "one", "")
	h.DeleteTrackerSource(rec, req)
	if rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	repo.deleteErr = tracker.ErrNotFound
	req, rec = trackerRequest("DELETE", "/", "one", "")
	h.DeleteTrackerSource(rec, req)
	if rec.Code != 404 || errorCode(t, rec) != job.ErrTrackerSourceNotFound {
		t.Fatalf("delete missing: %d %s", rec.Code, rec.Body.String())
	}

	// Refresh of a missing source is 404.
	missing := trackerHandler(&trackerRouteRepository{})
	req, rec = trackerRequest("POST", "/", "nope", "")
	missing.RefreshTrackerSource(rec, req)
	if rec.Code != 404 || errorCode(t, rec) != job.ErrTrackerSourceNotFound {
		t.Fatalf("refresh missing: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	missing.RefreshAllTrackerSources(rec, httptest.NewRequest("POST", "/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"failureCount":0`) {
		t.Fatalf("refresh all: %d %s", rec.Code, rec.Body.String())
	}
}

type failingListTrackerRepo struct{ trackerRouteRepository }

func (failingListTrackerRepo) List(context.Context) ([]networkpolicy.TrackerSource, error) {
	return nil, errors.New("boom")
}

func TestCovTrackerListFailure(t *testing.T) {
	h := trackerHandler(&failingListTrackerRepo{})
	rec := httptest.NewRecorder()
	h.GetTrackerSources(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || errorCode(t, rec) != job.ErrInternalError {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// --- security helpers ---

func TestCovSecurityHelpers(t *testing.T) {
	sm := NewSecurityManager(&config.Config{ListenAddr: "127.0.0.1:8080", DisableAuth: true})
	if !sm.IsDisabled() {
		t.Fatal("IsDisabled should report DisableAuth")
	}
	enabled := NewSecurityManager(&config.Config{ListenAddr: "127.0.0.1:8080"})
	if enabled.IsDisabled() {
		t.Fatal("auth should be enabled by default")
	}

	originCases := []struct {
		origin string
		want   bool
	}{
		{"http://127.0.0.1:8080", true},
		{"http://localhost:8080", true},
		{"http://127.0.0.2:8080", true},
		{"http://127.0.0.1", false},
		{"https://127.0.0.1", false},
		{"ftp://127.0.0.1:8080", false},
		{"http://evil.example:8080", false},
		{"http://[::1]:5173", false},
		{"%zz", false},
	}
	for _, tc := range originCases {
		if got := enabled.isAllowedOriginString(tc.origin); got != tc.want {
			t.Errorf("isAllowedOriginString(%q) = %v, want %v", tc.origin, got, tc.want)
		}
	}
	httpDefault := NewSecurityManager(&config.Config{ListenAddr: "127.0.0.1:80"})
	if !httpDefault.isAllowedOriginString("http://127.0.0.1") {
		t.Error("http origin without port should default to 80")
	}
	httpsDefault := NewSecurityManager(&config.Config{ListenAddr: "127.0.0.1:443"})
	if !httpsDefault.isAllowedOriginString("https://localhost") {
		t.Error("https origin without port should default to 443")
	}

	refCases := []struct {
		method, referer string
		want            bool
	}{
		{"POST", "http://127.0.0.1:8080/page", true},
		{"PUT", "http://evil.example/page", false},
		{"DELETE", "", true},
		{"POST", "://bad", true},
		{"GET", "http://evil.example/page", true},
	}
	for _, tc := range refCases {
		r := httptest.NewRequest(tc.method, "/", nil)
		if tc.referer != "" {
			r.Header.Set("Referer", tc.referer)
		}
		if got := enabled.validateOriginHeaders(r); got != tc.want {
			t.Errorf("validateOriginHeaders(%s, %q) = %v, want %v", tc.method, tc.referer, got, tc.want)
		}
	}

	hostCases := []struct {
		host string
		want bool
	}{
		{"", false},
		{"127.0.0.1:8080", true},
		{"localhost", true},
		{"[::1]:8080", true},
		{"127.9.9.9", true},
		{"evil.example", false},
	}
	for _, tc := range hostCases {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = tc.host
		if got := enabled.ValidateHost(r); got != tc.want {
			t.Errorf("ValidateHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}

	bindCases := []struct {
		addr string
		ok   bool
	}{
		{"127.0.0.1:1", true},
		{"localhost:1", true},
		{"[::1]:1", true},
		{"127.0.0.1", true},
		{":8080", false},
		{"0.0.0.0:80", false},
		{"example.com:80", false},
	}
	for _, tc := range bindCases {
		err := CheckNonLoopbackBind(tc.addr)
		if (err == nil) != tc.ok {
			t.Errorf("CheckNonLoopbackBind(%q) = %v", tc.addr, err)
		}
		if err != nil && !errors.Is(err, ErrNonLoopbackForbidden) {
			t.Errorf("CheckNonLoopbackBind(%q) wrong error kind %v", tc.addr, err)
		}
	}

	if tok := generateSecureRandomToken(8); len(tok) != 16 {
		t.Fatalf("token length %d", len(tok))
	}
}

func TestCovSensitiveActionGuard(t *testing.T) {
	called := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called++; w.WriteHeader(204) })
	enabled := NewSecurityManager(&config.Config{ListenAddr: "127.0.0.1:8080"})
	guard := enabled.RequireAuthenticatedSensitiveAction(next)

	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, r)
	if rec.Code != 403 || errorCode(t, rec) != "FORBIDDEN" || called != 0 {
		t.Fatalf("foreign origin: %d %s", rec.Code, rec.Body.String())
	}
	r = httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Origin", "http://127.0.0.1:8080")
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, r)
	if rec.Code != 204 || called != 1 {
		t.Fatalf("allowed origin: %d", rec.Code)
	}
}

func TestCovSessionBootstrapAndMiddleware(t *testing.T) {
	sm := NewSecurityManager(&config.Config{ListenAddr: "127.0.0.1:8080"})
	r := httptest.NewRequest("GET", "/api/v1/auth/session", nil)
	r.Host = "evil.example"
	rec := httptest.NewRecorder()
	sm.SessionBootstrapHandler(rec, r)
	if rec.Code != 403 {
		t.Fatalf("bad host bootstrap: %d", rec.Code)
	}

	passed := false
	mw := sm.SecurityMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { passed = true }))
	r = httptest.NewRequest("GET", "/api/v1/auth/session", nil)
	r.Host = "127.0.0.1:8080"
	mw.ServeHTTP(httptest.NewRecorder(), r)
	if !passed {
		t.Fatal("session bootstrap path must bypass session checks")
	}

	r = httptest.NewRequest("GET", "/api/v1/jobs", nil)
	r.Host = "evil.example"
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, r)
	if rec.Code != 403 {
		t.Fatalf("bad host middleware: %d", rec.Code)
	}
}

func TestCovDecodeStrictBytes(t *testing.T) {
	var v struct {
		A int `json:"a"`
	}
	if err := decodeStrictBytes([]byte(`{"a":1}`), &v); err != nil || v.A != 1 {
		t.Fatalf("valid: %v %+v", err, v)
	}
	if err := decodeStrictBytes([]byte(`{"b":1}`), &v); err == nil {
		t.Fatal("unknown field accepted")
	}
	if err := decodeStrictBytes([]byte(`{"a":1}{"a":2}`), &v); err == nil || !strings.Contains(err.Error(), "one JSON value") {
		t.Fatalf("trailing value: %v", err)
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1} {"a":2}`))
	if err := decodeStrictJSON(r, &v); err == nil || !strings.Contains(err.Error(), "one JSON value") {
		t.Fatalf("decodeStrictJSON trailing: %v", err)
	}
}

func TestCovRouterDependencyWiring(t *testing.T) {
	// A tracker service passed as a router dependency becomes reachable.
	env := newCovEnv(t, tracker.NewService(&trackerRouteRepository{}, nil), &covToolService{})
	rec := env.do(t, "GET", "/api/v1/tracker-sources", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("tracker list: %d %s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, "GET", "/api/v1/tools/yt-dlp", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"v1"`) {
		t.Fatalf("tools: %d %s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, "POST", "/api/v1/tracker-sources/refresh", "")
	if rec.Code != 200 {
		t.Fatalf("refresh all: %d %s", rec.Code, rec.Body.String())
	}
	// Ensure mux vars helper is exercised for completeness of the update path.
	req := mux.SetURLVars(httptest.NewRequest("PUT", "/", strings.NewReader(`{"name":"x","url":"https://t.example/l.txt","enabled":true,"refreshIntervalSeconds":3600}`)), map[string]string{"id": "nope"})
	rec = httptest.NewRecorder()
	h := trackerHandler(&trackerRouteRepository{})
	h.UpdateTrackerSource(rec, req)
	if rec.Code != 404 {
		t.Fatalf("update missing: %d %s", rec.Code, rec.Body.String())
	}
}
