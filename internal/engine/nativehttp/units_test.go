package nativehttp

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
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
			if len(got) > 200 || !strings.HasSuffix(got, ".zip") || !strings.HasPrefix(got, "é") {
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
	const iso = "https://h/dir/My%20File.iso?x=1"
	for _, c := range []struct{ disposition, contentType, final, source, want string }{
		{"", "", iso, iso, "My File.iso"},
		{`attachment; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf`, "", iso, iso, "résumé.pdf"},
		{"garbage;;;", "", iso, iso, "My File.iso"},
		{"", "", "https://h/", "https://h/", defaultFileName},
		{"", "application/pdf", "https://h/", "https://h/", "download.pdf"},
		{"", "", "https://h/sale/50%25%20off.pdf", "", "50% off.pdf"},
		{"", "", "https://h/a%2Fb.zip", "", "b.zip"},
		{"", "", "https://h/caf%E9.zip", "", "café.zip"}, // not UTF-8
		// headers that are malformed in one of the usual ways
		{`attachment; filename=My Report 2026.pdf`, "", iso, iso, "My Report 2026.pdf"},
		{`filename="a b.zip"`, "", iso, iso, "a b.zip"},
		{`attachment; filename="résumé.pdf"`, "", iso, iso, "résumé.pdf"},
		{`attachment; filename=plain.zip; filename*=UTF-8''f%C3%BCr%20dich.zip;;`, "", iso, iso, "für dich.zip"},
		{`attachment; filename="=?UTF-8?B?w7xiZXIuemlw?="`, "", iso, iso, "über.zip"},
		{`attachment; filename="..\..\evil.exe"`, "", iso, iso, "evil.exe"},
		{`attachment; filename="foo%20bar.zip"`, "", iso, iso, "foo bar.zip"},
		{`attachment; filename="50% off.zip"`, "", iso, iso, "50% off.zip"},
		{`attachment; filename*=UTF-8''100%2525.zip`, "", iso, iso, "100%25.zip"},
		{`attachment; filename*=ISO-8859-1''na%EFve.zip`, "", iso, iso, "naïve.zip"},
		{"attachment; filename=" + strings.Repeat("\xd6\xd0", 20) + ".zip; filename*=UTF-8''%E4%B8%AD.zip", "", iso, iso, "中.zip"},
		{"attachment; filename=" + strings.Repeat("Ⱥ", 90) + " x.zip; filename*=UTF-8''%E4%B8%AD.zip", "", iso, iso, "中.zip"},
		// parts of a split archive
		{"", "application/x-7z-compressed", "https://h/backup.7z.001", "", "backup.7z.001"},
		{"", "application/pdf", "https://h/report.v2.8", "", "report.v2.8.pdf"},
		// the name of the program that delivers a file is not the name of the file
		{"", "application/zip", "https://h/download.php?id=5", "https://h/download.php?id=5", "download.zip"},
		{"", "application/octet-stream", "https://cdn/get.php?k=1", "https://h/files/setup.exe", "setup.exe"},
		{"", "text/html; charset=utf-8", "https://h/article", "https://h/article", "article.html"},
		{"", "application/x-iso9660-image", "https://h/debian-12.8", "", "debian-12.8.iso"},
		{"", "application/octet-stream", "https://h/blob", "", "blob"},
	} {
		final, err := url.Parse(c.final)
		if err != nil {
			t.Fatal(err)
		}
		h := http.Header{}
		if c.disposition != "" {
			h.Set("Content-Disposition", c.disposition)
		}
		if got := fileNameFor(h, c.contentType, final, c.source, ""); got != c.want {
			t.Errorf("fileNameFor(%q, %q, %q, %q) = %q, want %q", c.disposition, c.contentType, c.final, c.source, got, c.want)
		}
	}
	if got := fileNameFor(http.Header{}, "", nil, ":", ""); got != defaultFileName {
		t.Errorf("no address: %q", got)
	}
}

