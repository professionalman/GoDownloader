package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/database"
	"downloader/internal/engine"
	"downloader/internal/job"
	"downloader/internal/mediaauth"
	"downloader/internal/networkpolicy"
	"downloader/internal/securestore"
)

// covEngine is a minimal in-process engine used to exercise capability projection.
type covEngine struct{}

func (covEngine) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{}
}
func (covEngine) Start(context.Context, *job.Job, string) (string, error) { return "e1", nil }
func (covEngine) Pause(context.Context, *job.Job) error                   { return nil }
func (covEngine) Resume(context.Context, *job.Job) error                  { return nil }
func (covEngine) Cancel(context.Context, *job.Job) error                  { return nil }
func (covEngine) Status(context.Context, *job.Job) (*job.EngineStatus, error) {
	return &job.EngineStatus{}, nil
}

func TestCovStateTransitionsThroughAPI(t *testing.T) {
	reg := engine.NewRegistry()
	reg.Register("aria2", covEngine{})
	env := newCovEnv(t, reg)
	ctx := context.Background()
	for _, seed := range []struct {
		id     string
		status job.JobStatus
	}{{"p1", job.StatusPaused}, {"f1", job.StatusFailed}} {
		j := &job.Job{ID: seed.id, Source: "https://example.com/a.zip", Status: seed.status, Type: job.TypeDownload, Engine: "aria2", Priority: job.JobPriorityNormal}
		if err := env.jobs.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	env.seed(t, "c1", job.StatusCompleted, job.TypeDownload)

	for _, tc := range []struct {
		id, action string
		from       job.JobStatus
	}{{"p1", "resume", job.StatusPaused}, {"f1", "retry", job.StatusFailed}} {
		rec := env.do(t, "POST", "/api/v1/jobs/"+tc.id+"/"+tc.action, "")
		if rec.Code != 200 {
			t.Fatalf("%s %s: %d %s", tc.action, tc.id, rec.Code, rec.Body.String())
		}
		var returned job.Job
		_ = json.Unmarshal(rec.Body.Bytes(), &returned)
		stored, _ := env.jobs.GetByID(ctx, tc.id)
		if stored.Status == tc.from || returned.ID != tc.id {
			t.Fatalf("%s: stored status still %s (returned %+v)", tc.action, stored.Status, returned.Status)
		}
	}

	runRouteCases(t, env, []routeCase{
		{"resume completed", "POST", "/api/v1/jobs/c1/resume", "", 409, job.ErrInvalidJobState},
		{"retry completed", "POST", "/api/v1/jobs/c1/retry", "", 409, job.ErrInvalidJobState},
		{"stop seeding completed", "POST", "/api/v1/jobs/c1/stop-seeding", "", 409, job.ErrInvalidJobState},
		{"cancel completed", "POST", "/api/v1/jobs/c1/cancel", "", 409, job.ErrInvalidJobState},
		{"start torrent empty files", "POST", "/api/v1/jobs/c1/torrent/start", `{"files":[]}`, 400, job.ErrInvalidRequest},
		{"start torrent legacy seed", "POST", "/api/v1/jobs/c1/torrent/start", `{"files":[{"index":0,"priority":"normal"}],"seedAfterComplete":true}`, 409, job.ErrInvalidJobState},
		{"start torrent policy", "POST", "/api/v1/jobs/c1/torrent/start", `{"files":[{"index":0,"priority":"normal"}],"seedingPolicy":{"mode":"none"}}`, 409, job.ErrInvalidJobState},
		{"select format empty id", "POST", "/api/v1/jobs/c1/format", `{"formatId":""}`, 400, job.ErrInvalidRequest},
		{"select format missing job", "POST", "/api/v1/jobs/missing/format", `{"formatId":"22"}`, 404, job.ErrJobNotFound},
		{"bulk invalid action", "POST", "/api/v1/jobs/bulk", `{"jobIds":["c1"],"action":"explode"}`, 400, ""},
		{"seeding non torrent", "PUT", "/api/v1/jobs/c1/torrent/seeding-policy", `{"mode":"none"}`, 409, job.ErrInvalidJobState},
		{"network invalid limit", "PUT", "/api/v1/jobs/c1/network", `{"downloadLimitBytesPerSecond":-1}`, 400, job.ErrInvalidNetworkPolicy},
	})
}

func TestCovJobCapabilitiesWithEngine(t *testing.T) {
	reg := engine.NewRegistry()
	reg.Register("aria2", covEngine{})
	env := newCovEnv(t, reg)
	j := &job.Job{ID: "fx", Source: "https://example.com/a.zip", Status: job.StatusFailed, Type: job.TypeDownload, Engine: "aria2", Priority: job.JobPriorityNormal}
	if err := env.jobs.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	rec := env.do(t, "GET", "/api/v1/jobs/fx/capabilities", "")
	var caps networkpolicy.JobCapabilities
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !caps.Retry.MutableNow || caps.Pause.MutableNow || caps.Resume.MutableNow {
		t.Fatalf("failed job capabilities wrong: %+v", caps)
	}

	rec = env.do(t, "GET", "/api/v1/capabilities", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "download") {
		t.Fatalf("profiles with aria2 registered: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCovUpdateSettingsSections(t *testing.T) {
	env := newCovEnv(t)
	newDir := filepath.Join(t.TempDir(), "dl")
	body, _ := json.Marshal(map[string]any{"storage": map[string]any{"defaultDownloadDirectory": newDir, "minimumFreeSpaceBytes": 0}})
	rec := env.do(t, "PUT", "/api/v1/settings", string(body))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), strings.ReplaceAll(newDir, `\`, `\\`)) {
		t.Fatalf("storage: %d %s", rec.Code, rec.Body.String())
	}

	rec = env.do(t, "PUT", "/api/v1/settings", `{"network":{"globalDownloadLimitBytesPerSecond":2048}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"globalDownloadLimitBytesPerSecond":2048`) {
		t.Fatalf("network: %d %s", rec.Code, rec.Body.String())
	}

	rec = env.do(t, "PUT", "/api/v1/settings", `{"network":{"globalDownloadLimitBytesPerSecond":-7}}`)
	if rec.Code != 400 {
		t.Fatalf("invalid network: %d %s", rec.Code, rec.Body.String())
	}

	// Supplying a qBittorrent password without a secret store is a secret-storage failure, not a 400.
	rec = env.do(t, "PUT", "/api/v1/settings", `{"qbittorrent":{"password":"hunter2"}}`)
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != job.ErrSecretStorageUnavailable {
		t.Fatalf("qbittorrent password without store: %d %s", rec.Code, rec.Body.String())
	}
}

func newMediaAuthHandler(t *testing.T, closeDB bool) *Handler {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "ma.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	settingsRepo := database.NewSQLiteSettingsRepository(db)
	store := securestore.NewStore(database.NewSQLiteSecretRepository(db), nil)
	svc := mediaauth.NewService(settingsRepo, store, filepath.Join(t.TempDir(), "auth"))
	h := NewHandler(nil)
	h.SetMediaAuthService(svc)
	if closeDB {
		db.Close()
	}
	return h
}

func cookieUpload(t *testing.T, field string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile(field, "cookies.txt")
	fw.Write(data)
	mw.Close()
	req := httptest.NewRequest("POST", "/", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestCovMediaAuthHandlers(t *testing.T) {
	h := newMediaAuthHandler(t, false)

	rec := httptest.NewRecorder()
	h.UpdateMediaAuth(rec, httptest.NewRequest("PUT", "/", strings.NewReader(`{"bogus":1}`)))
	if rec.Code != 400 || errorCode(t, rec) != job.ErrInvalidRequest {
		t.Fatalf("bad body: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.UpdateMediaAuth(rec, httptest.NewRequest("PUT", "/", strings.NewReader(`{"mode":"nonsense"}`)))
	if rec.Code != 400 {
		t.Fatalf("invalid mode: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ImportMediaCookies(rec, cookieUpload(t, "wrong", []byte("x")))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "'file'") {
		t.Fatalf("wrong field: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ImportMediaCookies(rec, cookieUpload(t, "file", []byte("# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\tname\tvalue\n")))
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != job.ErrSecretStorageUnavailable {
		t.Fatalf("no secret store: %d %s", rec.Code, rec.Body.String())
	}

	// The secret-store check runs before content validation, so even an invalid file reports the store as unavailable.
	rec = httptest.NewRecorder()
	h.ImportMediaCookies(rec, cookieUpload(t, "file", []byte("not a cookie file")))
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != job.ErrSecretStorageUnavailable {
		t.Fatalf("invalid cookie file without store: %d %s", rec.Code, rec.Body.String())
	}

	// Oversized uploads are rejected before the service is consulted.
	rec = httptest.NewRecorder()
	h.ImportMediaCookies(rec, cookieUpload(t, "file", bytes.Repeat([]byte("x"), mediaauth.MaxCookieFileSize+1)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "exceeds maximum allowed size") {
		t.Fatalf("oversized cookie file: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCovMediaAuthStorageFailures(t *testing.T) {
	h := newMediaAuthHandler(t, true)
	for name, fn := range map[string]http.HandlerFunc{"get": h.GetMediaAuth, "delete": h.DeleteMediaCookies} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != 500 || errorCode(t, rec) != job.ErrInternalError {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestCovTrackerRefreshOutcomes(t *testing.T) {
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()

	repo := &trackerRouteRepository{source: &networkpolicy.TrackerSource{ID: "s", Name: "S", URL: srv.URL + "/list.txt", Enabled: true}}
	h := trackerHandler(repo)

	status = http.StatusInternalServerError
	req, rec := trackerRequest("POST", "/", "s", "")
	h.RefreshTrackerSource(rec, req)
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != job.ErrTrackerSourceFetchFailed {
		t.Fatalf("fetch failure: %d %s", rec.Code, rec.Body.String())
	}

	status = http.StatusNotModified
	req, rec = trackerRequest("POST", "/", "s", "")
	h.RefreshTrackerSource(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"s"`) {
		t.Fatalf("not modified: %d %s", rec.Code, rec.Body.String())
	}
}
