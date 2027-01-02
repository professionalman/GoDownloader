package aria2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
)

// rpcRecord is one JSON-RPC request the fake daemon received.
type rpcRecord struct {
	Method string
	Params []json.RawMessage
}

// fakeAria2 is a loopback JSON-RPC daemon. replies maps a method to the complete response body; methods without an
// entry get a plain {"result":"OK"}.
type fakeAria2 struct {
	mu      sync.Mutex
	calls   []rpcRecord
	replies map[string]string
	url     string
}

func newFakeAria2(t *testing.T, replies map[string]string) *fakeAria2 {
	t.Helper()
	f := &fakeAria2{replies: replies}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string            `json:"jsonrpc"`
			ID      string            `json:"id"`
			Method  string            `json:"method"`
			Params  []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("fake aria2: undecodable request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.JSONRPC != "2.0" || !strings.HasPrefix(req.ID, "dm-") {
			t.Errorf("fake aria2: malformed envelope jsonrpc=%q id=%q", req.JSONRPC, req.ID)
		}
		f.mu.Lock()
		f.calls = append(f.calls, rpcRecord{Method: req.Method, Params: req.Params})
		reply, ok := f.replies[req.Method]
		f.mu.Unlock()
		if !ok {
			reply = `{"jsonrpc":"2.0","id":"x","result":"OK"}`
		}
		w.Header().Set("Content-Type", "application/json-rpc")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(ts.Close)
	f.url = ts.URL + "/jsonrpc"
	return f
}

func (f *fakeAria2) recorded() []rpcRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rpcRecord(nil), f.calls...)
}

func (f *fakeAria2) last(t *testing.T) rpcRecord {
	t.Helper()
	calls := f.recorded()
	if len(calls) == 0 {
		t.Fatal("fake aria2 received no request")
	}
	return calls[len(calls)-1]
}

func result(v string) string { return `{"jsonrpc":"2.0","id":"x","result":` + v + `}` }

func rpcFailure(code int, msg string) string {
	return `{"jsonrpc":"2.0","id":"x","error":{"code":` + strconv.Itoa(code) + `,"message":"` + msg + `"}}`
}

// paramsJSON renders the recorded params compactly for comparison with expected JSON fragments.
func paramsJSON(t *testing.T, params []json.RawMessage) []string {
	t.Helper()
	out := make([]string, len(params))
	for i, p := range params {
		var v any
		if err := json.Unmarshal(p, &v); err != nil {
			t.Fatalf("param %d not JSON: %v", i, err)
		}
		b, _ := json.Marshal(v) // re-marshal: map keys are emitted sorted, so comparisons are order-independent
		out[i] = string(b)
	}
	return out
}

