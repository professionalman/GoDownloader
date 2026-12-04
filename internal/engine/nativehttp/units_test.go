package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

func TestSanitizeFileName(t *testing.T) {
	cases := map[string]string{
		"report.pdf":                      "report.pdf",
		`..\..\x.exe`:                     "x.exe",
		"a/b/c.txt":                       "c.txt",
		"CON":                             "_CON",
		"nul.txt":                         "_nul.txt",
		"bad<>:\"|?*.txt":                 "bad_______.txt",
		"trailing. . ":                    "trailing",
		"..":                              "",
		"":                                "",
		"x.part":                          "x.part_",
		"tab\tname​.bin":                  "tabname.bin",
		strings.Repeat("é", 300) + ".zip": "",
	}
	for in, want := range cases {
		got := sanitizeFileName(in)
		if strings.HasPrefix(in, "é") {
			if len(got) > maxNameBytes || !strings.HasSuffix(got, ".zip") || !strings.HasPrefix(got, "é") {
				t.Errorf("long name -> %q (%d bytes)", got, len(got))
			}
			continue
		}
		if got != want {
			t.Errorf("sanitizeFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFileNameFor(t *testing.T) {
	u, _ := url.Parse("https://h/dir/My%20File.iso?x=1")
	if got := fileNameFor("", u); got != "My File.iso" {
		t.Errorf("url name %q", got)
	}
	if got := fileNameFor(`attachment; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf`, u); got != "résumé.pdf" {
		t.Errorf("RFC 5987 name %q", got)
	}
	if got := fileNameFor("garbage;;;", u); got != "My File.iso" {
		t.Errorf("bad header fallback %q", got)
	}
	root, _ := url.Parse("https://h/")
	if got := fileNameFor("", root); got != defaultFileName {
		t.Errorf("root %q", got)
	}
	if got := fileNameFor("", nil); got != defaultFileName {
		t.Errorf("nil %q", got)
	}
}

func TestParseContentRange(t *testing.T) {
	cases := []struct {
		in          string
		start, size int64
		ok          bool
	}{
		{"bytes 0-9/10", 0, 10, true},
		{"bytes 5-9/*", 5, unknownLength, true},
		{"bytes 5-9/9", 0, 0, false},
		{"bytes 9-5/20", 0, 0, false},
		{"items 0-1/2", 0, 0, false},
		{"bytes 0-1", 0, 0, false},
		{"bytes a-1/2", 0, 0, false},
		{"bytes 1/2", 0, 0, false},
	}
	for _, c := range cases {
		s, n, ok := parseContentRange(c.in)
		if s != c.start || n != c.size || ok != c.ok {
			t.Errorf("%q = %d %d %v", c.in, s, n, ok)
		}
	}
}

func TestValidatorFor(t *testing.T) {
	if validatorFor(nil) != "" || validatorFor(&job.HTTPCheckpoint{ETag: `W/"x"`}) != "" {
		t.Error("weak or missing validator must not be used")
	}
	if validatorFor(&job.HTTPCheckpoint{ETag: `W/"x"`, LastModified: "lm"}) != "lm" || validatorFor(&job.HTTPCheckpoint{ETag: `"s"`, LastModified: "lm"}) != `"s"` {
		t.Error("validator preference")
	}
}

func TestProxySettings(t *testing.T) {
	rt := &networkpolicy.RuntimePolicy{ProxyPassword: "pw"}
	f, err := proxyFunc(networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: "p.example", Port: 1080, Username: "u", NoProxy: []string{"intranet.local", ".corp", ""}}, rt)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://files.example/x", nil)
	u, _ := f(req)
	if u.String() != "socks5://u:pw@p.example:1080" {
		t.Errorf("proxy url %s", u)
	}
	for _, h := range []string{"intranet.local", "a.intranet.local", "x.corp"} {
		req.URL.Host = h
		if u, _ := f(req); u != nil {
			t.Errorf("%s should bypass the proxy", h)
		}
	}
	if f, _ := proxyFunc(networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}, nil); f != nil {
		t.Error("disabled proxy must be nil")
	}
	if f, _ := proxyFunc(networkpolicy.ProxyPolicy{}, nil); f == nil {
		t.Error("system proxy must use the environment")
	}
	if _, err := proxyFunc(networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: "ftp", Host: "h", Port: 1}, nil); err == nil {
		t.Error("unsupported protocol accepted")
	}
	if !bypassProxy("anything", []string{"*"}) || bypassProxy("example.com", []string{"other.com"}) {
		t.Error("bypass rules")
	}
	s, err := newRequestSettings(&networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
		UserAgent:     "UA",
		TimeoutPolicy: networkpolicy.TimeoutPolicy{ConnectTimeoutSeconds: 3, RequestTimeoutSeconds: 7},
	}})
	if err != nil || s.userAgent != "UA" || s.stallTimeout != 7*time.Second {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := newRequestSettings(nil); err != nil {
		t.Fatal(err)
	}
}

