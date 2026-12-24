package qbittorrent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// ---------------------------------------------------------------------------------------------------------------
// fake qBittorrent Web API
// ---------------------------------------------------------------------------------------------------------------

type qbCall struct {
	Method string
	Path   string
	Query  url.Values
	Form   url.Values
}

// fakeQB is a loopback qBittorrent Web API. Login succeeds with a SID cookie unless a route overrides it; every
// non-login request is recorded with its parsed form so tests can assert the exact Web API traffic.
type fakeQB struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []qbCall
	routes map[string]http.HandlerFunc
}

func newFakeQB(t *testing.T, routes map[string]http.HandlerFunc) *fakeQB {
	t.Helper()
	f := &fakeQB{t: t, routes: routes}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeQB) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		_ = r.ParseMultipartForm(1 << 20)
	} else {
		_ = r.ParseForm()
	}
	if r.URL.Path != "/api/v2/auth/login" {
		form := url.Values{}
		for k, v := range r.PostForm {
			form[k] = v
		}
		if r.MultipartForm != nil {
			for k, v := range r.MultipartForm.Value {
				form[k] = v
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, qbCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Form: form})
		f.mu.Unlock()
	}
	if h, ok := f.routes[r.URL.Path]; ok {
		h(w, r)
		return
	}
	if r.URL.Path == "/api/v2/auth/login" {
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid", Path: "/"})
		_, _ = w.Write([]byte("Ok."))
		return
	}
	http.NotFound(w, r)
}

func (f *fakeQB) engine() *Engine { return NewEngine(f.srv.URL, "admin", "pw", 5) }

func (f *fakeQB) client() *Client { return NewClient(f.srv.URL, "admin", "pw", 5*time.Second) }

func (f *fakeQB) callsTo(path string) []qbCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []qbCall
	for _, c := range f.calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeQB) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func writeJSON(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

func okEmpty(w http.ResponseWriter, _ *http.Request) {}

var bg = context.Background()

// ---------------------------------------------------------------------------------------------------------------
// UnavailableError / transportError
// ---------------------------------------------------------------------------------------------------------------

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestCov_UnavailableErrorAccessors(t *testing.T) {
	bare := &UnavailableError{Msg: "down"}
	if bare.Error() != "down" || bare.Summary() != "down" || !bare.EngineUnavailable() || bare.Unwrap() != nil {
		t.Fatalf("bare error accessors wrong: %q %q", bare.Error(), bare.Summary())
	}
	inner := errors.New("refused")
	wrapped := &UnavailableError{Msg: "down", Err: inner}
	if wrapped.Error() != "down (refused)" || wrapped.Summary() != "down" || !errors.Is(wrapped, inner) {
		t.Fatalf("wrapped error accessors wrong: %q", wrapped.Error())
	}
}

func TestCov_TransportErrorClassification(t *testing.T) {
	c := NewClient("http://qb.invalid:8080/", "u", "p", time.Second)
	if c.baseURL != "http://qb.invalid:8080" {
		t.Fatalf("trailing slash not trimmed: %q", c.baseURL)
	}
	if c.transportError(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	cancelled := context.Canceled
	if got := c.transportError(cancelled); got != cancelled {
		t.Fatalf("context.Canceled must pass through unchanged, got %v", got)
	}
	var ue *UnavailableError
	if got := c.transportError(timeoutErr{}); !errors.As(got, &ue) || !strings.Contains(ue.Msg, "did not respond at http://qb.invalid:8080 in time") {
		t.Fatalf("timeout classification wrong: %v", got)
	}
	if got := c.transportError(errors.New("connection refused")); !errors.As(got, &ue) || !strings.Contains(ue.Msg, "not reachable") || !job.IsEngineUnavailable(got) {
		t.Fatalf("refused classification wrong: %v", got)
	}
}

func TestCov_DoRequestInvalidURL(t *testing.T) {
	c := NewClient("http://bad\x7fhost", "u", "p", time.Second)
	c.authenticated = true
	if _, err := c.doRequest(bg, "GET", "/x", nil, ""); err == nil || job.IsEngineUnavailable(err) {
		t.Fatalf("request construction failure must be a plain error, got %v", err)
	}
	if _, err := c.GetVersion(bg); err == nil {
		t.Fatal("GetVersion must surface the request construction error")
	}
}

// ---------------------------------------------------------------------------------------------------------------
// doAuthenticatedRequest re-authentication paths
// ---------------------------------------------------------------------------------------------------------------

func TestCov_ReauthStillForbiddenAfterRetry(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/app/version": status(http.StatusForbidden, "")})
	_, err := f.client().GetVersion(bg)
	if err == nil || !strings.Contains(err.Error(), "authentication failed even after retry (status: 403)") {
		t.Fatalf("expected retry failure, got %v", err)
	}
	if n := len(f.callsTo("/api/v2/app/version")); n != 2 {
		t.Fatalf("expected exactly one retry (2 calls), got %d", n)
	}
}

func TestCov_ReauthLoginRejected(t *testing.T) {
	var logins int
	var mu sync.Mutex
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/auth/login": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			logins++
			n := logins
			mu.Unlock()
			if n == 1 {
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid", Path: "/"})
				_, _ = w.Write([]byte("Ok."))
				return
			}
			w.WriteHeader(http.StatusForbidden)
		},
		"/api/v2/torrents/stop": status(http.StatusUnauthorized, ""),
	})
	err := f.client().StopTorrents(bg, []string{"h"})
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected credential rejection on re-login, got %v", err)
	}
}