func TestClient_MethodsSendExpectedRPCAndDecodeResults(t *testing.T) {
	const secret = "s3cret"
	statusJSON := `{"gid":"g1","status":"active","totalLength":"100","completedLength":"40","downloadSpeed":"7",` +
		`"files":[{"path":"C:/dl/a.bin","uris":[{"uri":"http://h/a.bin","status":"used"}]}]}`
	f := newFakeAria2(t, map[string]string{
		"aria2.addUri":          result(`"gid-123"`),
		"aria2.getOption":       result(`{"max-download-limit":"10"}`),
		"aria2.getGlobalOption": result(`{"max-overall-download-limit":"5"}`),
		"aria2.tellStatus":      result(statusJSON),
		"aria2.tellActive":      result(`[` + statusJSON + `,{"gid":"g2","status":"active"}]`),
		"aria2.tellWaiting":     result(`[{"gid":"g3","status":"waiting"}]`),
		"aria2.tellStopped":     result(`[{"gid":"g4","status":"complete"},{"gid":"g5","status":"error","errorCode":"3"}]`),
	})
	c := NewClient(f.url, secret)

	cases := []struct {
		name       string
		call       func() (any, error)
		wantMethod string
		wantParams []string // after the token
		want       any
	}{
		{"AddURI", func() (any, error) { return c.AddURI("http://h/a.bin", "C:/dl") },
			"aria2.addUri", []string{`["http://h/a.bin"]`, `{"dir":"C:/dl"}`}, "gid-123"},
		{"AddURIWithOptions nil options", func() (any, error) { return c.AddURIWithOptions("http://h/b.bin", nil) },
			"aria2.addUri", []string{`["http://h/b.bin"]`, `{}`}, "gid-123"},
		{"ChangeOption", func() (any, error) {
			return nil, c.ChangeOption("g1", map[string]any{"max-download-limit": "10"})
		}, "aria2.changeOption", []string{`"g1"`, `{"max-download-limit":"10"}`}, nil},
		{"GetOption", func() (any, error) { return c.GetOption("g1") },
			"aria2.getOption", []string{`"g1"`}, map[string]string{"max-download-limit": "10"}},
		{"ChangeGlobalOption", func() (any, error) {
			return nil, c.ChangeGlobalOption(map[string]any{"max-overall-download-limit": "5"})
		}, "aria2.changeGlobalOption", []string{`{"max-overall-download-limit":"5"}`}, nil},
		{"GetGlobalOption", func() (any, error) { return c.GetGlobalOption() },
			"aria2.getGlobalOption", []string{}, map[string]string{"max-overall-download-limit": "5"}},
		{"Remove", func() (any, error) { return nil, c.Remove("g1") }, "aria2.remove", []string{`"g1"`}, nil},
		{"ForceRemove", func() (any, error) { return nil, c.ForceRemove("g1") }, "aria2.forceRemove", []string{`"g1"`}, nil},
		{"Pause", func() (any, error) { return nil, c.Pause("g1") }, "aria2.pause", []string{`"g1"`}, nil},
		{"Unpause", func() (any, error) { return nil, c.Unpause("g1") }, "aria2.unpause", []string{`"g1"`}, nil},
		{"TellWaiting", func() (any, error) {
			infos, err := c.TellWaiting(0, 10)
			return gids(infos), err
		}, "aria2.tellWaiting", []string{`0`, `10`}, []string{"g3"}},
		{"TellStopped", func() (any, error) {
			infos, err := c.TellStopped(5, 20)
			return gids(infos), err
		}, "aria2.tellStopped", []string{`5`, `20`}, []string{"g4", "g5"}},
		{"TellActive", func() (any, error) {
			infos, err := c.TellActive()
			return gids(infos), err
		}, "aria2.tellActive", []string{}, []string{"g1", "g2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.call()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.want != nil && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("result = %#v, want %#v", got, tc.want)
			}
			rec := f.last(t)
			if rec.Method != tc.wantMethod {
				t.Fatalf("method = %q, want %q", rec.Method, tc.wantMethod)
			}
			params := paramsJSON(t, rec.Params)
			if len(params) == 0 || params[0] != `"token:`+secret+`"` {
				t.Fatalf("first param must be the RPC token, got %v", params)
			}
			if !reflect.DeepEqual(params[1:], tc.wantParams) {
				t.Fatalf("params = %v, want %v", params[1:], tc.wantParams)
			}
		})
	}

	info, err := c.TellStatus("g1")
	if err != nil {
		t.Fatalf("TellStatus: %v", err)
	}
	if info.GID != "g1" || info.Status != "active" || info.TotalLength != "100" || info.CompletedLength != "40" ||
		info.DownloadSpeed != "7" || len(info.Files) != 1 || info.Files[0].Path != "C:/dl/a.bin" ||
		len(info.Files[0].URIs) != 1 || info.Files[0].URIs[0].Status != "used" {
		t.Fatalf("decoded status = %+v", info)
	}
}

func gids(infos []StatusInfo) []string {
	out := make([]string, 0, len(infos))
	for _, i := range infos {
		out = append(out, i.GID)
	}
	return out
}

func TestClient_EmptySecretSendsNoToken(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.tellActive": result(`[]`)})
	infos, err := NewClient(f.url, "").TellActive()
	if err != nil || len(infos) != 0 {
		t.Fatalf("TellActive = (%v, %v), want empty list", infos, err)
	}
	if params := f.last(t).Params; len(params) != 0 {
		t.Fatalf("no token may be sent without a secret, got params %v", paramsJSON(t, params))
	}
}

func TestClient_RequestIDsAreUniquePerCall(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		seen[req.ID] = true
		mu.Unlock()
		_, _ = io.WriteString(w, result(`"OK"`))
	}))
	defer ts.Close()
	c := NewClient(ts.URL, "")
	for i := 0; i < 5; i++ {
		if err := c.Pause("g"); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 5 || !seen["dm-1"] || !seen["dm-5"] {
		t.Fatalf("request ids = %v, want dm-1..dm-5", seen)
	}
}

func TestClient_ResultDecodeErrors(t *testing.T) {
	f := newFakeAria2(t, map[string]string{
		"aria2.addUri":          result(`42`),
		"aria2.getOption":       result(`"not-an-object"`),
		"aria2.getGlobalOption": result(`[1,2]`),
		"aria2.tellStatus":      result(`"not-an-object"`),
		"aria2.tellActive":      result(`{"not":"a list"}`),
		"aria2.tellWaiting":     result(`"x"`),
		"aria2.tellStopped":     result(`7`),
	})
	c := NewClient(f.url, "s")
	cases := []struct {
		name string
		call func() error
		want string
	}{
		{"AddURI", func() error { _, err := c.AddURI("u", "d"); return err }, "unmarshal gid"},
		{"GetOption", func() error { _, err := c.GetOption("g"); return err }, "unmarshal options"},
		{"GetGlobalOption", func() error { _, err := c.GetGlobalOption(); return err }, "unmarshal global options"},
		{"TellStatus", func() error { _, err := c.TellStatus("g"); return err }, "unmarshal status"},
		{"TellActive", func() error { _, err := c.TellActive(); return err }, "unmarshal active list"},
		{"TellWaiting", func() error { _, err := c.TellWaiting(0, 1); return err }, "unmarshal waiting list"},
		{"TellStopped", func() error { _, err := c.TellStopped(0, 1); return err }, "unmarshal stopped list"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
			if job.IsEngineUnavailable(err) {
				t.Fatalf("a malformed result is not an engine outage: %v", err)
			}
		})
	}
}

