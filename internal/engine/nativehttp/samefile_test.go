package nativehttp

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// begunDownload is a download of which a part is here when its link expires.
type begunDownload struct {
	e     *Engine
	store *memStore
	j     *job.Job
	dir   string
}

func beginDownload(t *testing.T, content []byte, connections int, part int64) *begunDownload {
	t.Helper()
	return beginDownloadFrom(t, &fileServer{content: content, etag: `"old"`, slow: true}, connections, part)
}

func beginDownloadFrom(t *testing.T, old *fileServer, connections int, part int64) *begunDownload {
	t.Helper()
	srv := httptest.NewServer(old)
	t.Cleanup(srv.Close)
	d := &begunDownload{j: multiJob("job_link", srv.URL+"/file.bin?until=noon", connections), dir: t.TempDir()}
	d.e, d.store = testEngine()
	if _, err := d.e.Start(context.Background(), d.j, d.dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d.e, d.j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= part })
	if err := d.e.Pause(context.Background(), d.j); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if cp := d.store.get(d.j.ID); cp.VerifiedBytes < part || cp.VerifiedBytes == cp.ContentLength {
		t.Fatalf("%d of %d bytes are here", cp.VerifiedBytes, cp.ContentLength)
	}
	return d
}

// with gives the download the link of another server and lets it run to its end.
func (d *begunDownload) with(t *testing.T, server http.Handler) *job.EngineStatus {
	t.Helper()
	srv := httptest.NewServer(server)
	defer srv.Close()
	d.j.Source = srv.URL + "/file.bin?until=midnight"
	if err := d.e.LinkReplaced(context.Background(), d.j.ID); err != nil {
		t.Fatal(err)
	}
	return download(t, d.e, d.j, d.dir)
}

// The new link leads to another server, which has the same file under another ETag.
func TestNewLinkContinuesTheDownload(t *testing.T) {
	for _, connections := range []int{1, 3} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 8<<20)
			d := beginDownload(t, content, connections, 2<<20)
			here := d.store.get(d.j.ID).VerifiedBytes
			other := &fileServer{content: content, etag: `"new"`}
			mustComplete(t, d.with(t, other), content)

			asked := other.headers()
			for i, h := range asked {
				if h.Get("Range") == "" {
					t.Errorf("request %d asks for the whole file", i)
				}
				if proof := h.Get("If-Range"); (i < 1) != (proof == "") || i >= 1 && proof != `"new"` {
					t.Errorf("request %d for %s has If-Range %q", i, h.Get("Range"), proof)
				}
			}
			if asked[1].Get("Range") != "bytes=0-65535" {
				t.Errorf("the beginning is not compared: %v", asked[1])
			}
			if connections == 1 {
				want := []string{fmt.Sprintf("bytes=%d-%d", here-comparedBytes, here-1), "bytes=0-65535"}
				for i := int64(1); i <= spreadPieces; i++ {
					at := here * i / (spreadPieces + 1)
					want = append(want, fmt.Sprintf("bytes=%d-%d", at, at+comparedBytes-1))
				}
				want = append(want, fmt.Sprintf("bytes=%d-", here))
				var got []string
				for _, h := range asked {
					got = append(got, h.Get("Range"))
				}
				if !slices.Equal(got, want) {
					t.Errorf("asked for %v, want %v", got, want)
				}
			}
		})
	}
}