func TestCov_ReauthRetryReplaysBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	first := true
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/torrents/start": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			bodies = append(bodies, r.PostForm.Get("hashes"))
			if first {
				first = false
				w.WriteHeader(http.StatusForbidden)
			}
		},
	})
	if err := f.client().StartTorrents(bg, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bodies, []string{"a|b", "a|b"}) {
		t.Fatalf("retried request must resend the same body, got %v", bodies)
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Engine torrent control (Start/Pause/Resume/Cancel and the ITorrentEngine wrappers)
// ---------------------------------------------------------------------------------------------------------------

func TestCov_EngineControlOperations(t *testing.T) {
	j := &job.Job{EngineID: "abc"}
	cases := []struct {
		name       string
		run        func(e *Engine) error
		path       string
		wantForm   url.Values
		failSubstr string
	}{
		{"Start", func(e *Engine) error {
			id, err := e.Start(bg, j, "C:/dl")
			if err == nil && id != "abc" {
				t.Errorf("Start returned id %q", id)
			}
			return err
		}, "/api/v2/torrents/start", url.Values{"hashes": {"abc"}}, "failed to start torrents, status: 500"},
		{"Pause", func(e *Engine) error { return e.Pause(bg, j) }, "/api/v2/torrents/stop", url.Values{"hashes": {"abc"}}, "failed to stop torrents, status: 500"},
		{"Resume", func(e *Engine) error { return e.Resume(bg, j) }, "/api/v2/torrents/start", url.Values{"hashes": {"abc"}}, "failed to start torrents, status: 500"},
		{"Cancel keeps files", func(e *Engine) error { return e.Cancel(bg, j) }, "/api/v2/torrents/delete", url.Values{"hashes": {"abc"}, "deleteFiles": {"false"}}, "failed to delete torrents, status: 500"},
		{"StartDownload", func(e *Engine) error { return e.StartDownload(bg, "h1") }, "/api/v2/torrents/start", url.Values{"hashes": {"h1"}}, "status: 500"},
		{"StopDownload", func(e *Engine) error { return e.StopDownload(bg, "h1") }, "/api/v2/torrents/stop", url.Values{"hashes": {"h1"}}, "status: 500"},
		{"RemoveTorrent with files", func(e *Engine) error { return e.RemoveTorrent(bg, "h1", true) }, "/api/v2/torrents/delete", url.Values{"hashes": {"h1"}, "deleteFiles": {"true"}}, "status: 500"},
		{"SetUploadLimit", func(e *Engine) error { return e.SetUploadLimit(bg, j, 2048) }, "/api/v2/torrents/setUploadLimit", url.Values{"hashes": {"abc"}, "limit": {"2048"}}, "/api/v2/torrents/setUploadLimit failed with status: 500"},
		{"AddTrackers", func(e *Engine) error { return e.AddTrackers(bg, j, []string{"udp://a:1", "http://b/announce"}) }, "/api/v2/torrents/addTrackers", url.Values{"hash": {"abc"}, "urls": {"udp://a:1\nhttp://b/announce"}}, "failed with status: 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeQB(t, map[string]http.HandlerFunc{tc.path: okEmpty})
			if err := tc.run(f.engine()); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			calls := f.callsTo(tc.path)
			if len(calls) != 1 || calls[0].Method != http.MethodPost || !reflect.DeepEqual(calls[0].Form, tc.wantForm) {
				t.Fatalf("calls to %s = %+v, want form %v", tc.path, calls, tc.wantForm)
			}

			failing := newFakeQB(t, map[string]http.HandlerFunc{tc.path: status(http.StatusInternalServerError, "")})
			if err := tc.run(failing.engine()); err == nil || !strings.Contains(err.Error(), tc.failSubstr) {
				t.Fatalf("expected error containing %q, got %v", tc.failSubstr, err)
			}
		})
	}
}

func TestCov_EngineMissingHashGuards(t *testing.T) {
	f := newFakeQB(t, nil)
	e := f.engine()
	empty := &job.Job{}
	if _, err := e.Start(bg, empty, ""); err == nil || !strings.Contains(err.Error(), "requires an existing info hash") {
		t.Fatalf("Start without hash: %v", err)
	}
	for name, fn := range map[string]func() error{
		"Pause":  func() error { return e.Pause(bg, empty) },
		"Resume": func() error { return e.Resume(bg, empty) },
		"Cancel": func() error { return e.Cancel(bg, empty) },
	} {
		if err := fn(); err != nil {
			t.Fatalf("%s without hash must be a no-op, got %v", name, err)
		}
	}
	missing := "missing persisted torrent hash"
	for name, fn := range map[string]func() error{
		"SetDownloadLimit": func() error { return e.SetDownloadLimit(bg, empty, 1) },
		"SetUploadLimit":   func() error { return e.SetUploadLimit(bg, empty, 1) },
		"AddTrackers":      func() error { return e.AddTrackers(bg, empty, []string{"x"}) },
		"GetTrackers":      func() error { _, err := e.GetTrackers(bg, empty); return err },
		"GetTorrentPrivacy": func() error {
			_, err := e.GetTorrentPrivacy(bg, empty)
			return err
		},
	} {
		if err := fn(); err == nil || err.Error() != missing {
			t.Fatalf("%s: expected %q, got %v", name, missing, err)
		}
	}
	if _, err := e.Status(bg, empty); err == nil || err.Error() != "missing info hash" {
		t.Fatalf("Status without hash: %v", err)
	}
	if n := f.callCount(); n != 0 {
		t.Fatalf("guards must not contact qBittorrent, got %d calls", n)
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Status / info readers
// ---------------------------------------------------------------------------------------------------------------

var sampleInfo = qbTorrentInfo{
	Hash: "ABCDEF", Name: "Movie", Size: 100, TotalSize: 200, Progress: 0.5, DLSpeed: 10, UPSpeed: 3,
	NumSeeds: 4, NumLeechs: 5, Uploaded: 7, Ratio: 0.25, ETA: 8640000, State: "downloading",
	CompletedSize: 50, DLLimit: 1000, UPLimit: 500, Category: " godownloader ", Tags: "job_1, other ,,",
}

func TestCov_StatusWithAndWithoutProperties(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/torrents/info":       writeJSON([]qbTorrentInfo{sampleInfo}),
		"/api/v2/torrents/properties": writeJSON(qbTorrentProperties{IsPrivate: true, SeedingTime: 42}),
	})
	st, err := f.engine().Status(bg, &job.Job{EngineID: "abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	if st.RawState != "downloading" || st.Status != mapQBState("downloading") || st.FileName != "Movie" ||
		st.TotalBytes != 100 || st.CompletedBytes != 50 || st.UploadSpeed != 3 || st.Seeders != 4 || st.Leechers != 5 {
		t.Fatalf("status mapping wrong: %+v", st)
	}
	if st.SeedingTimeSeconds != 42 || st.TorrentPrivate == nil || !*st.TorrentPrivate {
		t.Fatalf("properties not applied: %+v", st)
	}
	if got := f.callsTo("/api/v2/torrents/info"); len(got) != 1 || got[0].Query.Get("hashes") != "abcdef" {
		t.Fatalf("info query wrong: %+v", got)
	}

	noProps := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/torrents/info":       writeJSON([]qbTorrentInfo{sampleInfo}),
		"/api/v2/torrents/properties": status(http.StatusInternalServerError, ""),
	})
	st, err = noProps.engine().Status(bg, &job.Job{EngineID: "abcdef"})
	if err != nil {
		t.Fatalf("properties failure must not fail Status: %v", err)
	}
	if st.TorrentPrivate != nil || st.SeedingTimeSeconds != 0 {
		t.Fatalf("properties must be left unset on failure: %+v", st)
	}

	gone := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{})})
	if _, err := gone.engine().Status(bg, &job.Job{EngineID: "x"}); !errors.Is(err, ErrTorrentNotFound) {
		t.Fatalf("expected ErrTorrentNotFound, got %v", err)
	}
}