func TestClient_RPCErrorReachesEveryMethod(t *testing.T) {
	methods := []string{"aria2.addUri", "aria2.changeOption", "aria2.getOption", "aria2.changeGlobalOption",
		"aria2.getGlobalOption", "aria2.tellStatus", "aria2.remove", "aria2.forceRemove", "aria2.pause",
		"aria2.unpause", "aria2.tellActive", "aria2.tellWaiting", "aria2.tellStopped"}
	replies := map[string]string{}
	for _, m := range methods {
		replies[m] = rpcFailure(1, "GID g is not found")
	}
	f := newFakeAria2(t, replies)
	c := NewClient(f.url, "s")
	calls := map[string]func() error{
		"aria2.addUri":             func() error { _, err := c.AddURIWithOptions("u", map[string]any{"dir": "d"}); return err },
		"aria2.changeOption":       func() error { return c.ChangeOption("g", map[string]any{}) },
		"aria2.getOption":          func() error { _, err := c.GetOption("g"); return err },
		"aria2.changeGlobalOption": func() error { return c.ChangeGlobalOption(map[string]any{}) },
		"aria2.getGlobalOption":    func() error { _, err := c.GetGlobalOption(); return err },
		"aria2.tellStatus":         func() error { _, err := c.TellStatus("g"); return err },
		"aria2.remove":             func() error { return c.Remove("g") },
		"aria2.forceRemove":        func() error { return c.ForceRemove("g") },
		"aria2.pause":              func() error { return c.Pause("g") },
		"aria2.unpause":            func() error { return c.Unpause("g") },
		"aria2.tellActive":         func() error { _, err := c.TellActive(); return err },
		"aria2.tellWaiting":        func() error { _, err := c.TellWaiting(0, 1); return err },
		"aria2.tellStopped":        func() error { _, err := c.TellStopped(0, 1); return err },
	}
	for _, m := range methods {
		err := calls[m]()
		if err == nil || err.Error() != "aria2 error 1: GID g is not found" {
			t.Errorf("%s: error = %v, want the aria2 error text", m, err)
		}
		if job.IsEngineUnavailable(err) {
			t.Errorf("%s: a refused request must not hold the engine: %v", m, err)
		}
	}
	if got := len(f.recorded()); got != len(methods) {
		t.Fatalf("fake received %d requests, want %d", got, len(methods))
	}
}

func TestClient_UnauthorizedMatchIsCaseAndSpaceInsensitive(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.pause": rpcFailure(1, "  unauthorized ")})
	if err := NewClient(f.url, "s").Pause("g"); !errors.Is(err, ErrRPCUnauthorized) {
		t.Fatalf("error = %v, want ErrRPCUnauthorized", err)
	}
	// Same text under a different code is an ordinary RPC error.
	f2 := newFakeAria2(t, map[string]string{"aria2.pause": rpcFailure(2, "Unauthorized")})
	err := NewClient(f2.url, "s").Pause("g")
	if errors.Is(err, ErrRPCUnauthorized) || err == nil || err.Error() != "aria2 error 2: Unauthorized" {
		t.Fatalf("code 2 must not be treated as a secret rejection: %v", err)
	}
}

func TestClient_MalformedResponseBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html>proxy error page</html>")
	}))
	defer ts.Close()
	_, err := NewClient(ts.URL, "s").TellStatus("g")
	if err == nil || !strings.HasPrefix(err.Error(), "unmarshal response:") {
		t.Fatalf("error = %v, want unmarshal response failure", err)
	}
}

func TestClient_TruncatedResponseBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer cannot be hijacked")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		// Promise 100 bytes, deliver a few, then drop the connection.
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"id\":")
		_ = buf.Flush()
	}))
	defer ts.Close()
	_, err := NewClient(ts.URL, "s").TellStatus("g")
	if err == nil || !strings.HasPrefix(err.Error(), "read response:") {
		t.Fatalf("error = %v, want read response failure", err)
	}
}

func TestClient_UnmarshalableParamsFailBeforeSending(t *testing.T) {
	f := newFakeAria2(t, nil)
	err := NewClient(f.url, "s").ChangeOption("g", map[string]any{"bad": make(chan int)})
	if err == nil || !strings.HasPrefix(err.Error(), "marshal request:") {
		t.Fatalf("error = %v, want marshal request failure", err)
	}
	if n := len(f.recorded()); n != 0 {
		t.Fatalf("nothing may be sent when the request cannot be encoded, fake saw %d request(s)", n)
	}
}