// Whatever is behind a new link, what is already here stays until a link leads to the same file.
func TestWrongNewLinkCostsNothing(t *testing.T) {
	content := randomBytes(t, 8<<20)
	changed := func(at int) []byte {
		c := bytes.Clone(content)
		c[at]++
		return c
	}
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>This link has expired</html>"))
	})
	always := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { // the beginning, whatever it was asked for
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(content)-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content)
	})
	const different, stops = "The new link leads to a different file.", "The server of the new link does not let a download continue."
	for _, connections := range []int{1, 3} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			d := beginDownload(t, content, connections, 3<<20)
			before, rows, _ := d.store.GetHTTPCheckpoint(context.Background(), d.j.ID)
			part, err := os.ReadFile(before.StagingPath)
			if err != nil {
				t.Fatal(err)
			}
			pieces := downloadedPieces(before, rows, int64(len(part)), spreadPieces)
			if len(pieces) != 2+spreadPieces {
				t.Fatalf("compared are %v", pieces)
			}
			for _, c := range []struct {
				name   string
				server http.Handler
				want   string
			}{
				{"another file", &fileServer{content: randomBytes(t, len(content)), etag: `"new"`}, different},
				{"another beginning", &fileServer{content: changed(0), etag: `"new"`}, different},
				{"another end of the part", &fileServer{content: changed(int(pieces[0].to) - 1), etag: `"new"`}, different},
				{"another middle", &fileServer{content: changed(int(pieces[3].from)), etag: `"new"`}, different},
				{"the old ETag for another file", &fileServer{content: changed(0), etag: `"old"`}, different},
				{"a longer file", &fileServer{content: append(bytes.Clone(content), 1), etag: `"new"`}, different},
				{"a shorter file", &fileServer{content: content[:1000], etag: `"new"`}, different},
				{"a longer file without ranges", &fileServer{content: append(bytes.Clone(content), 1), etag: `"new"`, noRanges: true}, different},
				{"no ranges", &fileServer{content: content, etag: `"new"`, noRanges: true}, stops},
				{"ranges from another place", always, stops},
				{"a page", page, errWebPage.Error()},
				{"nothing", &fileServer{status: http.StatusNotFound}, "The file was not found on the server (404)."},
			} {
				if s := d.with(t, c.server); s.Status != job.StatusFailed || s.Error != c.want+keptNotice {
					t.Fatalf("%s: %+v", c.name, s)
				}
				after, rowsAfter, _ := d.store.GetHTTPCheckpoint(context.Background(), d.j.ID)
				after.EffectiveURL, after.UpdatedAt = before.EffectiveURL, before.UpdatedAt
				if !reflect.DeepEqual(after, before) || !reflect.DeepEqual(rowsAfter, rows) {
					t.Fatalf("%s: the checkpoint changed from %+v to %+v", c.name, before, after)
				}
				assertFile(t, before.StagingPath, part)
			}
			mustComplete(t, d.with(t, &fileServer{content: content, etag: `"new"`}), content)
		})
	}
}

// A server can send pieces for the comparison and still not let the download continue. That costs nothing either.
func TestNewLinkToAServerThatDoesNotContinue(t *testing.T) {
	content := randomBytes(t, 8<<20)
	answer := func(w http.ResponseWriter, r *http.Request, etag string) {
		(&fileServer{content: content, etag: etag}).ServeHTTP(w, r)
	}
	for name, server := range map[string]http.HandlerFunc{
		"everything when it has to make sure of the version": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-Range") != "" {
				r.Header.Del("Range")
			}
			answer(w, r, `"new"`)
		},
		"everything instead of the rest": func(w http.ResponseWriter, r *http.Request) {
			if !isComparison(r) {
				r.Header.Del("Range")
			}
			answer(w, r, `"new"`)
		},
		"the rest from a server with its own ETag": func(w http.ResponseWriter, r *http.Request) {
			if isComparison(r) {
				answer(w, r, `"new"`)
				return
			}
			r.Header.Del("If-Range")
			answer(w, r, `"another"`)
		},
		"no rest": func(w http.ResponseWriter, r *http.Request) {
			if isComparison(r) {
				answer(w, r, `"new"`)
				return
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		},
	} {
		for _, connections := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s, %d", name, connections), func(t *testing.T) {
				t.Parallel()
				d := beginDownload(t, content, connections, 3<<20)
				before := d.store.get(d.j.ID)
				part, err := os.ReadFile(before.StagingPath)
				if err != nil {
					t.Fatal(err)
				}
				srv := httptest.NewServer(server)
				defer srv.Close()
				d.j.Source = srv.URL + "/file.bin?until=midnight"
				if err := d.e.LinkReplaced(context.Background(), d.j.ID); err != nil {
					t.Fatal(err)
				}
				for try := range 2 { // the second time without a new link
					if s := download(t, d.e, d.j, d.dir); s.Status != job.StatusFailed || s.Error != newLinkStops+keptNotice {
						t.Fatalf("try %d: %+v", try, s)
					}
					if here := d.store.get(d.j.ID).VerifiedBytes; here != before.VerifiedBytes {
						t.Fatalf("try %d: %d bytes are here, before %d", try, here, before.VerifiedBytes)
					}
					assertFile(t, before.StagingPath, part)
				}
				right := &fileServer{content: content, etag: `"right"`}
				mustComplete(t, d.with(t, right), content)
				for i, h := range right.headers() {
					if h.Get("Range") == "" {
						t.Errorf("request %d asks for the whole file", i)
					}
				}
			})
		}
	}
}