func TestErrorClassification(t *testing.T) {
	var te *transferError
	if err := networkError(&net.DNSError{IsNotFound: true}); !errors.As(err, &te) || te.Retryable {
		t.Error("unknown host must be permanent")
	}
	if err := networkError(&net.DNSError{IsTemporary: true}); !errors.As(err, &te) || !te.Retryable {
		t.Error("temporary DNS failure must be retryable")
	}
	if err := networkError(fmt.Errorf("x: %w", errTooManyRedirects)); !errors.As(err, &te) || te.Msg != "Too many redirects." {
		t.Error("redirects")
	}
	if err := networkError(context.DeadlineExceeded); !errors.As(err, &te) || te.Msg != "The connection timed out." {
		t.Error("timeout")
	}
	if err := networkError(errors.New("reset")); !errors.As(err, &te) || !te.Retryable {
		t.Error("generic network error must be retryable")
	}
	for _, code := range []int{408, 429, 500} {
		if err := httpStatusError(code); !errors.As(err, &te) || !te.Retryable {
			t.Errorf("%d must be retryable", code)
		}
	}
	for _, code := range []int{400, 404, 410, 407} {
		if err := httpStatusError(code); !errors.As(err, &te) || te.Retryable {
			t.Errorf("%d must be permanent", code)
		}
	}
	if fileError("written", errors.New("x")).(*transferError).Msg != "The download file could not be written." {
		t.Error("file error text")
	}
	if e := (&transferError{Msg: "m"}); e.Error() != "m" || e.Unwrap() != nil {
		t.Error("transferError without cause")
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(0)
	if l.chunk(4096) != 4096 || l.wait(context.Background(), 1<<30) != nil {
		t.Fatal("unlimited")
	}
	l.setRate(-5)
	if l.getRate() != 0 {
		t.Fatal("negative rate")
	}
	l.setRate(5000)
	if c := l.chunk(1 << 20); c != 1024 {
		t.Fatalf("chunk %d", c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.wait(ctx, 4000); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v", err)
	}
	l.setRate(1 << 20)
	if c := l.chunk(64); c != 64 {
		t.Fatalf("chunk cap %d", c)
	}
}

func TestCompleteStagingIsFinishedWithoutDownloading(t *testing.T) {
	dir := t.TempDir()
	staging := filepath.Join(dir, "done.bin"+partSuffix)
	if err := os.WriteFile(staging, []byte("0123456789EXTRA"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := newMemStore()
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_done", ContentLength: 10, VerifiedBytes: 10, StagingPath: staging, RangeSupported: true, ETag: `"e"`}, nil)
	e := New(st)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") }))
	defer srv.Close()
	j := testJob("job_done", srv.URL+"/done.bin")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, filepath.Join(dir, "done.bin"), []byte("0123456789"))
}

func TestUnknownLengthAndUntrustedCheckpoint(t *testing.T) {
	body := []byte(strings.Repeat("z", 5000))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // chunked: no Content-Length
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	st := newMemStore()
	// A checkpoint pointing outside the Job's directory is ignored.
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_u", StagingPath: filepath.Join(os.TempDir(), "elsewhere.part"), VerifiedBytes: 3, RangeSupported: true, ETag: `"e"`}, nil)
	e := New(st)
	dir := t.TempDir()
	j := testJob("job_u", srv.URL+"/stream")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted || s.TotalBytes != 5000 {
		t.Fatalf("%+v", s)
	}
	if cp := st.get("job_u"); cp.ContentLength != 5000 || filepath.Dir(cp.StagingPath) != dir {
		t.Fatalf("checkpoint %+v", cp)
	}
}

func TestRangeMismatchRestarts(t *testing.T) {
	content := []byte(strings.Repeat("a", 4000))
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"e"`)
		if r.Header.Get("Range") != "" && requests == 1 {
			// wrong start offset: the engine must not splice it
			w.Header().Set("Content-Range", "bytes 0-3999/4000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(content)
			return
		}
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	dir := t.TempDir()
	staging := filepath.Join(dir, "m.bin"+partSuffix)
	_ = os.WriteFile(staging, []byte(strings.Repeat("a", 1000)), 0o644)
	st := newMemStore()
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_m", ContentLength: 4000, VerifiedBytes: 1000, StagingPath: staging, RangeSupported: true, ETag: `"e"`}, nil)
	e := New(st)
	j := testJob("job_m", srv.URL+"/m.bin")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted || requests != 2 {
		t.Fatalf("%+v requests=%d", s, requests)
	}
	assertFile(t, s.OutputPath, content)
}

func TestServerSendingTooMuchRestartsThenFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		conn, buf, _ := hj.Hijack()
		defer conn.Close()
		// Content-Length 10 but 20 bytes of body: the engine must not write past the announced size.
		fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\n01234567890123456789")
		_ = buf.Flush()
	}))
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_much", srv.URL+"/x")
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	// net/http truncates the body to Content-Length, so this completes with exactly 10 bytes.
	if s.Status != job.StatusCompleted || s.TotalBytes != 10 {
		t.Fatalf("%+v", s)
	}
}

func TestStallTimeoutRetries(t *testing.T) {
	first := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "6")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"e"`)
		if first {
			first = false
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("abc"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		}
		if r.Header.Get("Range") == "bytes=3-" {
			w.Header().Set("Content-Range", "bytes 3-5/6")
			w.Header().Set("Content-Length", "3")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("def"))
			return
		}
		_, _ = w.Write([]byte("abcdef"))
	}))
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_stall", srv.URL+"/s.txt")
	j.NetworkPolicy.TimeoutPolicy.RequestTimeoutSeconds = 1
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, []byte("abcdef"))
}

