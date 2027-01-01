package nativehttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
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

// paced limits what one response sends per second, so that a download lasts long enough to observe it.
type paced struct {
	http.ResponseWriter
	perSecond int
	done      <-chan struct{}
	began     time.Time
	sent      int
}

func (p *paced) Write(b []byte) (total int, err error) {
	for len(b) > 0 {
		n := min(len(b), 16<<10)
		k, err := p.ResponseWriter.Write(b[:n])
		total, p.sent = total+k, p.sent+k
		if err != nil {
			return total, err
		}
		p.ResponseWriter.(http.Flusher).Flush()
		b = b[n:]
		due := p.began.Add(time.Duration(float64(p.sent) / float64(p.perSecond) * float64(time.Second)))
		select {
		case <-time.After(time.Until(due)):
		case <-p.done:
			return total, errors.New("the client is gone")
		}
	}
	return total, nil
}

// serve answers r with content (with range support), at perSecond bytes per second when that is not 0.
func serve(w http.ResponseWriter, r *http.Request, content []byte, perSecond int) {
	if w.Header().Get("ETag") == "" {
		w.Header().Set("ETag", `"content"`)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if perSecond > 0 {
		w = &paced{ResponseWriter: w, perSecond: perSecond, done: r.Context().Done(), began: time.Now()}
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
}

// hangUp ends the connection of w the way a lost network does.
func hangUp(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	_ = conn.(*net.TCPConn).SetLinger(0)
	_ = conn.Close()
}

// download runs j to its end and returns the last status.
func download(t *testing.T, e *Engine, j *job.Job, dir string) *job.EngineStatus {
	t.Helper()
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	return waitStatus(t, e, j, isDone)
}

func mustComplete(t *testing.T, s *job.EngineStatus, content []byte) {
	t.Helper()
	if s.Status != job.StatusCompleted {
		t.Fatalf("not completed: %+v", s)
	}
	assertFile(t, s.OutputPath, content)
}

func TestServerThatRefusesFurtherConnections(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 6<<20)
			var active, refused atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer active.Add(-1)
				if active.Add(1) > 2 {
					refused.Add(1)
					w.WriteHeader(status)
					return
				}
				serve(w, r, content, 4<<20)
			}))
			defer srv.Close()
			e, _ := testEngine()
			mustComplete(t, download(t, e, multiJob("job_few", srv.URL+"/f.bin", 6), t.TempDir()), content)
			// Four connections too many ask once, and one that just finished a range may be a moment too early.
			if n := refused.Load(); n < 1 || n > 10 {
				t.Fatalf("the server had to refuse %d requests", n)
			}
		})
	}
}

func TestLinkThatWorksOnlyOnce(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 4<<20)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		serve(w, r, content, 8<<20)
	}))
	defer srv.Close()
	e, _ := testEngine()
	mustComplete(t, download(t, e, multiJob("job_once", srv.URL+"/f.bin", 4), t.TempDir()), content)
}

// The first connection stops receiving data without an error. The others finish the file, and the download does not wait
// for the stuck one.
func TestStuckConnectionDoesNotHoldUpTheDownload(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 3<<20)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("ETag", `"content"`)
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = w.Write(content[:64<<10])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		serve(w, r, content, 0)
	}))
	defer srv.Close()
	e, _ := testEngine()
	began := time.Now()
	mustComplete(t, download(t, e, multiJob("job_stuck", srv.URL+"/f.bin", 2), t.TempDir()), content)
	if took := time.Since(began); took > 8*time.Second {
		t.Fatalf("took %s", took)
	}
}

func TestSlowConnectionGetsHelp(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 4<<20)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			serve(w, r, content, 256<<10) // alone it would need 8 s for its half
			return
		}
		serve(w, r, content, 16<<20)
	}))
	defer srv.Close()
	e, _ := testEngine()
	began := time.Now()
	mustComplete(t, download(t, e, multiJob("job_slow", srv.URL+"/f.bin", 2), t.TempDir()), content)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
}

// A file that is too small to be divided at the start still gets more connections when its server is slow, and only
// then.
func TestSmallFileUsesMoreConnectionsOnlyWhenItHelps(t *testing.T) {
	for _, c := range []struct {
		name        string
		perSecond   int
		limit       int64
		wantDivided bool
	}{
		{"slow server", 1 << 20, 0, true},
		{"fast server", 0, 0, false},
		{"slow because of a speed limit", 0, 1536 << 10, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 5<<20)
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				serve(w, r, content, c.perSecond)
			}))
			defer srv.Close()
			e, _ := testEngine()
			j := testJob("job_small", srv.URL+"/f.bin")
			j.NetworkPolicy.DownloadLimitBytesPerSecond = c.limit
			j.NetworkPolicy.DirectConnections = &networkpolicy.DirectConnectionPolicy{Split: 4, MaxConnectionsPerServer: 4, MinSplitSizeBytes: 20 << 20}
			began := time.Now()
			mustComplete(t, download(t, e, j, t.TempDir()), content)
			if divided := requests.Load() > 1; divided != c.wantDivided {
				if c.perSecond == 0 && c.limit == 0 && time.Since(began) > time.Second {
					t.Skip("this PC is too busy to be a fast server")
				}
				if c.limit > 0 && time.Since(began) > 5*time.Second { // with the limit alone it takes 3.4 s
					t.Skip("this PC is too busy to reach the speed limit")
				}
				t.Fatalf("%d requests", requests.Load())
			}
		})
	}
}