// The server continues, breaks the connection and then sends the whole file. It names no version, so each try compares.
func TestNewLinkToAServerThatStopsContinuing(t *testing.T) {
	content := randomBytes(t, 8<<20)
	for name, later := range map[string]struct {
		header string // deleted from every later request
		from   []byte
		want   string
	}{
		"everything instead of a piece": {"Range", content, newLinkStops},
		"another file":                  {"", randomBytes(t, len(content)), "The new link leads to a different file."},
	} {
		for _, connections := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s, %d", name, connections), func(t *testing.T) {
				t.Parallel()
				d := beginDownload(t, content, connections, 3<<20)
				before := d.store.get(d.j.ID).VerifiedBytes
				var broken atomic.Bool
				s := d.with(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if broken.Load() {
						r.Header.Del(later.header)
						(&fileServer{content: later.from}).ServeHTTP(w, r)
						return
					}
					fs := &fileServer{content: content}
					if !isComparison(r) {
						broken.Store(true)
						fs.abortAfter = 300 << 10
					}
					fs.ServeHTTP(w, r)
				}))
				if s.Status != job.StatusFailed || s.Error != later.want+keptNotice {
					t.Fatalf("%+v", s)
				}
				if here := d.store.get(d.j.ID).VerifiedBytes; here < before {
					t.Fatalf("%d bytes are here, before %d", here, before)
				}
				right := &fileServer{content: content, etag: `"right"`}
				mustComplete(t, d.with(t, right), content)
				for i, h := range right.headers() {
					if h.Get("Range") == "" {
						t.Errorf("request %d asks for the whole file", i)
					}
				}
			})
		}
	}
}

// A pause between the comparison and the rest of the file must not end the protection of what is here.
func TestPauseBeforeANewLinkContinues(t *testing.T) {
	content := randomBytes(t, 8<<20)
	for _, connections := range []int{1, 3} {
		t.Run(strconv.Itoa(connections), func(t *testing.T) {
			t.Parallel()
			d := beginDownload(t, content, connections, 3<<20)
			before := d.store.get(d.j.ID).VerifiedBytes
			asked := make(chan struct{}, 8)
			var paused atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !isComparison(r) {
					if !paused.Load() {
						asked <- struct{}{}
						<-r.Context().Done()
						return
					}
					r.Header.Del("Range")
				}
				(&fileServer{content: content, etag: `"new"`}).ServeHTTP(w, r)
			}))
			defer srv.Close()
			d.j.Source = srv.URL + "/file.bin"
			if err := d.e.LinkReplaced(context.Background(), d.j.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := d.e.Start(context.Background(), d.j, d.dir); err != nil {
				t.Fatal(err)
			}
			<-asked
			if err := d.e.Pause(context.Background(), d.j); err != nil {
				t.Fatal(err)
			}
			paused.Store(true)
			if s := download(t, d.e, d.j, d.dir); s.Status != job.StatusFailed || s.Error != newLinkStops+keptNotice {
				t.Fatalf("%+v", s)
			}
			if here := d.store.get(d.j.ID).VerifiedBytes; here != before {
				t.Fatalf("%d bytes are here, before %d", here, before)
			}
			mustComplete(t, d.with(t, &fileServer{content: content, etag: `"right"`}), content)
		})
	}
}

// isComparison tells the request for a compared piece from the one for the rest of the file.
func isComparison(r *http.Request) bool {
	from, to, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
	first, _ := strconv.ParseInt(from, 10, 64)
	last, err := strconv.ParseInt(to, 10, 64)
	return err == nil && last-first < comparedBytes
}

// The old server could not continue the download. Another one can.
func TestNewLinkAfterAServerWithoutRanges(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 8<<20)
	d := beginDownloadFrom(t, &fileServer{content: content, etag: `"old"`, slow: true, noRanges: true}, 3, 3<<20)
	wrong := &fileServer{content: randomBytes(t, len(content)), etag: `"new"`}
	if s := d.with(t, wrong); s.Status != job.StatusFailed || s.Error != "The new link leads to a different file."+keptNotice {
		t.Fatalf("%+v", s)
	}
	right := &fileServer{content: content, etag: `"new"`}
	mustComplete(t, d.with(t, right), content)
	for i, h := range right.headers() {
		if h.Get("Range") == "" {
			t.Errorf("request %d asks for the whole file", i)
		}
	}
}

