package aria2

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
)

// OBS-3: aria2 failures must reach the user as actionable, secret-free messages instead of generic text.

func TestOBS3_UnauthorizedRPCIsActionable(t *testing.T) {
	const secret = "obs3-secret-value"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The exact reply observed from aria2 1.37.0 (curl in the OBS-2 Sandbox).
		w.Header().Set("Content-Type", "application/json-rpc")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"id":"x","jsonrpc":"2.0","error":{"code":1,"message":"Unauthorized"}}`)
	}))
	defer ts.Close()

	_, err := NewClient(ts.URL, secret).TellStatus("0123456789abcdef")
	if !errors.Is(err, ErrRPCUnauthorized) {
		t.Fatalf("expected ErrRPCUnauthorized, got %v", err)
	}
	if !strings.Contains(err.Error(), "ARIA2_SECRET") || strings.Contains(err.Error(), secret) {
		t.Fatalf("message must name ARIA2_SECRET and never the secret: %q", err.Error())
	}
}

func TestOBS3_UnreachableDaemonIsActionable(t *testing.T) {
	_, err := NewClient("http://127.0.0.1:1/jsonrpc", "s").TellStatus("0123456789abcdef")
	if err == nil || !strings.Contains(err.Error(), "aria2 is not reachable at http://127.0.0.1:1/jsonrpc") {
		t.Fatalf("expected unreachable message, got %v", err)
	}
}

func TestOBS3_UnresponsiveDaemonIsReportedAsTimeout(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer ts.Close()
	defer close(release)
	c := NewClient(ts.URL, "s")
	c.httpClient.Timeout = 100 * time.Millisecond
	_, err := c.TellStatus("0123456789abcdef")
	if err == nil || !strings.Contains(err.Error(), "did not respond") {
		t.Fatalf("expected timeout message, got %v", err)
	}
}

func TestOBS3_ErrorCodeMapping(t *testing.T) {
	cases := []struct{ code, msg, want string }{
		{"0", "", ""},
		{"1", "Download aborted.", "aria2 stopped the download: Download aborted."},
		{"1", "", "aria2 stopped the download for an unspecified reason"},
		{"8", "", "does not support resuming"},
		{"29", "", "temporarily overloaded"},
		{"30", "", "aria2 error code 30"}, // JSON-RPC parse error; previously mislabelled "connection refused"
		{"32", "", "checksum"},
		{"99", "custom aria2 text", "custom aria2 text"},
		{"1", "No URI available.", "could not be reached or stopped responding"},
		{"1", "No URI available.", "Retry continues from where the download stopped"},
		{"1", "No URI available.", "(aria2: No URI available)"},
	}
	for _, c := range cases {
		got := normalizeError(c.code, c.msg)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("normalizeError(%q,%q) = %q, want containing %q", c.code, c.msg, got, c.want)
		}
	}
	if strings.Contains(normalizeError("30", ""), "refused") {
		t.Error("code 30 must not be reported as connection refused")
	}
}

// OBS-1: daemon-level failures are engine outages (the scheduler holds the queue); aria2 refusing one request is not.
func TestOBS1_ClientErrorsClassifiedForEngineHold(t *testing.T) {
	_, unreachable := NewClient("http://127.0.0.1:1/jsonrpc", "s").TellStatus("0123456789abcdef")
	if !job.IsEngineUnavailable(unreachable) || !job.IsEngineUnavailable(fmt.Errorf("aria2 addUri failed: %w", unreachable)) {
		t.Fatalf("unreachable daemon must be an engine outage: %v", unreachable)
	}
	if !job.IsEngineUnavailable(ErrRPCUnauthorized) {
		t.Fatal("rejected RPC secret must be an engine outage (no job can run until it is fixed)")
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"x","jsonrpc":"2.0","error":{"code":1,"message":"No URI to download."}}`)
	}))
	defer ts.Close()
	_, refused := NewClient(ts.URL, "s").AddURI("bad", t.TempDir())
	if refused == nil || job.IsEngineUnavailable(refused) {
		t.Fatalf("a refused request is a job-level error, not an outage: %v", refused)
	}
}