func TestUnavailableError_MessageAndUnwrap(t *testing.T) {
	cause := io.ErrUnexpectedEOF
	wrapped := &UnavailableError{Msg: "aria2 is down", Err: cause}
	if wrapped.Error() != "aria2 is down: unexpected EOF" {
		t.Fatalf("Error() = %q", wrapped.Error())
	}
	if !errors.Is(wrapped, cause) || errors.Unwrap(wrapped) != cause {
		t.Fatal("UnavailableError must unwrap to its cause")
	}
	if !wrapped.EngineUnavailable() || !job.IsEngineUnavailable(wrapped) {
		t.Fatal("UnavailableError must mark an engine outage")
	}
	bare := &UnavailableError{Msg: "no cause"}
	if bare.Error() != "no cause" || bare.Unwrap() != nil {
		t.Fatalf("bare error = %q unwrap=%v", bare.Error(), bare.Unwrap())
	}

	// A real refused connection keeps the transport error reachable for diagnostics.
	_, err := NewClient("http://127.0.0.1:1/jsonrpc", "s").TellActive()
	var ue *UnavailableError
	if !errors.As(err, &ue) || ue.Unwrap() == nil {
		t.Fatalf("unreachable daemon error = %#v, want UnavailableError with a cause", err)
	}
}