func TestCov_InfoReaders(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{sampleInfo})})
	e := f.engine()
	j := &job.Job{EngineID: "abcdef"}

	if raw, err := e.GetRawState(bg, "abcdef"); err != nil || raw != "downloading" {
		t.Fatalf("GetRawState = %q, %v", raw, err)
	}
	if v, err := e.GetDownloadLimit(bg, j); err != nil || v != 1000 {
		t.Fatalf("GetDownloadLimit = %d, %v", v, err)
	}
	if v, err := e.GetUploadLimit(bg, j); err != nil || v != 500 {
		t.Fatalf("GetUploadLimit = %d, %v", v, err)
	}
	info, err := e.GetTorrentInfo(bg, "abcdef")
	if err != nil {
		t.Fatal(err)
	}
	want := &job.TorrentInfo{Name: "Movie", InfoHash: "ABCDEF", TotalSize: 200, Seeders: 4, Leechers: 5, Uploaded: 7, UploadSpeed: 3, Ratio: 0.25}
	if !reflect.DeepEqual(info, want) {
		t.Fatalf("GetTorrentInfo = %+v, want %+v", info, want)
	}

	broken := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": status(http.StatusBadGateway, "")})
	be := broken.engine()
	if _, err := be.GetRawState(bg, "x"); err == nil || !strings.Contains(err.Error(), "failed to get torrent info, status: 502") {
		t.Fatalf("GetRawState error: %v", err)
	}
	if _, err := be.GetDownloadLimit(bg, j); err == nil {
		t.Fatal("GetDownloadLimit must fail")
	}
	if _, err := be.GetUploadLimit(bg, j); err == nil {
		t.Fatal("GetUploadLimit must fail")
	}
	if _, err := be.GetTorrentInfo(bg, "x"); err == nil {
		t.Fatal("GetTorrentInfo must fail")
	}

	malformed := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": status(http.StatusOK, "{not json")})
	if _, err := malformed.engine().GetRawState(bg, "x"); err == nil {
		t.Fatal("malformed info JSON must fail")
	}
}

func TestCov_ClientGetTorrentInfoWithoutHashListsAll(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{sampleInfo})})
	if _, err := f.client().GetTorrentInfo(bg, ""); err != nil {
		t.Fatal(err)
	}
	if c := f.callsTo("/api/v2/torrents/info"); len(c) != 1 || len(c[0].Query) != 0 {
		t.Fatalf("empty hash must query without filters: %+v", c)
	}
}

func TestCov_GetTrackersFiltersPseudoEntries(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/trackers": writeJSON([]qbTracker{
		{URL: "** [DHT] **", Status: 2},
		{URL: "** [PeX] **", Status: 2},
		{URL: "udp://tracker.example:1337/announce", Status: 2, Msg: "ok"},
		{URL: "https://t.example/announce", Status: 4, Msg: "down"},
		{URL: "wss://w.example", Status: 1},
		{URL: "httpish-no-scheme", Status: 0},
	})})
	got, err := f.engine().GetTrackers(bg, &job.Job{EngineID: "h"})
	if err != nil {
		t.Fatal(err)
	}
	want := []networkpolicy.Tracker{
		{URL: "udp://tracker.example:1337/announce", Status: 2, Msg: "ok"},
		{URL: "https://t.example/announce", Status: 4, Msg: "down"},
		{URL: "wss://w.example", Status: 1},
		{URL: "httpish-no-scheme", Status: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("trackers = %+v, want %+v", got, want)
	}
	if c := f.callsTo("/api/v2/torrents/trackers"); len(c) != 1 || c[0].Query.Get("hash") != "h" {
		t.Fatalf("trackers query wrong: %+v", c)
	}

	for name, h := range map[string]http.HandlerFunc{
		"status":    status(http.StatusNotFound, ""),
		"malformed": status(http.StatusOK, "["),
	} {
		bad := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/trackers": h})
		if _, err := bad.engine().GetTrackers(bg, &job.Job{EngineID: "h"}); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

func TestCov_GetTorrentPrivacy(t *testing.T) {
	for _, private := range []bool{true, false} {
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/properties": writeJSON(qbTorrentProperties{IsPrivate: private})})
		got, err := f.engine().GetTorrentPrivacy(bg, &job.Job{EngineID: "h"})
		if err != nil || got != private {
			t.Fatalf("privacy = %v, %v; want %v", got, err, private)
		}
	}
	for name, h := range map[string]http.HandlerFunc{
		"status":    status(http.StatusConflict, ""),
		"malformed": status(http.StatusOK, "nope"),
	} {
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/properties": h})
		if _, err := f.engine().GetTorrentPrivacy(bg, &job.Job{EngineID: "h"}); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Ownership / adoption
// ---------------------------------------------------------------------------------------------------------------

func TestCov_GetTorrentOwnership(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{sampleInfo})})
	e := f.engine()

	if own, err := e.GetTorrentOwnership(bg, ""); own != nil || err != nil {
		t.Fatalf("empty hash must be nil,nil: %+v %v", own, err)
	}
	if f.callCount() != 0 {
		t.Fatal("empty hash must not query qBittorrent")
	}
	own, err := e.GetTorrentOwnership(bg, "ABCDEF")
	if err != nil {
		t.Fatal(err)
	}
	want := &job.TorrentOwnership{Hash: "abcdef", Category: "godownloader", Tags: []string{"job_1", "other"}}
	if !reflect.DeepEqual(own, want) {
		t.Fatalf("ownership = %+v, want %+v", own, want)
	}

	gone := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{})})
	if own, err := gone.engine().GetTorrentOwnership(bg, "x"); own != nil || err != nil {
		t.Fatalf("missing torrent must be nil,nil: %+v %v", own, err)
	}

	broken := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": status(http.StatusInternalServerError, "")})
	if _, err := broken.engine().GetTorrentOwnership(bg, "x"); err == nil {
		t.Fatal("server error must surface")
	}
}

