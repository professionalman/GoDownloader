package qbittorrent

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// dropConn hijacks the connection and closes it without a response, so the client sees a transport failure.
func dropConn(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("hijack unsupported")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	_ = conn.Close()
}

func TestCovReview_ValidateCompatibilityEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		routes  func(t *testing.T) map[string]http.HandlerFunc
		wantErr string
	}{
		{"bare v prefix is malformed", func(*testing.T) map[string]http.HandlerFunc {
			return map[string]http.HandlerFunc{"/api/v2/app/version": status(http.StatusOK, "v")}
		}, `malformed qBittorrent version string: "v"`},
		{"blank web api version", func(*testing.T) map[string]http.HandlerFunc {
			return map[string]http.HandlerFunc{
				"/api/v2/app/version":       status(http.StatusOK, "v5.0.1"),
				"/api/v2/app/webapiVersion": status(http.StatusOK, "   "),
			}
		}, "empty version response"},
		{"capability probe transport failure", func(t *testing.T) map[string]http.HandlerFunc {
			return map[string]http.HandlerFunc{
				"/api/v2/app/version":       status(http.StatusOK, "v5.0.1"),
				"/api/v2/app/webapiVersion": status(http.StatusOK, "2.11.2"),
				"/api/v2/torrents/info":     func(w http.ResponseWriter, _ *http.Request) { dropConn(t, w) },
			}
		}, "failed qBittorrent capability probe"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeQB(t, tc.routes(t))
			err := f.client().ValidateCompatibility(bg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// After a 403 and a successful re-login, a transport failure on the replayed request must surface as
// engine-unavailable rather than as an authentication error.
func TestCovReview_ReauthReplayTransportFailure(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/app/version": func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			dropConn(t, w)
		},
	})
	_, err := f.client().GetVersion(bg)
	if !job.IsEngineUnavailable(err) {
		t.Fatalf("expected engine-unavailable error from the replayed request, got %v", err)
	}
	if strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("transport failure misreported as auth failure: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	// net/http itself may transparently re-send an idempotent GET once when a reused connection is dropped, so the
	// replay can reach the server twice; what matters is that the 403 was followed by at least one replay.
	if calls < 2 || calls > 3 {
		t.Fatalf("expected the original request plus one (transport-retried) replay, got %d", calls)
	}
}

func TestCovReview_ApplySeedingPolicyRequiresHash(t *testing.T) {
	f := newFakeQB(t, nil)
	err := f.engine().ApplySeedingPolicy(bg, &job.Job{}, networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone})
	if err == nil || err.Error() != "missing persisted torrent hash" {
		t.Fatalf("expected missing-hash error, got %v", err)
	}
	if f.callCount() != 0 {
		t.Fatal("guard must not contact qBittorrent")
	}
}

// AddMagnet must propagate a visibility-wait failure (here the caller cancelling while the torrent is not yet
// listed) instead of returning a hash for a torrent it never saw.
func TestCovReview_AddMagnetVisibilityFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/torrents/createCategory": okEmpty,
		"/api/v2/torrents/add":            okEmpty,
		"/api/v2/torrents/info": func(w http.ResponseWriter, _ *http.Request) {
			cancel()
			writeJSON([]qbTorrentInfo{})(w, nil)
		},
	})
	hash, err := f.engine().AddMagnet(ctx, "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", "D:/", "job_1")
	if !errors.Is(err, context.Canceled) || hash != "" {
		t.Fatalf("expected context.Canceled and no hash, got %q, %v", hash, err)
	}
	if n := len(f.callsTo("/api/v2/torrents/add")); n != 1 {
		t.Fatalf("magnet must be submitted exactly once, got %d", n)
	}
}