func TestParseInt64(t *testing.T) {
	cases := map[string]int64{"0": 0, "123": 123, "-5": -5, "9223372036854775807": 1<<63 - 1, "": 0, "12.5": 0, "abc": 0,
		"99999999999999999999": 1<<63 - 1} // overflow saturates (strconv returns the clamped value with ErrRange)
	for in, want := range cases {
		if got := ParseInt64(in); got != want {
			t.Errorf("ParseInt64(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestMapAria2Status(t *testing.T) {
	cases := map[string]job.JobStatus{
		"active":   job.StatusDownloading,
		"waiting":  job.StatusQueued,
		"paused":   job.StatusPaused,
		"complete": job.StatusCompleted,
		"error":    job.StatusFailed,
		"removed":  job.StatusCancelled,
		"":         job.StatusFailed,
		"Active":   job.StatusFailed, // aria2 statuses are lower-case; anything else is unknown
		"seeding":  job.StatusFailed,
	}
	for raw, want := range cases {
		if got := mapAria2Status(raw); got != want {
			t.Errorf("mapAria2Status(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNormalizeError_Fallbacks(t *testing.T) {
	cases := []struct{ code, msg, want string }{
		{"", "", "An unknown download error occurred."},
		{"", "Error: disk exploded", "disk exploded"},
		{"", "error   timeout talking to peer  ", "timeout talking to peer"},
		{"41", "", "Download failed with aria2 error code 41."},
		{"41", "  ", "Download failed with aria2 error code 41."},
		{"3", "aria2's own 404 text", "The file was not found on the server (404)."}, // known code wins over detail
		{"1", "error ", "aria2 stopped the download for an unspecified reason. Retry, or check the aria2 log for details."},
		{"1", "No URI available", "The server could not be reached or stopped responding, and aria2 gave up after its retries (aria2: No URI available). Retry continues from where the download stopped."},
	}
	for _, c := range cases {
		if got := normalizeError(c.code, c.msg); got != c.want {
			t.Errorf("normalizeError(%q, %q) = %q, want %q", c.code, c.msg, got, c.want)
		}
	}
}

func TestEngine_Capabilities(t *testing.T) {
	caps := NewEngine("http://127.0.0.1:1/jsonrpc", "").Capabilities()
	if !caps.Pause || !caps.Resume || !caps.Cancel || !caps.Retry || !caps.GlobalDownloadLimit ||
		!caps.PerJobDownloadLimit || !caps.Proxy || !caps.UserAgent || !caps.CustomHeaders || !caps.RetryPolicy ||
		!caps.TimeoutPolicy || !caps.Connections {
		t.Fatalf("aria2 must advertise its direct-download controls: %+v", caps)
	}
	if caps.PerJobUploadLimit || caps.FileSelection || caps.Trackers || caps.SeedingPolicy || len(caps.StartupOnly) != 0 {
		t.Fatalf("aria2 must not advertise torrent-only or startup-only controls: %+v", caps)
	}
	if !reflect.DeepEqual(caps.ProxyProtocols, []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP}) {
		t.Fatalf("proxy protocols = %v, want only http", caps.ProxyProtocols)
	}
}

// lastOptions decodes the options object of the most recent aria2.addUri call.
func lastOptions(t *testing.T, f *fakeAria2) map[string]any {
	t.Helper()
	rec := f.last(t)
	if rec.Method != "aria2.addUri" {
		t.Fatalf("method = %q, want aria2.addUri", rec.Method)
	}
	var opts map[string]any
	if err := json.Unmarshal(rec.Params[len(rec.Params)-1], &opts); err != nil {
		t.Fatalf("options param: %v", err)
	}
	return opts
}

func TestEngine_StartConflictPolicies(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.addUri": result(`"gid-start"`)})
	eng := NewEngine(f.url, "")
	cases := []struct {
		policy           job.FilenameConflictPolicy
		renaming, overwr any // nil: option must be absent
	}{
		{job.ConflictPolicyOverwrite, "false", "true"},
		{job.ConflictPolicyFail, "false", "false"},
		{job.ConflictPolicyRename, "true", "false"},
		{job.ConflictPolicyEngineManaged, "true", "false"},
		{"", "true", "false"},
		{"unknown-policy", nil, nil}, // unknown values leave aria2's own defaults in place
	}
	for _, tc := range cases {
		t.Run(string(tc.policy), func(t *testing.T) {
			dir := t.TempDir()
			j := &job.Job{ID: "j-" + string(tc.policy), Source: "https://example.com/file.iso", ConflictPolicy: tc.policy}
			gid, err := eng.Start(context.Background(), j, dir)
			if err != nil || gid != "gid-start" {
				t.Fatalf("Start = (%q, %v)", gid, err)
			}
			rec := f.last(t)
			var uris []string
			if err := json.Unmarshal(rec.Params[0], &uris); err != nil || !reflect.DeepEqual(uris, []string{j.Source}) {
				t.Fatalf("uris param = %s (%v)", rec.Params[0], err)
			}
			opts := lastOptions(t, f)
			if opts["dir"] != dir {
				t.Fatalf("dir = %v, want %q", opts["dir"], dir)
			}
			if opts["auto-file-renaming"] != tc.renaming || opts["allow-overwrite"] != tc.overwr {
				t.Fatalf("auto-file-renaming=%v allow-overwrite=%v, want %v/%v", opts["auto-file-renaming"], opts["allow-overwrite"], tc.renaming, tc.overwr)
			}
		})
	}
}

func TestEngine_StartFallsBackToPersistedPolicy(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.addUri": result(`"gid-p"`)})
	j := &job.Job{ID: "persisted", Source: "https://example.com/a.zip", NetworkPolicy: networkpolicy.JobNetworkPolicy{
		DownloadLimitBytesPerSecond: 2048,
		Proxy:                       networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled},
		UserAgent:                   "Persisted-UA",
	}}
	if j.RuntimeNetworkPolicy() != nil {
		t.Fatal("precondition: no runtime policy")
	}
	if _, err := NewEngine(f.url, "").Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	opts := lastOptions(t, f)
	if opts["max-download-limit"] != "2048" || opts["user-agent"] != "Persisted-UA" {
		t.Fatalf("persisted policy not applied: %#v", opts)
	}
	if v, ok := opts["all-proxy"]; !ok || v != "" {
		t.Fatalf("disabled proxy must clear all-proxy explicitly, got %#v (present=%v)", v, ok)
	}
}

func TestEngine_StartWrapsAddURIError(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.addUri": rpcFailure(28, "Invalid option")})
	gid, err := NewEngine(f.url, "").Start(context.Background(), &job.Job{ID: "x", Source: "https://example.com/x"}, t.TempDir())
	if gid != "" || err == nil || err.Error() != "aria2 addUri failed: aria2 error 28: Invalid option" {
		t.Fatalf("Start = (%q, %v)", gid, err)
	}
}

func TestApplyAria2Policy_OptionalFieldsStayAbsent(t *testing.T) {
	cases := []struct {
		name    string
		runtime *networkpolicy.RuntimePolicy
		want    map[string]any
	}{
		{"zero policy adds nothing", &networkpolicy.RuntimePolicy{}, map[string]any{}},
		{"system proxy leaves aria2 proxy settings alone", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem, Host: "ignored", Port: 1},
		}}, map[string]any{}},
		{"custom proxy without credentials", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: "proxy.lan", Port: 3128},
		}}, map[string]any{"all-proxy": "http://proxy.lan:3128"}},
		{"password without username is still passed", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Host: "p", Port: 1},
		}, ProxyPassword: "pw"}, map[string]any{"all-proxy": "http://p:1", "all-proxy-passwd": "pw"}},
		{"headers without a value are dropped", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			HTTPHeaders: []networkpolicy.HTTPHeader{
				{Name: "X-Empty"},
				{Name: "Authorization", Sensitive: true, HasValue: true}, // no runtime secret resolved
				{Name: "Cookie", Sensitive: true, Value: "persisted-value-must-not-be-used"},
			},
		}, HeaderValues: map[string]string{"x-other": "v"}}, map[string]any{}},
		{"sensitive header is looked up case-insensitively", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			HTTPHeaders: []networkpolicy.HTTPHeader{{Name: "X-Api-Key", Sensitive: true}},
		}, HeaderValues: map[string]string{"x-api-key": "k1"}}, map[string]any{"header": []string{"X-Api-Key: k1"}}},
		{"only positive retry and timeout values are sent", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			RetryPolicy:   networkpolicy.RetryPolicy{MaxAttempts: 0, RetryWaitSeconds: 9},
			TimeoutPolicy: networkpolicy.TimeoutPolicy{ConnectTimeoutSeconds: -1, RequestTimeoutSeconds: 30},
		}}, map[string]any{"retry-wait": "9", "timeout": "30"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{}
			applyAria2Policy(opts, tc.runtime)
			if !reflect.DeepEqual(opts, tc.want) {
				t.Fatalf("options = %#v, want %#v", opts, tc.want)
			}
		})
	}
}

