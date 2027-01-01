package nativehttp

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// memStore is an in-memory CheckpointStore.
type memStore struct {
	mu   sync.Mutex
	cps  map[string]job.HTTPCheckpoint
	seg  map[string][]job.HTTPCheckpointSegment
	full bool // nothing that was downloaded can be saved
}

func newMemStore() *memStore {
	return &memStore{cps: map[string]job.HTTPCheckpoint{}, seg: map[string][]job.HTTPCheckpointSegment{}}
}

func (s *memStore) SaveHTTPCheckpoint(_ context.Context, cp *job.HTTPCheckpoint, segs []job.HTTPCheckpointSegment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.full && cp.VerifiedBytes > 0 {
		return errors.New("full")
	}
	s.cps[cp.JobID] = *cp
	if len(segs) > 0 {
		s.seg[cp.JobID] = append([]job.HTTPCheckpointSegment(nil), segs...)
	}
	return nil
}

func (s *memStore) GetHTTPCheckpoint(_ context.Context, id string) (*job.HTTPCheckpoint, []job.HTTPCheckpointSegment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, ok := s.cps[id]
	if !ok {
		return nil, nil, nil
	}
	return &cp, s.seg[id], nil
}

func (s *memStore) get(id string) job.HTTPCheckpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cps[id]
}

// fileServer serves one file with optional range support, blocking, aborting and request logging.
type fileServer struct {
	mu          sync.Mutex
	content     []byte
	etag        string
	noRanges    bool
	disposition string
	blockAfter  int64 // first request: stop after this many bytes and wait for the client to go away
	abortAfter  int64 // first request: drop the connection after this many bytes
	status      int   // non-zero: answer every request with this status
	requests    []http.Header
	// fakeRanges advertises Accept-Ranges but answers every range request with the whole file (200).
	fakeRanges bool
	// hold, while not 0, ends every answer after this many bytes and waits for the client to go away.
	hold int64
	// slow writes the body in 32 KiB pieces with a short pause, so a test can pause mid-transfer.
	slow bool
}

func (fs *fileServer) setContent(b []byte, etag string) {
	fs.mu.Lock()
	fs.content, fs.etag = b, etag
	fs.mu.Unlock()
}

func (fs *fileServer) setHold(n int64) {
	fs.mu.Lock()
	fs.hold = n
	fs.mu.Unlock()
}

func (fs *fileServer) headers() []http.Header {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]http.Header(nil), fs.requests...)
}