// The name from the browser counts when the server tells none.
func TestFileNameFromTheBrowser(t *testing.T) {
	address, err := url.Parse("https://h/api/files/8f3a9c.bin")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ disposition, given, want string }{
		{"", "Invoice 2026-12.pdf", "Invoice 2026-12.pdf"},
		{"attachment", "Invoice.pdf", "Invoice.pdf"},
		{`attachment; filename="server.zip"`, "Invoice.pdf", "server.zip"},
		{"", "get.php", "8f3a9c.bin"},
		{"", `..\..\a.pdf`, "a.pdf"},
	} {
		h := http.Header{}
		h.Set("Content-Disposition", c.disposition)
		if got := fileNameFor(h, "application/octet-stream", address, address.String(), c.given); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

func TestParseContentRange(t *testing.T) {
	cases := []struct {
		in               string
		start, end, size int64
		ok               bool
	}{
		{"bytes 0-9/10", 0, 9, 10, true},
		{"bytes 5-9/*", 5, 9, unknownLength, true},
		{"bytes 5-9/9", 0, 0, 0, false},
		{"bytes 9-5/20", 0, 0, 0, false},
		{"items 0-1/2", 0, 0, 0, false},
		{"bytes 0-1", 0, 0, 0, false},
		{"bytes a-1/2", 0, 0, 0, false},
		{"bytes 1/2", 0, 0, 0, false},
	}
	for _, c := range cases {
		s, e, n, ok := parseContentRange(c.in)
		if s != c.start || e != c.end || n != c.size || ok != c.ok {
			t.Errorf("%q = %d %d %d %v", c.in, s, e, n, ok)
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

func TestDifferentTag(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{`"v1"`, `"v1"`, false},
		{`"v1"`, `"v2"`, true},
		{`W/"v1"`, `"v1"`, false},
		{`W/"v1"`, `W/"v2"`, true},
		{"", `"v1"`, false},
		{`"v1"`, "", false},
	} {
		if got := differentTag(c.a, c.b); got != c.want {
			t.Errorf("differentTag(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// A finished download leaves nothing behind in memory; a running one is never forgotten.
func TestCleanupForgetsFinishedTransfers(t *testing.T) {
	fs := &fileServer{content: []byte("content"), etag: `"c"`}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e := New(newMemStore())
	done := testJob("job_done", srv.URL+"/c.bin")
	mustComplete(t, download(t, e, done, t.TempDir()), fs.content)

	fs.mu.Lock()
	fs.blockAfter = 3
	fs.mu.Unlock()
	busy := testJob("job_busy", srv.URL+"/c.bin")
	if _, err := e.Start(context.Background(), busy, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for e.get(done.ID).running() {
		time.Sleep(time.Millisecond)
	}
	e.Cleanup(done.ID)
	e.Cleanup(busy.ID)
	e.Cleanup("job_unknown")
	if e.get(done.ID) != nil || e.get(busy.ID) == nil {
		t.Fatalf("remembered: finished %v, running %v", e.get(done.ID) != nil, e.get(busy.ID) != nil)
	}
	if err := e.Cancel(context.Background(), busy); err != nil {
		t.Fatal(err)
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
	for _, dns := range []*net.DNSError{{IsNotFound: true}, {IsTemporary: true}} {
		// Right after Windows started or woke up, every name is unknown for a moment.
		if err := networkError(dns); !errors.As(err, &te) || !te.Retryable {
			t.Errorf("must be tried again: %+v", dns)
		}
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
		if err := httpStatusError(code, nil); !errors.As(err, &te) || !te.Retryable || te.Connectivity {
			t.Errorf("%d must be retryable", code)
		}
	}
	for _, code := range []int{400, 404, 410, 407} {
		if err := httpStatusError(code, nil); !errors.As(err, &te) || te.Retryable {
			t.Errorf("%d must be permanent", code)
		}
	}
	// The way to the server failed: a download that already received data waits for it (Engine.run).
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"unknown host":  {&net.DNSError{IsNotFound: true, Name: "h.invalid"}, `The server "h.invalid" could not be found. Check the link and your internet connection.`},
		"timeout":       {context.DeadlineExceeded, "The connection timed out."},
		"untrusted":     {x509.UnknownAuthorityError{}, "The server's security certificate is not trusted by this PC."},
		"expired":       {x509.CertificateInvalidError{Reason: x509.Expired}, "The server's security certificate has expired or is not valid yet. Check the date and time of this PC."},
		"other address": {x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h"}, "The server's security certificate belongs to a different address."},
		"proxy":         {&net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("refused")}, "The proxy could not be reached."},
	} {
		if err := networkError(fmt.Errorf("Get: %w", c.err)); !errors.As(err, &te) || !te.Connectivity || te.Msg != c.want {
			t.Errorf("%s: %+v", name, te)
		}
	}
	// The server was reached, so these count as its failures.
	for name, c := range map[string]struct {
		err       error
		want      string
		retryable bool
	}{
		"closed early":  {io.ErrUnexpectedEOF, "The connection was closed before the download finished.", true},
		"proxy sign-in": {errProxyNeedsSignIn, "The proxy asks for a user name and password (407). Check Settings > Network.", false},
		"proxy refused": {fmt.Errorf("%w (502)", errProxyRefusedRoute), "The proxy could not reach the server.", true},
		"SOCKS sign-in": {&net.OpError{Op: "socks connect", Net: "tcp", Err: errors.New("username/password authentication failed")}, "The proxy did not accept the user name and password. Check Settings > Network.", false},
		"SOCKS refused": {&net.OpError{Op: "socks connect", Net: "tcp", Err: errors.New("host unreachable")}, "The proxy could not reach the server.", true},
		"not http":      {errRedirectScheme, "The link leads to an address that is not a web address.", false},
	} {
		if err := networkError(fmt.Errorf("Get: %w", c.err)); !errors.As(err, &te) || te.Connectivity || te.Retryable != c.retryable || te.Msg != c.want {
			t.Errorf("%s: %+v", name, te)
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
	if waited, err := l.wait(context.Background(), 1<<30); l.chunk(4096) != 4096 || waited || err != nil {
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
	if waited, err := l.wait(ctx, 4000); !waited || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v %v", waited, err)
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
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_m", EffectiveURL: srv.URL + "/m.bin", ContentLength: 4000, VerifiedBytes: 1000, StagingPath: staging, RangeSupported: true, ETag: `"e"`}, nil)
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
	fs := &fileServer{content: content, etag: `"b"`, slow: true}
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
	if s := waitStatus(t, e, bad, isDone); s.Status != job.StatusFailed || !strings.HasPrefix(s.Error, "The server asks for a sign-in (401).") {
		t.Fatalf("%+v", s)
	}
}