func TestEngine_GlobalDownloadLimit(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.getGlobalOption": result(`{"max-overall-download-limit":"4096"}`)})
	eng := NewEngine(f.url, "")
	if err := eng.SetGlobalDownloadLimit(context.Background(), 4096); err != nil {
		t.Fatal(err)
	}
	rec := f.last(t)
	if rec.Method != "aria2.changeGlobalOption" || !reflect.DeepEqual(paramsJSON(t, rec.Params), []string{`{"max-overall-download-limit":"4096"}`}) {
		t.Fatalf("set request = %s %v", rec.Method, paramsJSON(t, rec.Params))
	}
	got, err := eng.GetGlobalDownloadLimit(context.Background())
	if err != nil || got != 4096 {
		t.Fatalf("GetGlobalDownloadLimit = (%d, %v), want 4096", got, err)
	}

	bad := newFakeAria2(t, map[string]string{"aria2.getGlobalOption": result(`{"max-overall-download-limit":"1M"}`)})
	_, err = NewEngine(bad.url, "").GetGlobalDownloadLimit(context.Background())
	var numErr *strconv.NumError
	if !errors.As(err, &numErr) {
		t.Fatalf("a non-numeric limit must surface the parse error, got %v", err)
	}

	failing := newFakeAria2(t, map[string]string{
		"aria2.getGlobalOption":    rpcFailure(1, "boom"),
		"aria2.changeGlobalOption": rpcFailure(1, "denied"),
	})
	if _, err := NewEngine(failing.url, "").GetGlobalDownloadLimit(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("RPC error must propagate, got %v", err)
	}
	if err := NewEngine(failing.url, "").SetGlobalDownloadLimit(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("RPC error must propagate, got %v", err)
	}
}

func TestEngine_PerJobDownloadLimit(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.getOption": result(`{"max-download-limit":"100"}`)})
	eng := NewEngine(f.url, "")
	noID := &job.Job{ID: "no-gid"}
	if err := eng.SetDownloadLimit(context.Background(), noID, 1); err == nil || err.Error() != "no engine ID for job no-gid" {
		t.Fatalf("SetDownloadLimit without gid = %v", err)
	}
	if _, err := eng.GetDownloadLimit(context.Background(), noID); err == nil || err.Error() != "no engine ID for job no-gid" {
		t.Fatalf("GetDownloadLimit without gid = %v", err)
	}
	if n := len(f.recorded()); n != 0 {
		t.Fatalf("no RPC may be sent without a gid, saw %d", n)
	}

	j := &job.Job{ID: "j", EngineID: "gid-7"}
	if err := eng.SetDownloadLimit(context.Background(), j, 100); err != nil {
		t.Fatal(err)
	}
	rec := f.last(t)
	if rec.Method != "aria2.changeOption" || !reflect.DeepEqual(paramsJSON(t, rec.Params), []string{`"gid-7"`, `{"max-download-limit":"100"}`}) {
		t.Fatalf("set request = %s %v", rec.Method, paramsJSON(t, rec.Params))
	}
	if got, err := eng.GetDownloadLimit(context.Background(), j); err != nil || got != 100 {
		t.Fatalf("GetDownloadLimit = (%d, %v), want 100", got, err)
	}
	if rec := f.last(t); rec.Method != "aria2.getOption" || !reflect.DeepEqual(paramsJSON(t, rec.Params), []string{`"gid-7"`}) {
		t.Fatalf("get request = %s %v", rec.Method, paramsJSON(t, rec.Params))
	}

	failing := newFakeAria2(t, map[string]string{"aria2.getOption": rpcFailure(1, "GID gid-7 is not found")})
	if _, err := NewEngine(failing.url, "").GetDownloadLimit(context.Background(), j); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("RPC error must propagate, got %v", err)
	}
}

// The user changed the proxy and removed a header and the speed limit while the download was paused.
func TestResumeUsesTheCurrentNetworkSettings(t *testing.T) {
	f := newFakeAria2(t, map[string]string{"aria2.getGlobalOption": result(`{"user-agent":"aria2","split":"5","max-tries":"5","dir":"C:/x"}`)})
	j := &job.Job{ID: "j", EngineID: "g"}
	j.SetRuntimeNetworkPolicy(&networkpolicy.RuntimePolicy{ProxyPassword: "pw", Policy: networkpolicy.JobNetworkPolicy{
		Proxy:       networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: "new.lan", Port: 3128},
		RetryPolicy: networkpolicy.RetryPolicy{MaxAttempts: 9},
	}})
	if err := NewEngine(f.url, "").Resume(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	calls := f.recorded()
	if len(calls) != 3 || calls[1].Method != "aria2.changeOption" || calls[2].Method != "aria2.unpause" {
		t.Fatalf("calls %+v", calls)
	}
	var got map[string]any
	if err := json.Unmarshal(calls[1].Params[1], &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"all-proxy": "http://new.lan:3128", "all-proxy-user": "", "all-proxy-passwd": "pw", "no-proxy": "", "user-agent": "aria2",
		"split": "5", "max-tries": "9", "header": []any{""}, "max-download-limit": "0"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("options %v\nwant    %v", got, want)
	}

	// With the wrong proxy the download must not go on.
	f = newFakeAria2(t, map[string]string{"aria2.getGlobalOption": result(`{}`), "aria2.changeOption": rpcFailure(1, "bad value")})
	if err := NewEngine(f.url, "").Resume(context.Background(), j); err == nil || f.last(t).Method != "aria2.changeOption" {
		t.Fatalf("resumed with the old settings: %v", err)
	}
}