// As long as hardly anything is here, a new link may begin anew.
func TestNewLinkBeginsAnew(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 4<<20)
	d := beginDownload(t, content, 1, 64<<10)
	if here := d.store.get(d.j.ID).VerifiedBytes; here >= worthwhile {
		t.Skipf("%d bytes are already here", here)
	}
	mustComplete(t, d.with(t, &fileServer{content: content, etag: `"new"`, noRanges: true}), content)
}

func TestNewLinkForADownloadThatNeverBegan(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 1<<20)
	d := &begunDownload{dir: t.TempDir()}
	d.e, d.store = testEngine()
	gone := httptest.NewServer(&fileServer{status: http.StatusForbidden})
	defer gone.Close()
	d.j = testJob("job_link", gone.URL+"/old.bin")
	if s := download(t, d.e, d.j, d.dir); s.Status != job.StatusFailed {
		t.Fatalf("%+v", s)
	}
	mustComplete(t, d.with(t, &fileServer{content: content, etag: `"new"`}), content)

	// The part has disappeared from the disk.
	d = beginDownload(t, randomBytes(t, 4<<20), 1, 1<<20)
	if err := os.Remove(d.store.get(d.j.ID).StagingPath); err != nil {
		t.Fatal(err)
	}
	mustComplete(t, d.with(t, &fileServer{content: content, etag: `"new"`}), content)
}

// Some servers send neither an ETag nor a date. Then pieces of the file tell whether it is still the same.
func TestContinuesWithoutETagAndDate(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, abortAfter: 2 << 20}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	mustComplete(t, download(t, e, multiJob("job_silent", srv.URL+"/f.bin", 4), t.TempDir()), content)
	var asked []string
	for _, h := range fs.headers() {
		asked = append(asked, h.Get("Range"))
	}
	if len(asked) != 4 || asked[0] != "" || asked[2] != "bytes=0-65535" || !strings.HasSuffix(asked[3], "-") || asked[3] == "bytes=0-" {
		t.Errorf("asked for %q", asked)
	}
}

func TestStartsOverWithoutETagAndDate(t *testing.T) {
	content, changed := randomBytes(t, 4<<20), randomBytes(t, 4<<20)
	for name, c := range map[string]struct {
		server   *fileServer
		announce bool
		requests int // after the pause
	}{
		"the file has changed":        {&fileServer{}, true, 2},
		"ranges are only announced":   {&fileServer{fakeRanges: true}, true, 2},
		"ranges are not even claimed": {&fileServer{fakeRanges: true}, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fs := c.server
			fs.content, fs.slow = content, true
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !c.announce {
					w = withoutRanges{w}
				}
				fs.ServeHTTP(w, r)
			}))
			defer srv.Close()
			e, _ := testEngine()
			j := multiJob("job_silent", srv.URL+"/f.bin", 4)
			if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 1<<20 })
			if got := e.PauseLosesProgress(j); got == c.announce {
				t.Errorf("a pause loses the progress: %v", got)
			}
			if err := e.Pause(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			before := len(fs.headers())
			fs.setContent(changed, "")
			if err := e.Resume(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			mustComplete(t, waitStatus(t, e, j, isDone), changed)
			if got := len(fs.headers()) - before; got != c.requests {
				t.Errorf("%d requests, want %d", got, c.requests)
			}
		})
	}
}

// withoutRanges is the answer of a server that does not say whether it supports ranges.
type withoutRanges struct{ http.ResponseWriter }

func (w withoutRanges) WriteHeader(code int) {
	w.Header().Del("Accept-Ranges")
	w.ResponseWriter.WriteHeader(code)
}

func (w withoutRanges) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

// A problem of the network during the comparison says nothing about the file.
func TestComparisonIsRepeated(t *testing.T) {
	for name, trouble := range map[string]func(w http.ResponseWriter, r *http.Request){
		"the connection breaks": func(w http.ResponseWriter, _ *http.Request) { hangUp(w) },
		"the answer is cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-65535/4194304")
			w.Header().Set("Content-Length", "65536")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 100))
			panic(http.ErrAbortHandler)
		},
		"the answer stalls": func(w http.ResponseWriter, r *http.Request) {
			from, to, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %s-%s/4194304", from, to))
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		"the server is overloaded": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 4<<20)
			d := beginDownload(t, content, 1, 1<<20)
			d.j.NetworkPolicy.TimeoutPolicy = networkpolicy.TimeoutPolicy{ConnectTimeoutSeconds: 1, RequestTimeoutSeconds: 1}
			var requests atomic.Int32
			mustComplete(t, d.with(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					trouble(w, r)
					return
				}
				serve(w, r, content, 0)
			})), content)
		})
	}
}