func TestCov_ListTorrentOwnership(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{
		{Hash: "AA", Category: "godownloader", Tags: "job_1, x"},
		{Hash: "bb", Category: "", Tags: "y"},
	})})
	got, err := f.engine().ListTorrentOwnership(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []job.TorrentOwnership{
		{Hash: "aa", Category: "godownloader", Tags: []string{"job_1", "x"}},
		{Hash: "bb", Category: "", Tags: []string{"y"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ownership list = %#v, want %#v", got, want)
	}
	if c := f.callsTo("/api/v2/torrents/info"); len(c) != 1 || len(c[0].Query) != 0 {
		t.Fatalf("list must not filter by category: %+v", c)
	}

	for name, h := range map[string]http.HandlerFunc{
		"status":    status(http.StatusServiceUnavailable, ""),
		"malformed": status(http.StatusOK, "{"),
	} {
		bad := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": h})
		if _, err := bad.engine().ListTorrentOwnership(bg); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

func TestCov_ClientGetTorrentsByCategory(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{{Hash: "a"}})})
	got, err := f.client().GetTorrents(bg, "my cat")
	if err != nil || len(got) != 1 || got[0].Hash != "a" {
		t.Fatalf("GetTorrents = %+v, %v", got, err)
	}
	if c := f.callsTo("/api/v2/torrents/info"); c[0].Query.Get("category") != "my cat" {
		t.Fatalf("category filter missing: %+v", c)
	}
}

func TestCov_AdoptTorrent(t *testing.T) {
	type tc struct {
		name        string
		info        qbTorrentInfo
		jobID       string
		failPath    string
		wantErr     string
		wantPaths   []string
		wantRemoved string
	}
	cases := []tc{
		{name: "foreign category, stale tags", info: qbTorrentInfo{Hash: "h", Category: "movies", Tags: "job_old, keep, job_new"}, jobID: "job_new",
			wantPaths: []string{"/api/v2/torrents/info", "/api/v2/torrents/setCategory", "/api/v2/torrents/addTags", "/api/v2/torrents/removeTags"}, wantRemoved: "job_old"},
		{name: "already owned, nothing stale", info: qbTorrentInfo{Hash: "h", Category: " godownloader ", Tags: "job_new"}, jobID: "job_new",
			wantPaths: []string{"/api/v2/torrents/info", "/api/v2/torrents/addTags"}},
		{name: "no job id", info: qbTorrentInfo{Hash: "h", Category: "godownloader", Tags: ""}, jobID: "",
			wantPaths: []string{"/api/v2/torrents/info"}},
		{name: "setCategory fails", info: qbTorrentInfo{Hash: "h", Category: "x"}, jobID: "job_1", failPath: "/api/v2/torrents/setCategory", wantErr: "failed to set category during adoption"},
		{name: "addTags fails", info: qbTorrentInfo{Hash: "h", Category: "godownloader"}, jobID: "job_1", failPath: "/api/v2/torrents/addTags", wantErr: "failed to tag adopted torrent"},
		{name: "removeTags fails", info: qbTorrentInfo{Hash: "h", Category: "godownloader", Tags: "job_old"}, jobID: "job_1", failPath: "/api/v2/torrents/removeTags", wantErr: "failed to cleanup stale job tags during adoption"},
		{name: "info fails", jobID: "job_1", failPath: "/api/v2/torrents/info", wantErr: "failed to query torrent state during adoption"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			routes := map[string]http.HandlerFunc{
				"/api/v2/torrents/info":        writeJSON([]qbTorrentInfo{c.info}),
				"/api/v2/torrents/setCategory": okEmpty,
				"/api/v2/torrents/addTags":     okEmpty,
				"/api/v2/torrents/removeTags":  okEmpty,
			}
			if c.failPath != "" {
				routes[c.failPath] = status(http.StatusInternalServerError, "boom")
			}
			f := newFakeQB(t, routes)
			err := f.engine().AdoptTorrent(bg, "h", c.jobID)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("expected %q, got %v", c.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			var paths []string
			for _, call := range f.calls {
				paths = append(paths, call.Path)
			}
			f.mu.Unlock()
			if !reflect.DeepEqual(paths, c.wantPaths) {
				t.Fatalf("paths = %v, want %v", paths, c.wantPaths)
			}
			if sc := f.callsTo("/api/v2/torrents/setCategory"); len(sc) == 1 && (sc[0].Form.Get("category") != CategoryName || sc[0].Form.Get("hashes") != "h") {
				t.Fatalf("setCategory form wrong: %v", sc[0].Form)
			}
			if at := f.callsTo("/api/v2/torrents/addTags"); len(at) == 1 && at[0].Form.Get("tags") != c.jobID {
				t.Fatalf("addTags form wrong: %v", at[0].Form)
			}
			if rt := f.callsTo("/api/v2/torrents/removeTags"); len(rt) == 1 && rt[0].Form.Get("tags") != c.wantRemoved {
				t.Fatalf("removeTags = %q, want %q", rt[0].Form.Get("tags"), c.wantRemoved)
			}
		})
	}
	f := newFakeQB(t, nil)
	if err := f.engine().AdoptTorrent(bg, "", "job"); err == nil || !strings.Contains(err.Error(), "info hash is required") {
		t.Fatalf("empty hash: %v", err)
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Preferences: managed proxy and discovery diagnostics
// ---------------------------------------------------------------------------------------------------------------

// prefsServer stores what setPreferences receives and echoes it back from /preferences, optionally mutated.
func prefsServer(t *testing.T, mutate func(*qbPreferences)) (*fakeQB, *qbPreferences) {
	var mu sync.Mutex
	stored := &qbPreferences{}
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/app/setPreferences": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if err := json.Unmarshal([]byte(r.PostForm.Get("json")), stored); err != nil {
				w.WriteHeader(http.StatusBadRequest)
			}
		},
		"/api/v2/app/preferences": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			out := *stored
			mu.Unlock()
			if mutate != nil {
				mutate(&out)
			}
			_ = json.NewEncoder(w).Encode(out)
		},
	})
	return f, stored
}