func (fs *fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fs.mu.Lock()
	fs.requests = append(fs.requests, r.Header.Clone())
	content, etag, status := fs.content, fs.etag, fs.status
	blockAfter, abortAfter := fs.blockAfter, fs.abortAfter
	if fs.hold > 0 {
		blockAfter = fs.hold
	}
	fs.blockAfter, fs.abortAfter = 0, 0
	fs.mu.Unlock()

	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if fs.disposition != "" {
		w.Header().Set("Content-Disposition", fs.disposition)
	}
	w.Header().Set("ETag", etag)
	start, end := int64(0), int64(len(content))-1
	code := http.StatusOK
	if fs.noRanges {
		w.Header().Set("Accept-Ranges", "none")
	} else {
		w.Header().Set("Accept-Ranges", "bytes")
		if rg := r.Header.Get("Range"); rg != "" && !fs.fakeRanges {
			ifRange := r.Header.Get("If-Range")
			if ifRange == "" || ifRange == etag {
				from, to, _ := strings.Cut(strings.TrimPrefix(rg, "bytes="), "-")
				s, _ := strconv.ParseInt(from, 10, 64)
				if s >= int64(len(content)) {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				if to != "" {
					if e, err := strconv.ParseInt(to, 10, 64); err == nil && e < end {
						end = e
					}
				}
				start, code = s, http.StatusPartialContent
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, end, len(content)))
			}
		}
	}
	body := content[start : end+1]
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	limit := int64(len(body))
	if blockAfter > 0 && blockAfter < limit {
		limit = blockAfter
	}
	if abortAfter > 0 && abortAfter < limit {
		limit = abortAfter
	}
	if fs.slow {
		for off := int64(0); off < limit; off += 32 << 10 {
			stop := min(off+32<<10, limit)
			if _, err := w.Write(body[off:stop]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	} else {
		_, _ = w.Write(body[:limit])
	}
	w.(http.Flusher).Flush()
	if abortAfter > 0 && limit < int64(len(body)) {
		panic(http.ErrAbortHandler)
	}
	if blockAfter > 0 && limit < int64(len(body)) {
		<-r.Context().Done()
		return
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func testEngine() (*Engine, *memStore) {
	st := newMemStore()
	e := New(st)
	e.defaultRetryWait = 20 * time.Millisecond
	e.checkpointInterval = 10 * time.Millisecond
	return e, st
}

func testJob(id, src string) *job.Job {
	return &job.Job{ID: id, Source: src, Status: job.StatusDownloading, Type: job.TypeDownload, Engine: EngineName}
}

func waitStatus(t *testing.T, e *Engine, j *job.Job, ok func(*job.EngineStatus) bool) *job.EngineStatus {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		st, err := e.Status(context.Background(), j)
		if err == nil && ok(st) {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	st, err := e.Status(context.Background(), j)
	t.Fatalf("status not reached: %+v %v", st, err)
	return nil
}

func isDone(st *job.EngineStatus) bool {
	return st.Status == job.StatusCompleted || st.Status == job.StatusFailed
}

func assertFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: content differs (got %d bytes, want %d)", path, len(got), len(want))
	}
}

func TestDownloadCompletesIntoStagingDir(t *testing.T) {
	content := randomBytes(t, 3<<20+123)
	fs := &fileServer{content: content, etag: `"v1"`}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, st := testEngine()
	dir := t.TempDir()
	j := testJob("job_fresh", srv.URL+"/files/archive.zip?token=x")

	id, err := e.Start(context.Background(), j, dir)
	if err != nil || id != j.ID {
		t.Fatalf("Start = %q, %v", id, err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("status %+v", s)
	}
	if s.OutputPath != filepath.Join(dir, "archive.zip") || s.TotalBytes != int64(len(content)) || s.Progress != 100 {
		t.Fatalf("status %+v", s)
	}
	assertFile(t, s.OutputPath, content)
	if _, err := os.Stat(s.OutputPath + partSuffix); !os.IsNotExist(err) {
		t.Fatal("staging file left behind")
	}
	cp := st.get(j.ID)
	if cp.VerifiedBytes != int64(len(content)) || cp.ETag != `"v1"` || !cp.RangeSupported || cp.ContentLength != int64(len(content)) {
		t.Fatalf("checkpoint %+v", cp)
	}
	if h := fs.headers()[0]; h.Get("Accept-Encoding") != "identity" || h.Get("Range") != "" {
		t.Fatalf("request headers %v", h)
	}
}

func TestContentDispositionNameIsSanitized(t *testing.T) {
	fs := &fileServer{content: []byte("hello"), etag: `"a"`, disposition: `attachment; filename="..\..\evil:name?.txt"`}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	dir := t.TempDir()
	j := testJob("job_cd", srv.URL+"/x")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted || filepath.Dir(s.OutputPath) != dir || filepath.Base(s.OutputPath) != "evil_name_.txt" {
		t.Fatalf("status %+v", s)
	}
}

func TestPauseKeepsVerifiedBytesAndResumeUsesIfRange(t *testing.T) {
	content := randomBytes(t, 2<<20)
	fs := &fileServer{content: content, etag: `"v1"`, blockAfter: 700 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, st := testEngine()
	dir := t.TempDir()
	j := testJob("job_pause", srv.URL+"/big.bin")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 700<<10 })
	if err := e.Pause(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	s, _ := e.Status(context.Background(), j)
	if s.Status != job.StatusPaused || s.SpeedBytesPerSecond != 0 {
		t.Fatalf("after pause %+v", s)
	}
	cp := st.get(j.ID)
	fi, err := os.Stat(cp.StagingPath)
	if err != nil {
		t.Fatal(err)
	}
	if cp.VerifiedBytes != 700<<10 || fi.Size() != cp.VerifiedBytes {
		t.Fatalf("verified %d, staging size %d", cp.VerifiedBytes, fi.Size())
	}

	j.Status = job.StatusPaused
	if err := e.Resume(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	h := fs.headers()
	last := h[len(h)-1]
	if last.Get("Range") != fmt.Sprintf("bytes=%d-", 700<<10) || last.Get("If-Range") != `"v1"` {
		t.Fatalf("resume request headers %v", last)
	}
}

func TestResumeRestartsWhenTheFileChanged(t *testing.T) {
	old := randomBytes(t, 1<<20)
	fs := &fileServer{content: old, etag: `"old"`, blockAfter: 300 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	dir := t.TempDir()
	j := testJob("job_changed", srv.URL+"/f.iso")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 300<<10 })
	_ = e.Pause(context.Background(), j)

	changed := randomBytes(t, 1<<20+77)
	fs.setContent(changed, `"new"`)
	if err := e.Resume(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, changed) // never a splice of old and new bytes
}

func TestNoRangeSupportRestartsFromZero(t *testing.T) {
	content := randomBytes(t, 1<<20)
	fs := &fileServer{content: content, etag: `"v"`, noRanges: true, blockAfter: 200 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_norange", srv.URL+"/n.bin")
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 200<<10 })
	_ = e.Pause(context.Background(), j)
	_ = e.Resume(context.Background(), j)
	s := waitStatus(t, e, j, isDone)
	assertFile(t, s.OutputPath, content)
	h := fs.headers()
	if h[len(h)-1].Get("Range") != "" {
		t.Fatal("must not ask for a range when the server does not support ranges")
	}
}

func TestDroppedConnectionIsRetriedWithRange(t *testing.T) {
	content := randomBytes(t, 1<<20)
	fs := &fileServer{content: content, etag: `"v1"`, abortAfter: 400 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_drop", srv.URL+"/d.bin")
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	h := fs.headers()
	if len(h) != 2 || !strings.HasPrefix(h[1].Get("Range"), "bytes=") || h[1].Get("Range") == "bytes=0-" {
		t.Fatalf("retry requests %v", h)
	}
}

func TestHTTPErrorsFailWithReadableMessage(t *testing.T) {
	for code, want := range map[int]string{
		404: "The file was not found on the server (404).",
		403: "The server refused access to the file (403). The link may have expired or may need a sign-in.",
		401: "The server asks for a sign-in (401). Open the link in your browser and copy a fresh download link, or add the user name and password to the link.",
		503: "The server reported an error (503).",
	} {
		fs := &fileServer{status: code}
		srv := httptest.NewServer(fs)
		e, _ := testEngine()
		j := testJob(fmt.Sprintf("job_%d", code), srv.URL+"/x")
		if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		s := waitStatus(t, e, j, isDone)
		srv.Close()
		if s.Status != job.StatusFailed || s.Error != want {
			t.Errorf("%d: %+v", code, s)
		}
		if code == 503 && len(fs.headers()) != e.defaultMaxAttempts {
			t.Errorf("503 attempts = %d, want %d", len(fs.headers()), e.defaultMaxAttempts)
		}
	}
}

func TestReattachAfterRestartResumesFromCheckpoint(t *testing.T) {
	content := randomBytes(t, 1<<20)
	fs := &fileServer{content: content, etag: `"v1"`, blockAfter: 500 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e1, st := testEngine()
	dir := t.TempDir()
	j := testJob("job_reattach", srv.URL+"/r.bin")
	j.WorkDir = dir
	if _, err := e1.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e1, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 500<<10 })
	e1.Shutdown() // application exit: the Job stays DOWNLOADING in the database

	e2 := New(st) // next start
	e2.checkpointInterval = 10 * time.Millisecond
	s, err := e2.Status(context.Background(), j)
	if err != nil || s.Status != job.StatusDownloading {
		t.Fatalf("re-attach: %+v %v", s, err)
	}
	s = waitStatus(t, e2, j, isDone)
	assertFile(t, s.OutputPath, content)
	h := fs.headers()
	if h[len(h)-1].Get("Range") != fmt.Sprintf("bytes=%d-", 500<<10) {
		t.Fatalf("re-attach request %v", h[len(h)-1])
	}
}

func TestPausedJobAfterRestartReportsCheckpoint(t *testing.T) {
	st := newMemStore()
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_p", ContentLength: 1000, VerifiedBytes: 250, StagingPath: "x"}, nil)
	e := New(st)
	s, err := e.Status(context.Background(), &job.Job{ID: "job_p", Status: job.StatusPaused})
	if err != nil || s.Status != job.StatusPaused || s.CompletedBytes != 250 || s.TotalBytes != 1000 || s.Progress != 25 {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := e.Status(context.Background(), &job.Job{ID: "job_x", Status: job.StatusCompleted}); err == nil {
		t.Fatal("unknown completed job must report an error")
	}
	if s, _ := e.Status(context.Background(), &job.Job{ID: "job_c", Status: job.StatusCancelled}); s.Status != job.StatusCancelled {
		t.Fatalf("%+v", s)
	}
}

func TestCancelStopsAndForgetsTransfer(t *testing.T) {
	fs := &fileServer{content: randomBytes(t, 1<<20), etag: `"v"`, blockAfter: 100 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_cancel", srv.URL+"/c.bin")
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes > 0 })
	if err := e.Cancel(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if e.get(j.ID) != nil {
		t.Fatal("cancelled transfer still tracked")
	}
	// The monitor may still ask with the state it read before the job was cancelled.
	if s, err := e.Status(context.Background(), j); err == nil || e.get(j.ID) != nil {
		t.Fatalf("the cancelled download started again: %+v", s)
	}
	j.Status = job.StatusCancelled
	if s, _ := e.Status(context.Background(), j); s.Status != job.StatusCancelled {
		t.Fatalf("%+v", s)
	}
}

func TestPerJobSpeedLimit(t *testing.T) {
	content := randomBytes(t, 300<<10)
	srv := httptest.NewServer(&fileServer{content: content, etag: `"v"`})
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_limit", srv.URL+"/l.bin")
	j.NetworkPolicy.DownloadLimitBytesPerSecond = 200 << 10
	start := time.Now()
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("300 KiB at 200 KiB/s took only %s", elapsed)
	}
	assertFile(t, s.OutputPath, content)
	if got, _ := e.GetDownloadLimit(context.Background(), j); got != 200<<10 {
		t.Fatalf("limit %d", got)
	}
	_ = e.SetGlobalDownloadLimit(context.Background(), 5)
	if got, _ := e.GetGlobalDownloadLimit(context.Background()); got != 5 {
		t.Fatalf("global %d", got)
	}
}

func TestSensitiveHeaderNotForwardedToOtherHost(t *testing.T) {
	var got http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()
	tu, _ := url.Parse(target.URL)
	other := "http://localhost:" + tu.Port() + "/file.txt" // same server, different host name
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other, http.StatusFound)
	}))
	defer origin.Close()

	e, _ := testEngine()
	j := testJob("job_redirect", origin.URL+"/start")
	j.NetworkPolicy.HTTPHeaders = []networkpolicy.HTTPHeader{{Name: "X-Api-Key", Sensitive: true}, {Name: "X-Plain", Value: "p"}}
	j.SetRuntimeNetworkPolicy(&networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy, HeaderValues: map[string]string{"x-api-key": "secret"}})
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	if got.Get("X-Api-Key") != "" || got.Get("X-Plain") != "p" {
		t.Fatalf("redirected request headers %v", got)
	}
}