func TestInterruptedDownloadContinuesWithMoreConnections(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 6<<20)
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		serve(w, r, content, 1<<20)
	}))
	defer srv.Close()
	dir := t.TempDir()
	staging := filepath.Join(dir, "f.bin"+partSuffix)
	if err := os.WriteFile(staging, content[:1<<20], 0o644); err != nil {
		t.Fatal(err)
	}
	e, st := testEngine()
	_ = st.SaveHTTPCheckpoint(context.Background(),
		&job.HTTPCheckpoint{JobID: "job_more", EffectiveURL: srv.URL + "/f.bin", ContentLength: 6 << 20, VerifiedBytes: 1 << 20, StagingPath: staging, RangeSupported: true, ETag: `"content"`},
		[]job.HTTPCheckpointSegment{{JobID: "job_more", CurrentOffset: 1 << 20, VerifiedBytes: 1 << 20, EndOffset: 6<<20 - 1}})
	mustComplete(t, download(t, e, multiJob("job_more", srv.URL+"/f.bin", 4), dir), content)
	if len(ranges) < 2 || ranges[0] != fmt.Sprintf("bytes=%d-%d", 1<<20, 6<<20-1) {
		t.Fatalf("ranges %q", ranges)
	}
}

// Some servers never send more than a fixed size per request. That is neither an error nor a reason to wait.
func TestServerThatSendsShortRanges(t *testing.T) {
	for _, connections := range []int{1, 3} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			const most = 256 << 10
			content := randomBytes(t, 2<<20)
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"content"`)
				w.Header().Set("Accept-Ranges", "bytes")
				if requests.Add(1) == 1 {
					w.Header().Set("Content-Length", strconv.Itoa(len(content)))
					_, _ = w.Write(content[:most])
					panic(http.ErrAbortHandler)
				}
				from, to, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
				start, _ := strconv.Atoi(from)
				end := len(content) - 1
				if to != "" {
					end, _ = strconv.Atoi(to)
				}
				end = min(end, start+most-1)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content[start : end+1])
			}))
			defer srv.Close()
			e, _ := testEngine()
			e.defaultRetryWait = time.Second // once, after the first request broke
			j := multiJob("job_short", srv.URL+"/f.bin", connections)
			if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			waited := map[int64]bool{} // how much was there during each wait
			mustComplete(t, waitStatus(t, e, j, func(s *job.EngineStatus) bool {
				if strings.HasSuffix(s.Notice, retryingNotice) {
					waited[s.CompletedBytes] = true
				}
				return isDone(s)
			}), content)
			if len(waited) > 1 {
				t.Fatalf("waited %d times for %d requests", len(waited), requests.Load())
			}
		})
	}
}

// endsAfter is a server that ends every connection after some bytes.
type endsAfter struct {
	http.ResponseWriter
	left int
}

func (w *endsAfter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b[:min(len(b), w.left)])
	if w.left -= n; w.left == 0 {
		panic(http.ErrAbortHandler)
	}
	return n, err
}

// Many servers end every connection after a while. A download that makes progress loses no time over it.
func TestServerThatEndsEveryConnection(t *testing.T) {
	content := randomBytes(t, 9<<20)
	for _, c := range []struct {
		name        string
		connections int
		most        int
		change      func(*job.Job, *memStore)
		want        job.JobStatus // "" = it waits
	}{
		{"one connection", 1, 2 << 20, nil, job.StatusCompleted},
		{"four connections", 4, 1<<20 + 1000, nil, job.StatusCompleted},
		{"little arrived", 1, 1<<20 - 1, nil, ""},
		{"little arrived with four connections", 4, 200 << 10, nil, ""},
		{"progress that is not saved", 1, 2 << 20, func(_ *job.Job, s *memStore) { s.full = true }, ""},
		{"a wait chosen by the user", 1, 2 << 20, func(j *job.Job, _ *memStore) { j.NetworkPolicy.RetryPolicy.RetryWaitSeconds = 3600 }, ""},
		{"only one attempt", 1, 2 << 20, func(j *job.Job, _ *memStore) { j.NetworkPolicy.RetryPolicy.MaxAttempts = 1 }, job.StatusFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"content"`)
				http.ServeContent(&endsAfter{w, c.most}, r, "", time.Time{}, bytes.NewReader(content))
			}))
			defer srv.Close()
			e, st := testEngine()
			e.defaultRetryWait = time.Hour
			j := multiJob("job_ends", srv.URL+"/f.bin", c.connections)
			if c.change != nil {
				c.change(j, st)
			}
			if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			s := waitStatus(t, e, j, func(s *job.EngineStatus) bool {
				return isDone(s) || strings.HasSuffix(s.Notice, retryingNotice)
			})
			switch {
			case c.want == job.StatusCompleted:
				mustComplete(t, s, content)
			case c.want == "" && isDone(s), c.want != "" && s.Status != c.want:
				t.Fatalf("%+v", s)
			}
			if err := e.Cancel(context.Background(), j); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Servers whose answers to further requests cannot be used while they send the file itself without problems.
func TestUnusableAnswersToFurtherConnections(t *testing.T) {
	content := randomBytes(t, 4<<20)
	const perSecond = 1 << 20
	for name, handler := range map[string]func(n int32, w http.ResponseWriter, r *http.Request){
		"every server behind the address has its own ETag": func(n int32, w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", fmt.Sprintf(`"%d"`, n%2))
			serve(w, r, content, perSecond)
		},
		"the date is always the current time": func(n int32, w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			p := &paced{ResponseWriter: w, perSecond: perSecond, done: r.Context().Done(), began: time.Now()}
			http.ServeContent(p, r, "", time.Now(), bytes.NewReader(content))
		},
		"the range is not named": func(n int32, w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content[:1000])
				return
			}
			serve(w, r, content, perSecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var requests, whole atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "" {
					whole.Add(1)
				}
				handler(requests.Add(1), w, r)
			}))
			defer srv.Close()
			e, _ := testEngine()
			mustComplete(t, download(t, e, multiJob("job_odd", srv.URL+"/f.bin", 4), t.TempDir()), content)
			if whole.Load() != 1 {
				t.Fatalf("the download started over %d times", whole.Load()-1)
			}
		})
	}
}

