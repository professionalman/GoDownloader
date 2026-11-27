package qbittorrent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// OBS-10 (Stage C run 1): one torrent add with a wrong Web UI password made 4 failed logins in the same second,
// one short of qBittorrent's default IP ban. A credential rejection is now remembered briefly, so the follow-up calls
// of the same action fail at once without another login.
func TestOBS10_CredentialRejectionIsNotRetriedWithinHold(t *testing.T) {
	var logins atomic.Int32
	var accept atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			logins.Add(1)
			if accept.Load() {
				http.SetCookie(w, &http.Cookie{Name: "QBT_SID_8081", Value: "s", Path: "/"})
				_, _ = w.Write([]byte("Ok."))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("v5.3.1"))
	}))
	defer ts.Close()

	clock := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	c := NewClient(ts.URL, "admin", "wrong", 2*time.Second)
	c.now = func() time.Time { return clock }
	ctx := context.Background()

	// One user action = several Web API calls.
	for i := 0; i < 4; i++ {
		_, err := c.GetVersion(ctx)
		if !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("call %d: expected ErrInvalidCredentials, got %v", i, err)
		}
		if i > 0 && !strings.Contains(err.Error(), "not retried") {
			t.Fatalf("call %d: held rejection must say it was not retried: %v", i, err)
		}
	}
	if n := logins.Load(); n != 1 {
		t.Fatalf("expected exactly 1 failed login for the action, qBittorrent saw %d", n)
	}

	// After the hold a new action may try once more.
	clock = clock.Add(credentialRejectionHold + time.Second)
	_, _ = c.GetVersion(ctx)
	if n := logins.Load(); n != 2 {
		t.Fatalf("expected one new login after the hold, total %d", n)
	}

	// Corrected credentials (accepted) clear the remembered rejection.
	clock = clock.Add(credentialRejectionHold + time.Second)
	accept.Store(true)
	if v, err := c.GetVersion(ctx); err != nil || v != "v5.3.1" {
		t.Fatalf("login with accepted credentials: %q %v", v, err)
	}
	if !c.credRejectedAt.IsZero() {
		t.Fatal("successful login must clear the remembered rejection")
	}
}

// Transport failures are not credential rejections and must not start the hold.
func TestOBS10_UnreachableDoesNotStartCredentialHold(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "admin", "pw", time.Second)
	_, err := c.GetVersion(context.Background())
	if errors.Is(err, ErrInvalidCredentials) || !c.credRejectedAt.IsZero() {
		t.Fatalf("unreachable must not be treated as a credential rejection: %v", err)
	}
}