// What the user entered for a server goes only to that server, reached at least as safely as before.
func TestSameServer(t *testing.T) {
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{"https://h/a", "https://H/b", true},
		{"https://h/a", "https://h:443/b", true},
		{"http://h/a", "https://h/b", true},
		{"https://h/a", "http://h/b", false},
		{"https://h/a", "https://h:8443/b", false},
		{"http://h:8080/a", "https://h/b", false},
		{"https://h/a", "https://x.h/b", false},
	} {
		from, _ := url.Parse(c.from)
		to, _ := url.Parse(c.to)
		if got := sameServer(from, to); got != c.want {
			t.Errorf("%s to %s: %v", c.from, c.to, got)
		}
	}
}

func TestSignInAfterARedirect(t *testing.T) {
	content := randomBytes(t, 3<<20)
	var other *httptest.Server
	var leaked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") == "":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/start":
			http.Redirect(w, r, "http://"+r.Host+"/dir/f.bin", http.StatusFound) // a full address on the same server
		case r.URL.Path == "/away":
			http.Redirect(w, r, other.URL+"/f.bin", http.StatusFound)
		default:
			serve(w, r, content, 0)
		}
	}))
	defer srv.Close()
	other = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // same host name, other port
		if r.Header.Get("Authorization")+r.Header.Get("Cookie") != "" {
			leaked.Store(true)
		}
		serve(w, r, content, 0)
	}))
	defer other.Close()

	e, _ := testEngine()
	link := strings.Replace(srv.URL, "http://", "http://alice:s3cret@", 1)
	mustComplete(t, download(t, e, multiJob("job_same", link+"/start", 3), t.TempDir()), content)

	j := multiJob("job_away", srv.URL+"/away", 3)
	j.NetworkPolicy.HTTPHeaders = []networkpolicy.HTTPHeader{{Name: "Authorization", Sensitive: true}, {Name: "Cookie", Value: "id=1"}}
	j.SetRuntimeNetworkPolicy(&networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy, HeaderValues: map[string]string{"authorization": "Bearer secret"}})
	mustComplete(t, download(t, e, j, t.TempDir()), content)
	if leaked.Load() {
		t.Fatal("the secret headers went to another server")
	}
}

func TestStartValidatesInput(t *testing.T) {
	e, _ := testEngine()
	if _, err := e.Start(context.Background(), testJob("j", "http://x/"), ""); err == nil {
		t.Fatal("empty dir accepted")
	}
	j := testJob("j2", "http://x/")
	j.NetworkPolicy.Proxy = networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom}
	if _, err := e.Start(context.Background(), j, t.TempDir()); err == nil {
		t.Fatal("custom proxy without host accepted")
	}
	if err := e.Resume(context.Background(), testJob("j3", "http://x/")); err == nil {
		t.Fatal("resume without work dir accepted")
	}
}