// stuck sends the first bytes of an answer and then nothing until the client goes away.
type stuck struct {
	http.ResponseWriter
	left int64
	done <-chan struct{}
}

func (s *stuck) Write(b []byte) (int, error) {
	n := int(min(int64(len(b)), s.left))
	s.left -= int64(n)
	if _, err := s.ResponseWriter.Write(b[:n]); err != nil || n == len(b) {
		return n, err
	}
	s.ResponseWriter.(http.Flusher).Flush()
	<-s.done
	return n, io.ErrShortWrite
}

// serveStart sends only the first bytes of every answer and then nothing more, so that a test can interrupt a
// download that is certainly not complete yet, however slow this machine is.
func serveStart(w http.ResponseWriter, r *http.Request, content []byte, bytes int64) {
	serve(&stuck{ResponseWriter: w, left: bytes, done: r.Context().Done()}, r, content, 0)
}

// A server without ETag that ignores If-Range: only the date tells that the file was replaced by one of the same size.
func TestFileReplacedBySameSizeIsNoticedByItsDate(t *testing.T) {
	for _, connections := range []int{1, 4} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			before, after := randomBytes(t, 3<<20), randomBytes(t, 3<<20)
			var replaced atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				content, date := before, "Mon, 01 Jun 2026 10:00:00 GMT"
				if replaced.Load() {
					content, date = after, "Tue, 02 Jun 2026 10:00:00 GMT"
				}
				w.Header().Set("Last-Modified", date)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Type", "application/octet-stream")
				r.Header.Del("If-Range")
				if !replaced.Load() {
					// No answer is complete before the file is replaced, however slow this machine is.
					w = &stuck{ResponseWriter: w, left: (3 << 20) / 2 / int64(connections), done: r.Context().Done()}
				}
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
			}))
			defer srv.Close()
			e, st := testEngine()
			j := multiJob("job_date", srv.URL+"/f.bin", connections)
			j.WorkDir = t.TempDir()
			if _, err := e.Start(context.Background(), j, j.WorkDir); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, e, j, func(*job.EngineStatus) bool { return st.get(j.ID).VerifiedBytes > 512<<10 })
			_ = e.Pause(context.Background(), j)
			replaced.Store(true)
			if err := e.Resume(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			mustComplete(t, waitStatus(t, e, j, isDone), after)
		})
	}
}

// A part that cannot be continued must not be requested again and again without a pause.
func TestPartOfAFileThatCannotBeContinued(t *testing.T) {
	content := randomBytes(t, 1<<20)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", 256<<10-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[:256<<10])
	}))
	defer srv.Close()
	e, _ := testEngine()
	s := download(t, e, testJob("job_part", srv.URL+"/f.bin"), t.TempDir())
	if s.Status != job.StatusFailed || requests.Load() != int32(e.defaultMaxAttempts) {
		t.Fatalf("%s after %d requests: %s", s.Status, requests.Load(), s.Error)
	}
}

