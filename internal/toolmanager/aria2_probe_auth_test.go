package toolmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeSecuredAria2 imitates an aria2 daemon started with --rpc-secret: a JSON-RPC call whose first parameter is not
// "token:<secret>" is answered with HTTP 400 and error code 1 "Unauthorized" (observed in the V0.9.1 Stage A Sandbox:
// authenticated getVersion -> 200, unauthenticated -> 400).
func fakeSecuredAria2(t *testing.T, secret string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     string        `json:"id"`
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json-rpc")
		authorized := len(req.Params) > 0 && req.Params[0] == "token:"+secret
		if !authorized {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"id":%q,"jsonrpc":"2.0","error":{"code":1,"message":"Unauthorized"}}`, req.ID)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"jsonrpc":"2.0","result":{"enabledFeatures":["HTTPS"],"version":"1.37.0"}}`, req.ID)
	}))
}

func assertNoSecret(t *testing.T, info *ToolInfo, secret string) {
	t.Helper()
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal tool info: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("tool info (as persisted / exported in support bundles) contains the RPC secret: %s", raw)
	}
}

// D-4 regression: a healthy aria2 daemon protected by the configured secret must be reported Active. Before the fix the
// probe sent no token and the daemon was reported unreachable/failed while downloads worked.
func TestAria2Probe_D4_AuthenticatedDaemonIsActive(t *testing.T) {
	const secret = "d4-probe-secret-7f3a"
	ts := fakeSecuredAria2(t, secret)
	defer ts.Close()

	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.RegisterConfig(ToolAria2, ts.URL)
	mgr.RegisterAria2Secret(secret)

	info, err := mgr.Resolve(context.Background(), ToolAria2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Status != StatusActive || info.VerificationStatus != VerificationStatusVerified {
		t.Fatalf("authenticated healthy daemon: got status=%s verification=%s diag=%q", info.Status, info.VerificationStatus, info.Diagnostic)
	}
	if info.Version != "1.37.0" {
		t.Fatalf("expected version 1.37.0, got %q", info.Version)
	}
	assertNoSecret(t, info, secret)
	if rec := mgr.Get(ToolAria2); rec == nil || rec.Status != StatusActive {
		t.Fatalf("cached tool state not active: %+v", rec)
	}
}

func TestAria2Probe_WrongSecretIsAuthenticationFailure(t *testing.T) {
	ts := fakeSecuredAria2(t, "daemon-secret")
	defer ts.Close()

	const wrong = "wrong-secret-value-91c2"
	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.RegisterConfig(ToolAria2, ts.URL)
	mgr.RegisterAria2Secret(wrong)

	info, _ := mgr.Resolve(context.Background(), ToolAria2)
	if info.Status != StatusUnreachable || info.VerificationStatus != VerificationStatusFailed {
		t.Fatalf("wrong secret must not be active: status=%s verification=%s", info.Status, info.VerificationStatus)
	}
	if !strings.Contains(info.Diagnostic, "rejected the configured RPC secret") {
		t.Fatalf("expected authentication diagnostic, got %q", info.Diagnostic)
	}
	assertNoSecret(t, info, wrong)
}

func TestAria2Probe_SecuredDaemonWithoutConfiguredSecret(t *testing.T) {
	ts := fakeSecuredAria2(t, "daemon-secret")
	defer ts.Close()

	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.RegisterConfig(ToolAria2, ts.URL)

	info, _ := mgr.Resolve(context.Background(), ToolAria2)
	if info.Status != StatusUnreachable {
		t.Fatalf("expected unreachable status, got %s", info.Status)
	}
	if !strings.Contains(info.Diagnostic, "requires an RPC secret, and none is configured") {
		t.Fatalf("expected missing-secret diagnostic, got %q", info.Diagnostic)
	}
}

// A daemon without --rpc-secret accepts calls without a token; with no secret configured the probe sends none.
func TestAria2Probe_UnsecuredDaemonWithoutSecretSendsNoToken(t *testing.T) {
	var gotParams []interface{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params []interface{} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotParams = req.Params
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":"tm-probe","result":{"version":"1.37.0"}}`)
	}))
	defer ts.Close()

	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.RegisterConfig(ToolAria2, ts.URL)

	info, _ := mgr.Resolve(context.Background(), ToolAria2)
	if info.Status != StatusActive {
		t.Fatalf("expected active, got %s (%s)", info.Status, info.Diagnostic)
	}
	if len(gotParams) != 0 {
		t.Fatalf("no secret configured: probe must send no token, got params %v", gotParams)
	}
}

func TestAria2Probe_TimeoutIsReportedAsUnresponsive(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	}))
	defer ts.Close()
	defer close(release)

	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.httpClient = &http.Client{Timeout: 150 * time.Millisecond}
	mgr.RegisterConfig(ToolAria2, ts.URL)
	mgr.RegisterAria2Secret("any-secret")

	start := time.Now()
	info, _ := mgr.Resolve(context.Background(), ToolAria2)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("probe was not bounded by its timeout: took %s", elapsed)
	}
	if info.Status != StatusUnreachable || !strings.Contains(info.Diagnostic, "did not respond in time") {
		t.Fatalf("expected unresponsive diagnostic, got status=%s diag=%q", info.Status, info.Diagnostic)
	}
}

func TestAria2Probe_ConnectionRefusedIsUnreachable(t *testing.T) {
	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.RegisterConfig(ToolAria2, "http://127.0.0.1:1/jsonrpc")
	mgr.RegisterAria2Secret("any-secret")

	info, _ := mgr.Resolve(context.Background(), ToolAria2)
	if info.Status != StatusUnreachable || !strings.Contains(info.Diagnostic, "unreachable") {
		t.Fatalf("expected unreachable, got status=%s diag=%q", info.Status, info.Diagnostic)
	}
	assertNoSecret(t, info, "any-secret")
}

// Even if a server echoed the token back in an error message, the error must not carry the secret.
func TestAria2Probe_SecretEchoIsRedacted(t *testing.T) {
	const secret = "echo-me-secret-5521"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":"tm-probe","error":{"code":2,"message":"bad param token:%s"}}`, secret)
	}))
	defer ts.Close()

	mgr := New(t.TempDir(), newMockExecutionRepo())
	mgr.RegisterConfig(ToolAria2, ts.URL)
	mgr.RegisterAria2Secret(secret)

	info, _ := mgr.Resolve(context.Background(), ToolAria2)
	assertNoSecret(t, info, secret)
	if !strings.Contains(info.Diagnostic, "<redacted>") {
		t.Fatalf("expected redaction marker, got %q", info.Diagnostic)
	}
}