func TestEngine_PauseResumeCancel(t *testing.T) {
	cases := []struct {
		name, method, failPrefix string
		call                     func(*Aria2Engine, *job.Job) error
	}{
		{"Pause", "aria2.pause", "aria2 pause failed: ", func(e *Aria2Engine, j *job.Job) error { return e.Pause(context.Background(), j) }},
		{"Resume", "aria2.unpause", "aria2 unpause failed: ", func(e *Aria2Engine, j *job.Job) error { return e.Resume(context.Background(), j) }},
		{"Cancel", "aria2.forceRemove", "aria2 cancel failed: ", func(e *Aria2Engine, j *job.Job) error { return e.Cancel(context.Background(), j) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAria2(t, nil)
			eng := NewEngine(f.url, "tok")
			if err := tc.call(eng, &job.Job{ID: "j0"}); err == nil || err.Error() != "no engine ID for job j0" {
				t.Fatalf("without gid: %v", err)
			}
			if err := tc.call(eng, &job.Job{ID: "j1", EngineID: "gid-1"}); err != nil {
				t.Fatalf("with gid: %v", err)
			}
			rec := f.last(t)
			if rec.Method != tc.method || !reflect.DeepEqual(paramsJSON(t, rec.Params), []string{`"token:tok"`, `"gid-1"`}) {
				t.Fatalf("request = %s %v", rec.Method, paramsJSON(t, rec.Params))
			}

			failing := newFakeAria2(t, map[string]string{tc.method: rpcFailure(1, "GID gid-1 cannot be changed")})
			err := tc.call(NewEngine(failing.url, ""), &job.Job{ID: "j1", EngineID: "gid-1"})
			if err == nil || err.Error() != tc.failPrefix+"aria2 error 1: GID gid-1 cannot be changed" {
				t.Fatalf("RPC failure = %v", err)
			}
		})
	}

	// An unreachable daemon stays classified as an outage through the engine's wrapping.
	err := NewEngine("http://127.0.0.1:1/jsonrpc", "").Pause(context.Background(), &job.Job{ID: "j", EngineID: "g"})
	if !job.IsEngineUnavailable(err) || !strings.HasPrefix(err.Error(), "aria2 pause failed: aria2 is not reachable") {
		t.Fatalf("unreachable pause = %v", err)
	}
}

func TestEngine_StatusMapping(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  job.EngineStatus
	}{
		{"active with speed", `{"gid":"g","status":"active","totalLength":"1000","completedLength":"250","downloadSpeed":"50",` +
			`"files":[{"path":"C:/dl/file.iso","uris":[]}]}`,
			job.EngineStatus{Status: job.StatusDownloading, TotalBytes: 1000, CompletedBytes: 250, SpeedBytesPerSecond: 50,
				ETASeconds: 15, Progress: 25, FileName: "file.iso", OutputPath: "C:/dl/file.iso"}},
		{"complete has no eta", `{"gid":"g","status":"complete","totalLength":"1000","completedLength":"1000","downloadSpeed":"80",` +
			`"files":[{"path":"C:/dl/done.zip"}]}`,
			job.EngineStatus{Status: job.StatusCompleted, TotalBytes: 1000, CompletedBytes: 1000, SpeedBytesPerSecond: 80,
				Progress: 100, FileName: "done.zip", OutputPath: "C:/dl/done.zip"}},
		{"unknown size has no progress or eta", `{"gid":"g","status":"waiting","totalLength":"0","completedLength":"0","downloadSpeed":"10","files":[{"path":""}]}`,
			job.EngineStatus{Status: job.StatusQueued, SpeedBytesPerSecond: 10}},
		{"failed download carries the mapped error", `{"gid":"g","status":"error","totalLength":"10","completedLength":"5","downloadSpeed":"0","errorCode":"3","errorMessage":"Resource not found"}`,
			job.EngineStatus{Status: job.StatusFailed, TotalBytes: 10, CompletedBytes: 5, Progress: 50,
				Error: "The file was not found on the server (404)."}},
		{"unknown status is a failure with a generic message", `{"gid":"g","status":"mystery"}`,
			job.EngineStatus{Status: job.StatusFailed, Error: "An unknown download error occurred."}},
		{"removed is cancelled without error text", `{"gid":"g","status":"removed","errorCode":"5"}`,
			job.EngineStatus{Status: job.StatusCancelled}},
		{"paused keeps byte counters", `{"gid":"g","status":"paused","totalLength":"400","completedLength":"100","downloadSpeed":"0"}`,
			job.EngineStatus{Status: job.StatusPaused, TotalBytes: 400, CompletedBytes: 100, Progress: 25}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAria2(t, map[string]string{"aria2.tellStatus": result(tc.reply)})
			got, err := NewEngine(f.url, "").Status(context.Background(), &job.Job{ID: "j", EngineID: "g"})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(*got, tc.want) {
				t.Fatalf("status = %+v\nwant     %+v", *got, tc.want)
			}
			if rec := f.last(t); rec.Method != "aria2.tellStatus" || !reflect.DeepEqual(paramsJSON(t, rec.Params), []string{`"g"`}) {
				t.Fatalf("request = %s %v", rec.Method, paramsJSON(t, rec.Params))
			}
		})
	}
}