func TestCov_ApplyManagedProxy(t *testing.T) {
	custom := func(proto networkpolicy.ProxyProtocol, user, pass string) *networkpolicy.RuntimePolicy {
		return &networkpolicy.RuntimePolicy{
			Policy:        networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: proto, Host: "10.0.0.1", Port: 1080, Username: user}},
			ProxyPassword: pass,
		}
	}
	cases := []struct {
		name     string
		runtime  *networkpolicy.RuntimePolicy
		wantType int
		wantAuth bool
	}{
		{"disabled", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}}, 0, false},
		{"http no auth", custom(networkpolicy.ProxyProtocolHTTP, "", ""), 1, false},
		{"http with password", custom(networkpolicy.ProxyProtocolHTTP, "u", "secret"), 3, true},
		{"socks5 no auth", custom(networkpolicy.ProxyProtocolSOCKS5, "", ""), 2, false},
		{"socks5 username only", custom(networkpolicy.ProxyProtocolSOCKS5, "u", ""), 2, true},
		{"socks5 with password", custom(networkpolicy.ProxyProtocolSOCKS5, "", "secret"), 4, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, stored := prefsServer(t, nil)
			if err := f.engine().ApplyManagedProxy(bg, c.runtime); err != nil {
				t.Fatal(err)
			}
			if stored.ProxyType != c.wantType || stored.ProxyAuthEnabled != c.wantAuth {
				t.Fatalf("stored prefs = %+v, want type %d auth %v", stored, c.wantType, c.wantAuth)
			}
			if c.wantType != 0 {
				if stored.ProxyIP != "10.0.0.1" || stored.ProxyPort != 1080 || !stored.ProxyBittorrent || !stored.ProxyPeerConnections || !stored.ProxyHostnameLookup {
					t.Fatalf("custom proxy prefs incomplete: %+v", stored)
				}
				if stored.ProxyPassword != c.runtime.ProxyPassword {
					t.Fatalf("password not forwarded")
				}
			}
		})
	}

	errCases := []struct {
		name    string
		runtime *networkpolicy.RuntimePolicy
		routes  map[string]http.HandlerFunc
		mutate  func(*qbPreferences)
		wantErr string
	}{
		{name: "nil runtime", runtime: nil, wantErr: "managed proxy policy is required"},
		{name: "https unsupported", runtime: custom(networkpolicy.ProxyProtocolHTTPS, "", ""), wantErr: "supports only HTTP and SOCKS5"},
		{name: "system mode unsupported", runtime: &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem}}}, wantErr: "system proxy mode is unsupported"},
		{name: "verification mismatch", runtime: custom(networkpolicy.ProxyProtocolHTTP, "", ""), mutate: func(p *qbPreferences) { p.ProxyPort = 9999 }, wantErr: "proxy verification failed"},
		{name: "set fails", runtime: custom(networkpolicy.ProxyProtocolHTTP, "", ""), routes: map[string]http.HandlerFunc{"/api/v2/app/setPreferences": status(http.StatusBadRequest, "bad prefs")}, wantErr: "/api/v2/app/setPreferences failed with status 400: bad prefs"},
		{name: "readback fails", runtime: custom(networkpolicy.ProxyProtocolHTTP, "", ""), routes: map[string]http.HandlerFunc{"/api/v2/app/preferences": status(http.StatusInternalServerError, "")}, wantErr: "failed to get preferences, status: 500"},
	}
	for _, c := range errCases {
		t.Run(c.name, func(t *testing.T) {
			f, _ := prefsServer(t, c.mutate)
			for k, v := range c.routes {
				f.routes[k] = v
			}
			err := f.engine().ApplyManagedProxy(bg, c.runtime)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("expected %q, got %v", c.wantErr, err)
			}
			if c.runtime != nil && c.runtime.ProxyPassword != "" && strings.Contains(err.Error(), c.runtime.ProxyPassword) {
				t.Fatal("password leaked into error")
			}
		})
	}
}

