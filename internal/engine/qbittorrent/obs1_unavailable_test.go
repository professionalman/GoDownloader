package qbittorrent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
)

// OBS-1: an unreachable Web UI is an engine outage (the scheduler holds and retries); rejected credentials are
// not, because qBittorrent bans the client IP after repeated failed logins.
func TestOBS1_QBittorrentErrorsClassified(t *testing.T) {
	_, err := NewClient("http://127.0.0.1:1", "admin", "pw-not-logged", 2*time.Second).GetVersion(context.Background())
	if !job.IsEngineUnavailable(err) || !strings.Contains(err.Error(), "qBittorrent is not reachable at http://127.0.0.1:1") {
		t.Fatalf("unreachable Web UI must be an engine outage: %v", err)
	}
	if strings.Contains(err.Error(), "pw-not-logged") {
		t.Fatal("password leaked into the error")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ts.Close()
	_, err = NewClient(ts.URL, "admin", "wrong-pw", 2*time.Second).GetVersion(context.Background())
	if err == nil || job.IsEngineUnavailable(err) {
		t.Fatalf("rejected credentials must not be retried automatically: %v", err)
	}
	if !strings.Contains(err.Error(), "Settings > Torrents") || strings.Contains(err.Error(), "wrong-pw") {
		t.Fatalf("credential error must be actionable and secret-free: %v", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(500 * time.Millisecond) }))
	defer slow.Close()
	_, err = NewClient(slow.URL, "admin", "pw", 100*time.Millisecond).GetVersion(context.Background())
	if !job.IsEngineUnavailable(err) || !strings.Contains(err.Error(), "did not respond") {
		t.Fatalf("timeout must be an engine outage: %v", err)
	}
}