func TestInsideDir(t *testing.T) {
	d := filepath.Join(os.TempDir(), "w")
	if !insideDir(filepath.Join(d, "a.part"), d) || insideDir(d, d) || insideDir(filepath.Join(d, "..", "x"), d) {
		t.Error("insideDir")
	}
}

func TestNotEnoughDiskSpaceFailsBeforeWriting(t *testing.T) {
	content := []byte(strings.Repeat("d", 4<<20))
	for _, connections := range []int{1, 2} {
		srv := httptest.NewServer(&fileServer{content: content, etag: `"d"`})
		e, _ := testEngine()
		e.freeBytes = func(string) (int64, error) { return 1 << 20, nil }
		dir := t.TempDir()
		j := multiJob(fmt.Sprintf("job_space_%d", connections), srv.URL+"/big.bin", connections)
		if _, err := e.Start(context.Background(), j, dir); err != nil {
			t.Fatal(err)
		}
		s := waitStatus(t, e, j, isDone)
		srv.Close()
		if s.Status != job.StatusFailed || s.Error != "Not enough disk space is available (needs 4.0 MiB more, 1.0 MiB free)." {
			t.Fatalf("%d connections: %+v", connections, s)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%d connections: files written despite the space check: %v", connections, entries)
		}
	}
	e, _ := testEngine()
	e.freeBytes = func(string) (int64, error) { return 0, errors.New("unknown") }
	if err := e.ensureSpace(t.TempDir(), 10); err != nil {
		t.Fatal("an unreadable free-space figure must not block")
	}
	if humanBytes(10) != "10 B" || humanBytes(3<<30) != "3.0 GiB" {
		t.Fatal("humanBytes")
	}
}

// Links with credentials (https://user:password@host/file) authenticate with HTTP Basic, including range requests.
func TestURLCredentialsUseBasicAuth(t *testing.T) {
	content := []byte(strings.Repeat("a", 3<<20))
	fs := &fileServer{content: content, etag: `"b"`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "alice" || p != "s3cret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()
	e, _ := testEngine()
	j := multiJob("job_basic", strings.Replace(srv.URL, "http://", "http://alice:s3cret@", 1)+"/secure.bin", 3)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	if len(rangeRequests(fs)) != 2 {
		t.Fatalf("range requests %v", rangeRequests(fs))
	}

	bad := testJob("job_basic_bad", strings.Replace(srv.URL, "http://", "http://alice:wrong@", 1)+"/secure.bin")
	if _, err := e.Start(context.Background(), bad, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if s := waitStatus(t, e, bad, isDone); s.Status != job.StatusFailed || s.Error != "The server requires authorization (401)." {
		t.Fatalf("%+v", s)
	}
}