func TestCov_GetDiscoveryDiagnostics(t *testing.T) {
	cases := []struct {
		prefs qbPreferences
		want  DiscoveryDiagnostics
	}{
		{qbPreferences{DHT: true, PEX: false, LSD: true, NetworkInterface: "eth0"}, DiscoveryDiagnostics{DHTEnabled: true, LSDEnabled: true, NetworkInterface: "eth0", ProxyMode: "disabled"}},
		{qbPreferences{PEX: true, ProxyType: 2}, DiscoveryDiagnostics{PEXEnabled: true, ProxyMode: "custom"}},
	}
	for _, c := range cases {
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/app/preferences": writeJSON(c.prefs)})
		got, err := f.engine().GetDiscoveryDiagnostics(bg)
		if err != nil || !reflect.DeepEqual(*got, c.want) {
			t.Fatalf("diagnostics = %+v, %v; want %+v", got, err, c.want)
		}
	}
	for name, h := range map[string]http.HandlerFunc{
		"status":    status(http.StatusServiceUnavailable, ""),
		"malformed": status(http.StatusOK, "<html>"),
	} {
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/app/preferences": h})
		if _, err := f.engine().GetDiscoveryDiagnostics(bg); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

func TestCov_HealthCheckDelegatesToCompatibility(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/app/version":       status(http.StatusOK, "v5.0.2"),
		"/api/v2/app/webapiVersion": status(http.StatusOK, "2.11.2"),
		"/api/v2/torrents/info":     writeJSON([]qbTorrentInfo{}),
	})
	if err := f.engine().HealthCheck(bg); err != nil {
		t.Fatal(err)
	}
	old := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/app/version": status(http.StatusOK, "v4.6.0")})
	if err := old.engine().HealthCheck(bg); err == nil || !strings.Contains(err.Error(), "version must be >= 5.0") {
		t.Fatalf("old version must fail: %v", err)
	}
}

func TestCov_VersionEndpointsNon200(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/app/version":       status(http.StatusInternalServerError, ""),
		"/api/v2/app/webapiVersion": status(http.StatusInternalServerError, ""),
	})
	c := f.client()
	if _, err := c.GetVersion(bg); err == nil || err.Error() != "unexpected status code: 500" {
		t.Fatalf("GetVersion: %v", err)
	}
	if _, err := c.GetAPIVersion(bg); err == nil || err.Error() != "unexpected status code: 500" {
		t.Fatalf("GetAPIVersion: %v", err)
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Client form endpoints and adds
// ---------------------------------------------------------------------------------------------------------------

func TestCov_ClientFormEndpoints(t *testing.T) {
	cases := []struct {
		name string
		run  func(c *Client) error
		path string
		want url.Values
	}{
		{"AddTags", func(c *Client) error { return c.AddTags(bg, []string{"a", "b"}, []string{"t1", "t2"}) }, "/api/v2/torrents/addTags", url.Values{"hashes": {"a|b"}, "tags": {"t1,t2"}}},
		{"RemoveTags", func(c *Client) error { return c.RemoveTags(bg, []string{"a"}, []string{"t1"}) }, "/api/v2/torrents/removeTags", url.Values{"hashes": {"a"}, "tags": {"t1"}}},
		{"SetCategory", func(c *Client) error { return c.SetCategory(bg, []string{"a", "b"}, "cat") }, "/api/v2/torrents/setCategory", url.Values{"hashes": {"a|b"}, "category": {"cat"}}},
		{"SetUploadLimit", func(c *Client) error { return c.SetUploadLimit(bg, "a", -1) }, "/api/v2/torrents/setUploadLimit", url.Values{"hashes": {"a"}, "limit": {"-1"}}},
		{"CreateCategory with path", func(c *Client) error { return c.CreateCategory(bg, "cat", "D:/x") }, "/api/v2/torrents/createCategory", url.Values{"category": {"cat"}, "savePath": {"D:/x"}}},
		{"CreateCategory without path", func(c *Client) error { return c.CreateCategory(bg, "cat", "") }, "/api/v2/torrents/createCategory", url.Values{"category": {"cat"}}},
		{"SetPreferences", func(c *Client) error { return c.SetPreferences(bg, qbPreferences{DHT: true}) }, "/api/v2/app/setPreferences", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeQB(t, map[string]http.HandlerFunc{tc.path: okEmpty})
			if err := tc.run(f.client()); err != nil {
				t.Fatal(err)
			}
			calls := f.callsTo(tc.path)
			if len(calls) != 1 {
				t.Fatalf("expected 1 call to %s, got %d", tc.path, len(calls))
			}
			if tc.want != nil && !reflect.DeepEqual(calls[0].Form, tc.want) {
				t.Fatalf("form = %v, want %v", calls[0].Form, tc.want)
			}
			if tc.want == nil {
				var p qbPreferences
				if err := json.Unmarshal([]byte(calls[0].Form.Get("json")), &p); err != nil || !p.DHT {
					t.Fatalf("preferences json = %q (%v)", calls[0].Form.Get("json"), err)
				}
			}
		})
	}
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/createCategory": status(http.StatusConflict, "")})
	if err := f.client().CreateCategory(bg, "cat", ""); err == nil || err.Error() != "failed to create category, status: 409" {
		t.Fatalf("CreateCategory conflict: %v", err)
	}
	f = newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/addTags": status(http.StatusBadRequest, "  ")})
	if err := f.client().AddTags(bg, []string{"a"}, []string{"t"}); err == nil || err.Error() != "/api/v2/torrents/addTags failed with status: 400" {
		t.Fatalf("empty-body postForm error: %v", err)
	}
}

func TestCov_ClientAddMagnetFields(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/add": okEmpty})
	c := f.client()
	if err := c.AddMagnet(bg, "magnet:?xt=urn:btih:abc", "D:/dl", "", nil, true); err != nil {
		t.Fatal(err)
	}
	if err := c.AddMagnet(bg, "magnet:?xt=urn:btih:abc", "D:/dl", "cat", []string{"a", "b"}, false); err != nil {
		t.Fatal(err)
	}
	calls := f.callsTo("/api/v2/torrents/add")
	want0 := url.Values{"urls": {"magnet:?xt=urn:btih:abc"}, "savepath": {"D:/dl"}, "stopped": {"true"}}
	want1 := url.Values{"urls": {"magnet:?xt=urn:btih:abc"}, "savepath": {"D:/dl"}, "category": {"cat"}, "tags": {"a,b"}, "stopped": {"false"}, "stop_condition": {"MetadataReceived"}}
	if len(calls) != 2 || !reflect.DeepEqual(calls[0].Form, want0) || !reflect.DeepEqual(calls[1].Form, want1) {
		t.Fatalf("add forms = %+v", calls)
	}
}