// The length is never announced and the connection breaks. The rest then comes as "bytes N-M/*", which says how far an
// answer goes but not whether the file ends there.
func TestRestOfAFileOfUnknownLength(t *testing.T) {
	content := randomBytes(t, 1<<20)
	for name, cut := range map[string]int{"in parts": 0, "an answer breaks off": 50 << 10} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"content"`)
				w.Header().Set("Accept-Ranges", "bytes")
				n := requests.Add(1)
				if n == 1 {
					w.(http.Flusher).Flush() // chunked
					_, _ = w.Write(content[:300<<10])
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
				from, _ := strconv.Atoi(strings.Trim(r.Header.Get("Range"), "bytes=-"))
				if from >= len(content) {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				to := min(from+300<<10, len(content))
				conn, buf, _ := w.(http.Hijacker).Hijack()
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nETag: \"content\"\r\nContent-Range: bytes %d-%d/*\r\nConnection: close\r\n\r\n", from, to-1)
				if n == 2 && cut > 0 {
					to = from + cut
				}
				_, _ = buf.Write(content[from:to])
				_ = buf.Flush()
				_ = conn.Close()
			}))
			defer srv.Close()
			e, _ := testEngine()
			mustComplete(t, download(t, e, testJob("job_unknown", srv.URL+"/f.bin"), t.TempDir()), content)
		})
	}
}

// lockedStore cannot save, or fails to read once.
type lockedStore struct {
	*memStore
	locked, readFails atomic.Bool
}

func (s *lockedStore) SaveHTTPCheckpoint(ctx context.Context, cp *job.HTTPCheckpoint, rows []job.HTTPCheckpointSegment) error {
	if s.locked.Load() {
		return errors.New("database is locked")
	}
	return s.memStore.SaveHTTPCheckpoint(ctx, cp, rows)
}

func (s *lockedStore) GetHTTPCheckpoint(ctx context.Context, id string) (*job.HTTPCheckpoint, []job.HTTPCheckpointSegment, error) {
	if s.readFails.CompareAndSwap(true, false) {
		return nil, nil, errors.New("disk I/O error")
	}
	return s.memStore.GetHTTPCheckpoint(ctx, id)
}

// The partial file is gone, its checkpoint is not, and the database cannot be written while the download starts over.
// The old checkpoint must never vouch for the new, still empty file.
func TestOldCheckpointIsNotTrustedForANewFile(t *testing.T) {
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, etag: `"old"`, hold: 768 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, mem := testEngine()
	j, dir := multiJob("job_old", srv.URL+"/f.bin", 4), t.TempDir()
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(*job.EngineStatus) bool { return mem.get(j.ID).VerifiedBytes > 2<<20 })
	e.Shutdown()
	fs.setHold(0)
	if err := os.Remove(mem.get(j.ID).StagingPath); err != nil {
		t.Fatal(err)
	}
	st := &lockedStore{memStore: mem}
	st.locked.Store(true)
	second := New(st)
	second.defaultRetryWait = 50 * time.Millisecond
	if _, err := second.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	second.Shutdown()
	st.locked.Store(false)
	mustComplete(t, download(t, New(st), j, dir), content)
}

func TestUnreadableCheckpointDoesNotThrowThePartAway(t *testing.T) {
	content := randomBytes(t, 2<<20)
	fs := &fileServer{content: content, etag: `"r"`, abortAfter: 1 << 20}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, mem := testEngine()
	st := &lockedStore{memStore: mem}
	e.store = st
	j := testJob("job_read", srv.URL+"/f.bin")
	j.NetworkPolicy.RetryPolicy.MaxAttempts = 1
	dir := t.TempDir()
	if s := download(t, e, j, dir); s.Status != job.StatusFailed {
		t.Fatalf("%+v", s)
	}
	j.NetworkPolicy.RetryPolicy.MaxAttempts = 0
	st.readFails.Store(true)
	mustComplete(t, download(t, e, j, dir), content)
	if last := fs.headers()[len(fs.headers())-1].Get("Range"); last == "" {
		t.Fatal("the part was downloaded again")
	}
}

func TestRetryAfterIsRespected(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		first := len(times) == 1
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serve(w, r, []byte("hello"), 0)
	}))
	defer srv.Close()
	e, _ := testEngine()
	j := testJob("job_after", srv.URL+"/f.bin")
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.Notice != "" })
	if s.Status != job.StatusDownloading || s.Error != "" || s.Notice != "The server reported an error (503)."+retryingNotice {
		t.Fatalf("while waiting: %+v", s)
	}
	s = waitStatus(t, e, j, isDone)
	mustComplete(t, s, []byte("hello"))
	if s.Notice != "" || len(times) != 2 || times[1].Sub(times[0]) < time.Second {
		t.Fatalf("notice %q, requests at %v", s.Notice, times)
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"": 0, "soon": 0, "-5": 0, "7": 7 * time.Second, "99999999999999": 30 * 24 * time.Hour,
		"Fri, 25 Dec 2026 10:00:30 GMT": 30 * time.Second, "Fri, 25 Dec 2026 09:00:00 GMT": 0, "Sat, 26 Dec 2026 10:00:00 GMT": 24 * time.Hour,
	} {
		if got := retryAfter(http.Header{"Retry-After": {v}}, now); got != want {
			t.Errorf("Retry-After %q = %s, want %s", v, got, want)
		}
	}
	if got := waitUntil(now.Add(2*time.Hour), now); got != "The server asks to wait until 12:00. Press Retry then." {
		t.Error(got)
	}
	if got := waitUntil(now.Add(20*time.Hour), now); got != "The server asks to wait until 06:00 on 26 December. Press Retry then." {
		t.Error(got)
	}
}

// A pause that is too long to wait for is the user's decision.
func TestLongRetryAfterFailsWithTheTime(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	e, _ := testEngine()
	s := download(t, e, testJob("job_later", srv.URL+"/f.bin"), t.TempDir())
	if s.Status != job.StatusFailed || !strings.HasPrefix(s.Error, "The server asks to wait until ") || requests.Load() != 1 {
		t.Fatalf("%d requests, %+v", requests.Load(), s)
	}
}

// With the proxy mode "system", downloads use the proxy Windows names.
func TestSystemProxyIsUsed(t *testing.T) {
	var asked atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.URL.String()) // a proxy receives the absolute address
		serve(w, r, []byte("through the proxy"), 0)
	}))
	defer proxy.Close()
	address, _ := url.Parse(proxy.URL)
	old := systemProxy
	systemProxy = func(*http.Request) (*url.URL, error) { return address, nil }
	defer func() { systemProxy = old }()
	e, _ := testEngine()
	j := testJob("job_system_proxy", "http://no-such-host.invalid/file.txt")
	j.NetworkPolicy.Proxy = networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem}
	mustComplete(t, download(t, e, j, t.TempDir()), []byte("through the proxy"))
	if asked.Load() != j.Source {
		t.Fatalf("the proxy was asked for %v", asked.Load())
	}
}

// brokenLine serves content, but the connection is lost after half of it and then again for the next losses requests.
func brokenLine(t *testing.T, content []byte, losses int32) (*httptest.Server, *atomic.Int32) {
	requests := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n := requests.Add(1); {
		case n == 1:
			w.Header().Set("ETag", `"content"`)
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = w.Write(content[:len(content)/2])
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond) // lost data that has not been read yet would be lost with the connection
			hangUp(w)
		case n <= 1+losses:
			hangUp(w)
		default:
			serve(w, r, content, 0)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, requests
}

func TestLostConnectionIsWaitedFor(t *testing.T) {
	for _, connections := range []int{1, 3} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 2<<20)
			srv, requests := brokenLine(t, content, 9) // far more than defaultMaxAttempts
			e, _ := testEngine()
			e.defaultRetryWait = 2 * time.Millisecond
			j := multiJob("job_lost", srv.URL+"/f.bin", connections)
			if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.Notice == reconnectingNotice && s.SpeedBytesPerSecond == 0 })
			s := waitStatus(t, e, j, isDone)
			mustComplete(t, s, content)
			if s.Notice != "" || requests.Load() < 11 {
				t.Fatalf("%d requests, %+v", requests.Load(), s)
			}
		})
	}
}

func TestLostConnectionIsNotWaitedForEndlessly(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 1<<20)

	srv, _ := brokenLine(t, content, 1<<20)
	e, st := testEngine()
	e.outageLimit = 200 * time.Millisecond
	j := testJob("job_gone", srv.URL+"/f.bin")
	dir := t.TempDir()
	if s := download(t, e, j, dir); s.Status != job.StatusFailed || s.Error != "The network connection was lost."+keptNotice {
		t.Fatalf("%+v", s)
	}
	if cp := st.get(j.ID); cp.VerifiedBytes == 0 {
		t.Fatal("what was downloaded must be kept for a retry")
	}

	// A limit for the number of attempts that the user set applies to a lost connection as well.
	srv, requests := brokenLine(t, content, 1<<20)
	e, _ = testEngine()
	j = testJob("job_limit3", srv.URL+"/f.bin")
	j.NetworkPolicy.RetryPolicy.MaxAttempts = 3
	if s := download(t, e, j, t.TempDir()); s.Status != job.StatusFailed || requests.Load() != 3 {
		t.Fatalf("%d requests, %+v", requests.Load(), s)
	}
}

// Without a network even a download that has not begun yet waits, for example when Windows starts before the Wi-Fi.
func TestDownloadWaitsForANetwork(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 1<<20)
	var offline atomic.Bool
	offline.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			hangUp(w)
			return
		}
		serve(w, r, content, 0)
	}))
	defer srv.Close()
	e, _ := testEngine()
	e.offline = offline.Load
	e.defaultRetryWait = time.Millisecond
	e.outageLimit = time.Millisecond // does not count while there is no network at all
	j := testJob("job_offline", srv.URL+"/f.bin")
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.Notice == offlineNotice })
	time.Sleep(300 * time.Millisecond)
	if s, _ := e.Status(context.Background(), j); s.Status != job.StatusDownloading {
		t.Fatalf("gave up without a network: %+v", s)
	}
	offline.Store(false)
	mustComplete(t, waitStatus(t, e, j, isDone), content)

	// The next attempt follows as soon as the network is back, not after the full wait.
	began := time.Now()
	if back, ok := e.pause(context.Background(), time.Hour, true); !back || !ok || time.Since(began) > 2*networkPoll {
		t.Fatalf("back=%v ok=%v after %s", back, ok, time.Since(began))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := e.pause(ctx, time.Hour, true); ok {
		t.Fatal("a stopped download must not wait")
	}
}

// While it waits, a download that was resumed shows what it already has.
func TestProgressIsShownWithoutANetwork(t *testing.T) {
	content := randomBytes(t, 2<<20)
	var offline atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			hangUp(w)
			return
		}
		serveStart(w, r, content, 600<<10)
	}))
	defer srv.Close()
	e, _ := testEngine()
	e.offline = offline.Load
	j := testJob("job_shown", srv.URL+"/f.bin")
	j.WorkDir = t.TempDir()
	if _, err := e.Start(context.Background(), j, j.WorkDir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes > 512<<10 })
	_ = e.Pause(context.Background(), j)
	offline.Store(true)
	if err := e.Resume(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	defer e.Shutdown()
	s := waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.Notice == offlineNotice })
	if s.CompletedBytes <= 512<<10 || s.TotalBytes != int64(len(content)) {
		t.Fatalf("%+v", s)
	}
}

// A device on a cable of its own: there is no way to the internet, but the server did answer.
func TestCertificateProblemIsNotAMissingNetwork(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	defer srv.Close()
	e, _ := testEngine()
	e.offline = func() bool { return true }
	if s := download(t, e, testJob("job_cert", srv.URL+"/f.bin"), t.TempDir()); s.Status != job.StatusFailed || !strings.Contains(s.Error, "certificate") {
		t.Fatalf("%+v", s)
	}
}

// The time in which a silent server is waited for counts as time without a connection.
func TestOutageLimitIncludesTheAttempts(t *testing.T) {
	content := randomBytes(t, 2<<20)
	var silent atomic.Bool
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if silent.Load() {
			requests.Add(1)
			<-r.Context().Done()
			return
		}
		serveStart(w, r, content, 600<<10)
	}))
	defer srv.Close()
	e, _ := testEngine()
	e.offline = func() bool { return false }
	e.outageLimit = 1500 * time.Millisecond
	j, dir := testJob("job_silent", srv.URL+"/f.bin"), t.TempDir()
	j.NetworkPolicy.TimeoutPolicy.RequestTimeoutSeconds = 1
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes > 512<<10 })
	_ = e.Pause(context.Background(), j)
	silent.Store(true)
	// One attempt asks the server twice at most (recorded address, then the link) and takes at least a second.
	if s := download(t, e, j, dir); s.Status != job.StatusFailed || requests.Load() > 6 {
		t.Fatalf("%d requests, %+v", requests.Load(), s)
	}
}

// A server that cannot continue a download costs the whole file again after every interruption.
func TestServerThatCannotContinueIsNotAskedForever(t *testing.T) {
	for _, c := range []struct {
		name, acceptRanges string
		requests           int32
	}{
		{"says nothing about ranges", "", 7}, // only the second request shows it, and its answer is not used
		{"says that it has no ranges", "none", 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 1<<20)
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if c.acceptRanges != "" {
					w.Header().Set("Accept-Ranges", c.acceptRanges)
				}
				w.Header().Set("ETag", `"content"`)
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				_, _ = w.Write(content[:512<<10])
				panic(http.ErrAbortHandler)
			}))
			defer srv.Close()
			e, _ := testEngine()
			e.defaultRetryWait = time.Millisecond
			s := download(t, e, multiJob("job_endless", srv.URL+"/f.bin", 4), t.TempDir())
			if s.Status != job.StatusFailed || s.Error != "The connection keeps breaking, and this server does not allow a download to be continued." || requests.Load() != c.requests {
				t.Fatalf("%d requests, %+v", requests.Load(), s)
			}
		})
	}
}

func TestWebPageInsteadOfTheFile(t *testing.T) {
	const page = "<!DOCTYPE html><html><body>Please sign in</body></html>"
	const zip = "PK\x03\x04\x14\x00\x00\x00\x08\x00binary\x00\x01\x02\x03"
	for _, c := range []struct{ name, link, disposition, body, wantFile string }{
		{"page for a link to a file", "/files/setup.zip", "", page, ""},
		{"short text for a link to a file", "/files/setup.zip", "", "Link expired", ""},
		{"page with a byte order mark", "/files/data.csv", "", "\ufeff\n" + page, ""},
		{"text file with the wrong type", "/files/data.csv", "", "id;name\n1;x\n", "data.csv"},
		{"picture made of text with the wrong type", "/files/logo.svg", "", "<!-- Generator --><svg xmlns='x'/>", "logo.svg"},
		{"file without a name", "/files/setup.zip", "attachment", "text", "setup.zip"},
		{"file with the wrong type", "/files/setup.zip", "", zip, "setup.zip"},
		{"file from a program on the server, with the wrong type", "/get.php?id=5", "", zip, "get.zip"},
		{"page for a link to a page", "/article", "", page, "article.html"},
		{"page that is meant to be a file", "/files/setup.zip", `attachment; filename="report.html"`, page, "report.html"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if c.disposition != "" {
					w.Header().Set("Content-Disposition", c.disposition)
				}
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			e, _ := testEngine()
			dir := t.TempDir()
			s := download(t, e, testJob("job_page", srv.URL+c.link), dir)
			if c.wantFile == "" {
				if s.Status != job.StatusFailed || s.Error != errWebPage.Error() {
					t.Fatalf("%+v", s)
				}
				if left, _ := os.ReadDir(dir); len(left) != 0 {
					t.Fatalf("left behind: %v", left)
				}
				return
			}
			mustComplete(t, s, []byte(c.body))
			if filepath.Base(s.OutputPath) != c.wantFile {
				t.Fatalf("saved as %s", filepath.Base(s.OutputPath))
			}
		})
	}
}

// The sign-in page of a hotel network or of a site whose link expired must not replace what is already downloaded.
func TestWebPageDuringADownloadKeepsWhatIsThere(t *testing.T) {
	for _, connections := range []int{1, 3} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 4<<20)
			var page, back atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if page.Load() {
					w.Header().Set("Content-Type", "text/html")
					_, _ = w.Write([]byte("<html>Welcome to our Wi-Fi</html>"))
					return
				}
				if back.Load() {
					serve(w, r, content, 0)
					return
				}
				serveStart(w, r, content, 5<<18)
			}))
			defer srv.Close()
			e, st := testEngine()
			j := multiJob("job_portal", srv.URL+"/download?id=7", connections)
			dir := t.TempDir()
			if _, err := e.Start(context.Background(), j, dir); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 1<<20 })
			_ = e.Pause(context.Background(), j)
			before := st.get(j.ID)
			page.Store(true)
			if s := download(t, e, j, dir); s.Status != job.StatusFailed || s.Error != errWebPage.Error()+keptNotice {
				t.Fatalf("%+v", s)
			}
			after := st.get(j.ID)
			if before.VerifiedBytes == 0 || after.VerifiedBytes != before.VerifiedBytes || after.ETag != before.ETag {
				t.Fatalf("checkpoint before %+v, after %+v", before, after)
			}
			back.Store(true)
			page.Store(false)
			mustComplete(t, download(t, e, j, dir), content)
		})
	}
}

// A log file that the server calls a web page has grown: that is a new version, not a sign-in page.
func TestTextFileCalledAPageCanStartOver(t *testing.T) {
	before := bytes.Repeat([]byte("2026-01-01 a line\n"), 120000)
	after := append(bytes.Clone(before), "one more\n"...)
	var grown atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, tag := before, `"1"`
		if grown.Load() {
			content, tag = after, `"2"`
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("ETag", tag)
		if grown.Load() {
			serve(w, r, content, 0)
			return
		}
		serveStart(w, r, content, 600<<10)
	}))
	defer srv.Close()
	e, _ := testEngine()
	j, dir := testJob("job_log", srv.URL+"/server.log"), t.TempDir()
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes > 512<<10 })
	_ = e.Pause(context.Background(), j)
	grown.Store(true)
	mustComplete(t, download(t, e, j, dir), after)
}

func TestConnectionLostRightAfterTheHeaders(t *testing.T) {
	content := append([]byte("PK\x03\x04"), randomBytes(t, 100000)...)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		if requests.Add(1) == 1 {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	e, _ := testEngine()
	mustComplete(t, download(t, e, testJob("job_early", srv.URL+"/a.zip"), t.TempDir()), content)
}

// The address behind the link was made for one visit (signed, or a mirror that broke). The link itself leads to a new one.
func TestBrokenAddressIsReplacedThroughTheLink(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusBadGateway} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 3<<20)
			var visit atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/link":
					http.Redirect(w, r, fmt.Sprintf("/visit/%d", visit.Load()), http.StatusFound)
				case "/visit/1":
					serve(w, r, content, 0)
				case fmt.Sprintf("/visit/%d", visit.Load()):
					serveStart(w, r, content, 5<<18)
				default:
					w.WriteHeader(status)
				}
			}))
			defer srv.Close()
			e, _ := testEngine()
			j, dir := testJob("job_signed", srv.URL+"/link"), t.TempDir()
			if _, err := e.Start(context.Background(), j, dir); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes > 1<<20 })
			_ = e.Pause(context.Background(), j)
			visit.Add(1)
			mustComplete(t, download(t, e, j, dir), content)
		})
	}
}

func TestDownloadedFileIsNotDownloadedAgain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("no request expected") }))
	defer srv.Close()
	content := []byte("0123456789")
	dir := t.TempDir()
	staging := filepath.Join(dir, "done.bin"+partSuffix)
	if err := os.WriteFile(strings.TrimSuffix(staging, partSuffix), content, 0o644); err != nil {
		t.Fatal(err)
	}
	e, st := testEngine()
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_there", ContentLength: 10, VerifiedBytes: 10, StagingPath: staging, RangeSupported: true, ETag: `"e"`}, nil)
	mustComplete(t, download(t, e, testJob("job_there", srv.URL+"/done.bin"), dir), content)
}

// Sites set a cookie on the way to the file and send visitors without it in circles.
func TestCookiesSetOnTheWayAreSentBack(t *testing.T) {
	var seen atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Cookie"))
		if c, err := r.Cookie("visit"); err != nil || c.Value != "1" {
			http.SetCookie(w, &http.Cookie{Name: "visit", Value: "1", Path: "/"})
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
			return
		}
		serve(w, r, []byte("hello"), 0)
	}))
	defer srv.Close()
	e, _ := testEngine()
	mustComplete(t, download(t, e, testJob("job_cookie", srv.URL+"/f.bin"), t.TempDir()), []byte("hello"))

	// Cookies the user entered are sent exactly as entered.
	j := testJob("job_own_cookie", srv.URL+"/f.bin")
	j.NetworkPolicy.HTTPHeaders = []networkpolicy.HTTPHeader{{Name: "Cookie", Sensitive: true}}
	j.SetRuntimeNetworkPolicy(&networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy, HeaderValues: map[string]string{"cookie": "visit=1; own=2"}})
	mustComplete(t, download(t, e, j, t.TempDir()), []byte("hello"))
	if seen.Load() != "visit=1; own=2" {
		t.Fatalf("cookies sent: %q", seen.Load())
	}
}

// slowStore announces every save and takes its time.
type slowStore struct {
	*memStore
	saving chan struct{}
}

func (s *slowStore) SaveHTTPCheckpoint(ctx context.Context, cp *job.HTTPCheckpoint, rows []job.HTTPCheckpointSegment) error {
	select {
	case s.saving <- struct{}{}:
	default:
	}
	time.Sleep(50 * time.Millisecond)
	return s.memStore.SaveHTTPCheckpoint(ctx, cp, rows)
}

func TestCancelDuringTheStartGivesTheConnectionBack(t *testing.T) {
	content := randomBytes(t, 4<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serve(w, r, content, 1<<20) }))
	defer srv.Close()
	_, mem := testEngine()
	st := &slowStore{memStore: mem, saving: make(chan struct{})}
	e := New(st)
	j := multiJob("job_quick", srv.URL+"/f.bin", 4)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	<-st.saving // the server has answered, the connections are not at work yet
	_ = e.Cancel(context.Background(), j)
	e.conns.mu.Lock()
	defer e.conns.mu.Unlock()
	if e.conns.open != 0 {
		t.Fatalf("%d connections count as open although nothing runs", e.conns.open)
	}
}

func TestResumeAfterAPauseThatGaveUpWaiting(t *testing.T) {
	content := randomBytes(t, 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serve(w, r, content, 0) }))
	defer srv.Close()
	asked, answer := make(chan struct{}, 10), make(chan struct{})
	old := systemProxy
	t.Cleanup(func() { systemProxy = old })
	systemProxy = func(*http.Request) (*url.URL, error) {
		asked <- struct{}{}
		<-answer // Windows does not say which proxy to use and cannot be interrupted
		return nil, nil
	}
	e, _ := testEngine()
	e.stopTimeout = 50 * time.Millisecond
	j := testJob("job_stuck", srv.URL+"/f.bin")
	j.WorkDir = t.TempDir()
	j.NetworkPolicy.Proxy = networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem}
	if _, err := e.Start(context.Background(), j, j.WorkDir); err != nil {
		t.Fatal(err)
	}
	<-asked
	_ = e.Pause(context.Background(), j)
	if err := e.Resume(context.Background(), j); err == nil {
		t.Fatal("Resume did nothing and did not say so")
	}
	close(answer)
	e.stopTimeout = 10 * time.Second
	if err := e.Resume(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	mustComplete(t, waitStatus(t, e, j, isDone), content)
}

func TestConnectionBudget(t *testing.T) {
	b := newConnBudget()
	for i := range maxHostConnections {
		if !b.acquire("a", false) {
			t.Fatalf("connection %d refused", i)
		}
	}
	if b.acquire("a", false) || !b.acquire("a", true) || !b.acquire("b", false) {
		t.Fatal("the limit is per host, and a download may always use one connection")
	}
	b.release("a")
	b.release("a")
	if !b.acquire("a", false) {
		t.Fatal("a released connection must be usable again")
	}
	for i := b.open; i < maxOpenConnections; i++ {
		if !b.acquire(strconv.Itoa(i), false) {
			t.Fatalf("connection %d refused", i)
		}
	}
	if b.acquire("c", false) || !b.acquire("c", true) {
		t.Fatal("the limit for all hosts together")
	}
}

func TestDownloadsShareTheConnectionsOfAServer(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 24<<20)
	var active, most atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		serve(w, r, content, 2<<20)
	}))
	defer srv.Close()
	e, _ := testEngine()
	var wg sync.WaitGroup
	for i := range 3 {
		dir := t.TempDir()
		wg.Go(func() {
			j := multiJob(fmt.Sprintf("job_share_%d", i), srv.URL+"/f.bin", 16)
			if _, err := e.Start(context.Background(), j, dir); err != nil {
				t.Error(err)
				return
			}
			s := waitStatus(t, e, j, isDone)
			if got, err := os.ReadFile(s.OutputPath); err != nil || !bytes.Equal(got, content) {
				t.Errorf("%+v %v", s, err)
			}
		})
	}
	wg.Wait()
	// Each download may exceed the limit with one connection, and the server notices the end of one a little later.
	if n := most.Load(); n < maxHostConnections/2 || n > maxHostConnections+6 {
		t.Fatalf("%d connections at the same time", n)
	}
	if e.conns.open != 0 || len(e.conns.perHost) != 0 {
		t.Fatalf("connections still counted: %+v", e.conns)
	}
}

func TestSpeedDropsToZeroWithoutData(t *testing.T) {
	tr := newTransfer(testJob("job_speed", "http://h/f"), t.TempDir())
	tr.state, tr.total, tr.done, tr.speed, tr.sampleAt = job.StatusDownloading, 100, 50, 10, time.Now()
	if s := tr.status(); s.SpeedBytesPerSecond != 10 || s.ETASeconds != 5 {
		t.Fatalf("%+v", s)
	}
	tr.sampleAt = time.Now().Add(-silentAfter - time.Second)
	if s := tr.status(); s.SpeedBytesPerSecond != 0 || s.ETASeconds != 0 {
		t.Fatalf("%+v", s)
	}
}

// Changing the limit of a Job that was paused before the application was restarted is not an error: the limit is part
// of the policy the Job is resumed with.
func TestLimitOfAJobWithoutATransfer(t *testing.T) {
	e, _ := testEngine()
	if err := e.SetDownloadLimit(context.Background(), testJob("job_unknown", "http://h/f"), 5); err != nil {
		t.Fatal(err)
	}
}

// Until the server has answered, a started download reports the part that is already there: the user is asked before a
// cancel deletes it.
func TestKeptPartIsKnownUntilTheServerAnswers(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 1000)
	answer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-answer
		serve(w, r, content, 0)
	}))
	defer srv.Close()
	e, _ := testEngine()
	j := multiJob("job_kept", srv.URL+"/f.bin", 1)
	j.CompletedBytes, j.TotalBytes = 400, 1000
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	st, err := e.Status(context.Background(), j)
	if err != nil || st.CompletedBytes != 400 || st.TotalBytes != 1000 || st.Progress != 40 {
		t.Errorf("status %+v, %v", st, err)
	}
	close(answer)
	mustComplete(t, waitStatus(t, e, j, isDone), content)
}

// The download times do not pause what would begin again afterwards.
func TestPauseLosesProgress(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		server *fileServer
		want   bool
	}{
		"can continue":          {&fileServer{etag: `"v1"`}, false},
		"version is not known":  {&fileServer{}, false}, // pieces of the file are compared
		"no ranges":             {&fileServer{etag: `"v1"`, noRanges: true}, true},
		"only says that it can": {&fileServer{etag: `"v1"`, fakeRanges: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.server.content = randomBytes(t, 1<<20)
			tc.server.hold = 256 << 10
			srv := httptest.NewServer(tc.server)
			defer srv.Close()
			e, _ := testEngine()
			j := multiJob("job_lossy", srv.URL+"/f.bin", 1)
			if e.PauseLosesProgress(j) {
				t.Error("before it was started")
			}
			if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			loaded := func(s *job.EngineStatus) bool { return s.CompletedBytes >= 256<<10 }
			waitStatus(t, e, j, loaded)
			if tc.server.fakeRanges { // it shows at the first attempt to continue
				if err := e.Pause(context.Background(), j); err != nil {
					t.Fatal(err)
				}
				if err := e.Resume(context.Background(), j); err != nil {
					t.Fatal(err)
				}
				for end := time.Now().Add(20 * time.Second); !e.PauseLosesProgress(j) && time.Now().Before(end); {
					time.Sleep(5 * time.Millisecond)
				}
			}
			if got := e.PauseLosesProgress(j); got != tc.want {
				t.Errorf("a pause loses the progress: %v, want %v", got, tc.want)
			}
			if err := e.Pause(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			if e.PauseLosesProgress(j) {
				t.Error("while it is paused")
			}
		})
	}
}
