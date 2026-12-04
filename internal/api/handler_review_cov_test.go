package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/config"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// A tracker source created and then updated through the handlers is persisted with the trimmed input and echoed back.
func TestReviewCovTrackerSourceCreateAndUpdateSuccess(t *testing.T) {
	repo := &trackerRouteRepository{}
	h := trackerHandler(repo)

	req, rec := trackerRequest(http.MethodPost, "/api/v1/tracker-sources", "",
		`{"name":"  Public list  ","url":"https://trackers.example/list.txt","enabled":true,"refreshIntervalSeconds":3600}`)
	h.CreateTrackerSource(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if repo.source == nil || repo.source.Name != "Public list" || !strings.HasPrefix(repo.source.ID, "tracker_") {
		t.Fatalf("created source not persisted as expected: %+v", repo.source)
	}
	if !strings.Contains(rec.Body.String(), `"id":"`+repo.source.ID+`"`) {
		t.Fatalf("create response does not carry the new id: %s", rec.Body.String())
	}

	id := repo.source.ID
	req, rec = trackerRequest(http.MethodPut, "/api/v1/tracker-sources/"+id, id,
		`{"name":"Renamed","url":"https://trackers.example/other.txt","enabled":false,"refreshIntervalSeconds":7200}`)
	h.UpdateTrackerSource(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	want := networkpolicy.TrackerSource{ID: id, Name: "Renamed", URL: "https://trackers.example/other.txt", Enabled: false, RefreshIntervalSeconds: 7200}
	got := *repo.source
	if got.ID != want.ID || got.Name != want.Name || got.URL != want.URL || got.Enabled != want.Enabled || got.RefreshIntervalSeconds != want.RefreshIntervalSeconds {
		t.Fatalf("updated source = %+v, want %+v", got, want)
	}
	if !strings.Contains(rec.Body.String(), `"name":"Renamed"`) {
		t.Fatalf("update response: %s", rec.Body.String())
	}
}

// The Vite dev port is accepted for any loopback host only when dev mode is on.
func TestReviewCovDevModeOriginOnLoopbackAlias(t *testing.T) {
	for _, tc := range []struct {
		dev  bool
		want bool
	}{{true, true}, {false, false}} {
		sm := NewSecurityManager(&config.Config{DevMode: tc.dev, ListenAddr: "127.0.0.1:9000"})
		// 127.0.0.2 is loopback but not in the explicit allow-list, so the port rule decides.
		if got := sm.isAllowedOriginString("http://127.0.0.2:5173"); got != tc.want {
			t.Errorf("devMode=%v: origin allowed = %v, want %v", tc.dev, got, tc.want)
		}
		if !sm.isAllowedOriginString("http://127.0.0.2:9000") {
			t.Errorf("devMode=%v: configured listen port on loopback alias rejected", tc.dev)
		}
	}
}

// When the temp directory is unusable, a valid torrent upload fails with a typed internal error instead of creating a job.
func TestReviewCovCreateTorrentJobTempFileFailure(t *testing.T) {
	env := newCovEnv(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv("TMP", missing)
	t.Setenv("TEMP", missing)
	t.Setenv("TMPDIR", missing)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("torrent", "a.torrent")
	if err != nil {
		t.Fatal(err)
	}
	fw.Write([]byte("d8:announce0:e"))
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/torrent", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != job.ErrInternalError {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "failed to save torrent file") {
		t.Fatalf("unexpected message: %s", rec.Body.String())
	}
	jobs, err := env.mgr.List(req.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("a job was created despite the save failure: %d", len(jobs))
	}
}