func TestCov_ClientAddTorrentFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.torrent")
	if err := os.WriteFile(path, []byte("d4:infod4:name1:xee"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/add": okEmpty})
	if err := f.client().AddTorrentFile(bg, path, "D:/dl", "cat", []string{"job_1"}, true); err != nil {
		t.Fatal(err)
	}
	calls := f.callsTo("/api/v2/torrents/add")
	want := url.Values{"savepath": {"D:/dl"}, "category": {"cat"}, "tags": {"job_1"}, "stopped": {"true"}}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0].Form, want) {
		t.Fatalf("multipart fields = %+v, want %v", calls, want)
	}

	plain := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/add": okEmpty})
	if err := plain.client().AddTorrentFile(bg, path, "D:/dl", "", nil, false); err != nil {
		t.Fatal(err)
	}
	if got := plain.callsTo("/api/v2/torrents/add")[0].Form; !reflect.DeepEqual(got, url.Values{"savepath": {"D:/dl"}}) {
		t.Fatalf("optional fields must be omitted: %v", got)
	}

	if err := f.client().AddTorrentFile(bg, filepath.Join(dir, "missing.torrent"), "D:/dl", "", nil, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}

	rejected := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/add": status(http.StatusUnsupportedMediaType, " Torrent file is not valid. ")})
	err := rejected.client().AddTorrentFile(bg, path, "D:/dl", "", nil, false)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Operation != "AddTorrentFile" || apiErr.StatusCode != 415 || apiErr.Detail != "Torrent file is not valid." {
		t.Fatalf("expected APIError, got %#v", err)
	}

	down := NewClient("http://bad\x7fhost", "u", "p", time.Second)
	down.authenticated = true
	if err := down.AddTorrentFile(bg, path, "D:/dl", "", nil, false); err == nil {
		t.Fatal("request failure must surface")
	}
}

func TestCov_ClientReadersErrorPaths(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		handler http.HandlerFunc
		run     func(c *Client) error
		wantErr string
	}{
		{"files status", "/api/v2/torrents/files", status(http.StatusNotFound, ""), func(c *Client) error { _, err := c.GetTorrentFiles(bg, "h"); return err }, "failed to get torrent files, status: 404"},
		{"files malformed", "/api/v2/torrents/files", status(http.StatusOK, "{"), func(c *Client) error { _, err := c.GetTorrentFiles(bg, "h"); return err }, ""},
		{"properties status", "/api/v2/torrents/properties", status(http.StatusNotFound, ""), func(c *Client) error { _, err := c.GetTorrentProperties(bg, "h"); return err }, "failed to get torrent properties, status: 404"},
		{"trackers status", "/api/v2/torrents/trackers", status(http.StatusNotFound, ""), func(c *Client) error { _, err := c.GetTrackers(bg, "h"); return err }, "failed to get torrent trackers, status: 404"},
		{"torrents status", "/api/v2/torrents/info", status(http.StatusNotFound, ""), func(c *Client) error { _, err := c.GetTorrents(bg, ""); return err }, "failed to get torrents, status: 404"},
		{"filePrio status", "/api/v2/torrents/filePrio", status(http.StatusBadRequest, ""), func(c *Client) error { return c.SetFilePriority(bg, "h", []int{1}, 0) }, "failed to set file priority, status: 400"},
		{"add magnet status", "/api/v2/torrents/add", status(http.StatusConflict, "Fails."), func(c *Client) error {
			return c.AddMagnet(bg, "magnet:?xt=urn:btih:abc", "D:/", "", nil, false)
		}, "AddMagnet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeQB(t, map[string]http.HandlerFunc{tc.path: tc.handler})
			err := tc.run(f.client())
			if err == nil || (tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	// Every authenticated reader surfaces a transport failure unchanged (as an engine-unavailable error).
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()
	dead := NewClient(deadURL, "u", "p", 2*time.Second)
	dead.authenticated = true
	readers := map[string]func() error{
		"GetAPIVersion":        func() error { _, err := dead.GetAPIVersion(bg); return err },
		"GetPreferences":       func() error { _, err := dead.GetPreferences(bg); return err },
		"GetTorrentInfo":       func() error { _, err := dead.GetTorrentInfo(bg, "h"); return err },
		"GetTorrents":          func() error { _, err := dead.GetTorrents(bg, ""); return err },
		"GetTorrentFiles":      func() error { _, err := dead.GetTorrentFiles(bg, "h"); return err },
		"GetTorrentProperties": func() error { _, err := dead.GetTorrentProperties(bg, "h"); return err },
		"GetTrackers":          func() error { _, err := dead.GetTrackers(bg, "h"); return err },
		"SetFilePriority":      func() error { return dead.SetFilePriority(bg, "h", []int{0}, 1) },
		"AddMagnet":            func() error { return dead.AddMagnet(bg, "m", "p", "", nil, false) },
		"StartTorrents":        func() error { return dead.StartTorrents(bg, []string{"h"}) },
		"StopTorrents":         func() error { return dead.StopTorrents(bg, []string{"h"}) },
		"DeleteTorrents":       func() error { return dead.DeleteTorrents(bg, []string{"h"}, false) },
		"CreateCategory":       func() error { return dead.CreateCategory(bg, "c", "") },
		"postForm":             func() error { return dead.SetCategory(bg, []string{"h"}, "c") },
	}
	for name, fn := range readers {
		if err := fn(); !job.IsEngineUnavailable(err) {
			t.Fatalf("%s: expected engine-unavailable error, got %v", name, err)
		}
	}
}

func TestCov_ReauthRetryTransportFailure(t *testing.T) {
	// First request returns 403; the server then goes away so the re-login fails at the transport level.
	var f *fakeQB
	f = newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/app/version": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		},
		"/api/v2/auth/login": func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			n := len(f.callsTo2("/api/v2/app/version"))
			f.mu.Unlock()
			if n == 0 {
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid", Path: "/"})
				_, _ = w.Write([]byte("Ok."))
				return
			}
			// Hijack and drop: the retry login sees a transport error.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijack unsupported")
				return
			}
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		},
	})
	_, err := f.client().GetVersion(bg)
	if !job.IsEngineUnavailable(err) {
		t.Fatalf("expected engine-unavailable error from failed re-login, got %v", err)
	}
}