// After Retry, aria2 works on a new task that knows nothing of the kept part before the server has answered.
func TestEngine_StatusOfANewTaskKeepsTheKnownPart(t *testing.T) {
	j := &job.Job{ID: "j", EngineID: "g", TotalBytes: 400, CompletedBytes: 100}
	for status, want := range map[string]int64{"active": 100, "error": 100, "complete": 0} {
		f := newFakeAria2(t, map[string]string{"aria2.tellStatus": result(`{"gid":"g","status":"` + status + `","totalLength":"0","completedLength":"0"}`)})
		got, err := NewEngine(f.url, "").Status(context.Background(), j)
		if err != nil || got.CompletedBytes != want {
			t.Fatalf("%s: %+v, %v", status, got, err)
		}
	}
}

func TestEngine_StatusErrors(t *testing.T) {
	if _, err := NewEngine("http://127.0.0.1:1/jsonrpc", "").Status(context.Background(), &job.Job{ID: "nogid"}); err == nil ||
		err.Error() != "no engine ID for job nogid" {
		t.Fatalf("Status without gid = %v", err)
	}
	f := newFakeAria2(t, map[string]string{"aria2.tellStatus": rpcFailure(1, "GID g is not found")})
	st, err := NewEngine(f.url, "").Status(context.Background(), &job.Job{ID: "j", EngineID: "g"})
	if st != nil || err == nil || err.Error() != "aria2 tellStatus failed: aria2 error 1: GID g is not found" {
		t.Fatalf("Status RPC failure = (%v, %v)", st, err)
	}
}

// aria2 forgets its downloads when it is restarted without a session file.
func TestDownloadForgottenByAria2(t *testing.T) {
	const gone = "GID g is not found"
	for name, policy := range map[string]*networkpolicy.RuntimePolicy{
		"unpause fails": nil,
		"new settings fail": {Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom,
			Protocol: networkpolicy.ProxyProtocolHTTP, Host: "p.lan", Port: 3128, NoProxy: []string{"a.lan", "b.lan"}}}},
	} {
		for want, j := range map[string]*job.Job{
			"C:/work": {ID: "j", EngineID: "g", Source: "http://h/f", WorkDir: "C:/work", DestinationDir: "C:/dest"},
			"C:/dest": {ID: "j", EngineID: "g", Source: "http://h/f", DestinationDir: "C:/dest"},
		} {
			f := newFakeAria2(t, map[string]string{"aria2.getGlobalOption": result(`{}`), "aria2.changeOption": rpcFailure(1, gone),
				"aria2.unpause": rpcFailure(1, gone), "aria2.addUri": result(`"new"`)})
			j.SetRuntimeNetworkPolicy(policy)
			if err := NewEngine(f.url, "").Resume(context.Background(), j); err != nil || j.EngineID != "new" {
				t.Fatalf("%s: engine ID %q, %v", name, j.EngineID, err)
			}
			var opts map[string]any
			if rec := f.last(t); rec.Method != "aria2.addUri" || json.Unmarshal(rec.Params[1], &opts) != nil || opts["dir"] != want {
				t.Fatalf("%s: last call %s, options %v, want the folder %s", name, rec.Method, opts, want)
			}
			if policy != nil && opts["no-proxy"] != "a.lan,b.lan" {
				t.Fatalf("no-proxy = %v", opts["no-proxy"])
			}
		}
	}
	f := newFakeAria2(t, map[string]string{"aria2.forceRemove": rpcFailure(1, gone)})
	if err := NewEngine(f.url, "").Cancel(context.Background(), &job.Job{ID: "j", EngineID: "g"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
}

func TestLastContact(t *testing.T) {
	ask := func(url string) *settings.EngineContact {
		e := NewEngine(url, "")
		if e.LastContact() != nil {
			t.Fatal("known before the first request")
		}
		_, _ = e.GetGlobalDownloadLimit(context.Background())
		return e.LastContact()
	}
	answers := map[string]bool{
		`{"result":{"max-overall-download-limit":"0"}}`:  true,
		`{"error":{"code":1,"message":"No such thing"}}`: true,
		`{"error":{"code":1,"message":"Unauthorized"}}`:  false,
		`<html>another server</html>`:                    false,
	}
	for answer, want := range answers {
		f := newFakeAria2(t, map[string]string{"aria2.getGlobalOption": answer})
		if got := ask(f.url); got == nil || got.Ready != want || got.CheckedAt.IsZero() {
			t.Errorf("%s: %+v, want %v", answer, got, want)
		}
	}
	if got := ask("http://127.0.0.1:1/jsonrpc"); got == nil || got.Ready {
		t.Errorf("nobody listens: %+v", got)
	}
}