// While the comparison waits for an answer, the download can be paused.
func TestPauseDuringTheComparison(t *testing.T) {
	t.Parallel()
	d := beginDownload(t, randomBytes(t, 4<<20), 1, 1<<20)
	asked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()
	d.j.Source = srv.URL + "/file.bin"
	if err := d.e.LinkReplaced(context.Background(), d.j.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.e.Resume(context.Background(), d.j); err != nil {
		t.Fatal(err)
	}
	<-asked
	here := d.store.get(d.j.ID).VerifiedBytes
	if s, err := d.e.Status(context.Background(), d.j); err != nil || s.CompletedBytes != here || s.TotalBytes != 4<<20 || s.FileName != "file.bin" {
		t.Errorf("the download shows %+v, %v; %d bytes are here", s, err, here)
	}
	began := time.Now()
	if err := d.e.Pause(context.Background(), d.j); err != nil {
		t.Fatal(err)
	}
	if s, err := d.e.Status(context.Background(), d.j); err != nil || s.Status != job.StatusPaused || time.Since(began) > 5*time.Second {
		t.Errorf("%+v, %v after %v", s, err, time.Since(began))
	}
	if cp := d.store.get(d.j.ID); cp.EffectiveURL != "" || cp.VerifiedBytes != here {
		t.Errorf("the checkpoint is %+v", cp)
	}
}

func TestDownloadedPieces(t *testing.T) {
	const k = comparedBytes
	row := func(i int, from, at, to int64) job.HTTPCheckpointSegment {
		return job.HTTPCheckpointSegment{SegmentIndex: i, StartOffset: from, CurrentOffset: at, EndOffset: to - 1}
	}
	for name, c := range map[string]struct {
		verified, onDisk int64
		rows             []job.HTTPCheckpointSegment
		want             []piece
	}{
		"nothing":               {0, 0, nil, nil},
		"a short beginning":     {100, 100, nil, []piece{{0, 100}}},
		"one part":              {5 * k, 5 * k, nil, []piece{{4 * k, 5 * k}, {0, k}}},
		"less is on the disk":   {5 * k, 3 * k, []job.HTTPCheckpointSegment{row(0, 0, 5*k, 20*k)}, []piece{{2 * k, 3 * k}, {0, k}}},
		"the second is largest": {9 * k, 20 * k, []job.HTTPCheckpointSegment{row(0, 0, 2*k, 10*k), row(1, 10*k, 17*k, 20*k)}, []piece{{16 * k, 17 * k}, {0, k}}},
		"no beginning":          {3 * k, 20 * k, []job.HTTPCheckpointSegment{row(0, 0, 0, 10*k), row(1, 10*k, 13*k, 20*k)}, []piece{{12 * k, 13 * k}}},
		"short parts":           {30, 20 * k, []job.HTTPCheckpointSegment{row(0, 0, 10, 10*k), row(1, 10*k, 10*k+20, 20*k)}, []piece{{10 * k, 10*k + 20}, {0, 10}}},
		"damaged":               {3 * k, 20 * k, []job.HTTPCheckpointSegment{row(0, 0, k, 10*k), row(1, 11*k, 13*k, 20*k)}, nil},
	} {
		cp := &job.HTTPCheckpoint{ContentLength: 20 * k, VerifiedBytes: c.verified}
		if got := downloadedPieces(cp, c.rows, c.onDisk, 0); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}

	cp := &job.HTTPCheckpoint{ContentLength: 40 * k, VerifiedBytes: 20 * k}
	rows := []job.HTTPCheckpointSegment{row(0, 0, 12*k, 20*k), row(1, 20*k, 28*k, 40*k)}
	want := []piece{{11 * k, 12 * k}, {0, k}, {5 * k, 6 * k}, {10 * k, 11 * k}, {23 * k, 24 * k}}
	if got := downloadedPieces(cp, rows, 40*k, 3); !reflect.DeepEqual(got, want) {
		t.Errorf("spread: %v, want %v", got, want)
	}
}