// callsTo2 is callsTo for callers that already hold f.mu.
func (f *fakeQB) callsTo2(path string) []qbCall {
	var out []qbCall
	for _, c := range f.calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

// ---------------------------------------------------------------------------------------------------------------
// Engine add paths and visibility polling
// ---------------------------------------------------------------------------------------------------------------

func TestCov_EngineAddMagnetErrors(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/createCategory": okEmpty})
	if _, err := f.engine().AddMagnet(bg, "not-a-magnet", "D:/", "job_1"); err == nil || !strings.Contains(err.Error(), "failed to extract info hash from magnet") {
		t.Fatalf("bad magnet: %v", err)
	}
	if len(f.callsTo("/api/v2/torrents/add")) != 0 {
		t.Fatal("bad magnet must not be submitted")
	}

	rejected := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/torrents/createCategory": status(http.StatusConflict, ""), // existing category is ignored
		"/api/v2/torrents/add":            status(http.StatusBadRequest, "Fails."),
	})
	_, err := rejected.engine().AddMagnet(bg, "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", "D:/", "job_1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 || apiErr.Detail != "Fails." {
		t.Fatalf("expected APIError, got %v", err)
	}
}

func TestCov_EngineAddTorrentFileErrors(t *testing.T) {
	dir := t.TempDir()
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/createCategory": okEmpty})
	bad := filepath.Join(dir, "bad.torrent")
	if err := os.WriteFile(bad, []byte("not bencode"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine().AddTorrentFile(bg, bad, "D:/", "job_1"); err == nil || !strings.Contains(err.Error(), "failed to extract torrent info hash from file") {
		t.Fatalf("bad torrent file: %v", err)
	}

	good, _ := makeTestTorrentFileV1(t, dir, "good", 1024)
	rejected := newFakeQB(t, map[string]http.HandlerFunc{
		"/api/v2/torrents/createCategory": okEmpty,
		"/api/v2/torrents/add":            status(http.StatusUnsupportedMediaType, "bad"),
	})
	var apiErr *APIError
	if _, err := rejected.engine().AddTorrentFile(bg, good, "D:/", "job_1"); !errors.As(err, &apiErr) || apiErr.StatusCode != 415 {
		t.Fatalf("expected APIError 415, got %v", err)
	}
}

func TestCov_WaitForTorrentVisible(t *testing.T) {
	t.Run("default timeout, visible at once", func(t *testing.T) {
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{{Hash: "ABC"}})})
		if err := f.engine().waitForTorrentVisible(bg, "abc", 0); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("already cancelled", func(t *testing.T) {
		f := newFakeQB(t, nil)
		ctx, cancel := context.WithCancel(bg)
		cancel()
		if err := f.engine().waitForTorrentVisible(ctx, "abc", time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if f.callCount() != 0 {
			t.Fatal("cancelled wait must not poll")
		}
	})
	t.Run("cancelled while polling", func(t *testing.T) {
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": func(w http.ResponseWriter, r *http.Request) {
			cancel() // the first poll cancels the caller; the wait must stop rather than run to its deadline
			w.WriteHeader(http.StatusInternalServerError)
		}})
		start := time.Now()
		err := f.engine().waitForTorrentVisible(ctx, "abc", time.Minute)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if time.Since(start) > 30*time.Second {
			t.Fatal("wait did not stop on cancellation")
		}
	})
	t.Run("wrong hash then timeout", func(t *testing.T) {
		f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/info": writeJSON([]qbTorrentInfo{{Hash: "other"}})})
		err := f.engine().waitForTorrentVisible(bg, "abc", time.Nanosecond)
		if err == nil || !strings.Contains(err.Error(), "visibility could not be confirmed") || !strings.Contains(err.Error(), "hash: abc") {
			t.Fatalf("expected visibility timeout, got %v", err)
		}
	})
}

func TestCov_GetFilesAndPrioritiesErrors(t *testing.T) {
	f := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/files": status(http.StatusInternalServerError, "")})
	if _, err := f.engine().GetFiles(bg, "h"); err == nil {
		t.Fatal("GetFiles must surface errors")
	}
	p := newFakeQB(t, map[string]http.HandlerFunc{"/api/v2/torrents/filePrio": status(http.StatusBadRequest, "")})
	err := p.engine().SetFilePriorities(bg, "h", []job.TorrentFileSelection{{Index: 0, Priority: "skip"}})
	if err == nil || !strings.Contains(err.Error(), "failed to set file priority") {
		t.Fatalf("SetFilePriorities error: %v", err)
	}
}

func TestCov_CapabilitiesAdvertiseTorrentFeatures(t *testing.T) {
	got := NewEngine("http://127.0.0.1", "u", "p", 1).Capabilities()
	want := networkpolicy.EngineCapabilities{
		Pause: true, Resume: true, Cancel: true, Retry: true,
		GlobalDownloadLimit: true, PerJobDownloadLimit: true, PerJobUploadLimit: true,
		FileSelection: true, Trackers: true, SeedingPolicy: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("capabilities = %+v, want %+v", got, want)
	}
}
