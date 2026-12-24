package nativehttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// mirrorSet imitates cdimage.debian.org: the origin redirects every request to the next mirror, and each mirror
// reports its own Last-Modified (no ETag), so mixing mirrors looks like a changed file.
type mirrorSet struct {
	origin  *httptest.Server
	mirrors []*httptest.Server
	next    atomic.Int64
	mu      sync.Mutex
	hits    map[string]int // host -> range requests served
	tokens  map[string][]string
	expired atomic.Bool // mirrors answer 403 (signed link expired)
}

func newMirrorSet(t *testing.T, content []byte, n int) *mirrorSet {
	ms := &mirrorSet{hits: map[string]int{}, tokens: map[string][]string{}}
	for i := 0; i < n; i++ {
		lm := []string{"Mon, 01 Jan 2026 00:00:00 GMT", "Tue, 02 Jan 2026 00:00:00 GMT", "Wed, 03 Jan 2026 00:00:00 GMT"}[i%3]
		fs := &fileServer{content: content, slow: true}
		var m *httptest.Server
		m = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ms.mu.Lock()
			ms.tokens[m.Listener.Addr().String()] = append(ms.tokens[m.Listener.Addr().String()], r.Header.Get("X-Secret"))
			if r.Header.Get("Range") != "" {
				ms.hits[m.Listener.Addr().String()]++
			}
			ms.mu.Unlock()
			if ms.expired.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Last-Modified", lm)
			// fileServer compares If-Range with the ETag; use the Last-Modified as that value.
			fs.mu.Lock()
			fs.etag = ""
			fs.mu.Unlock()
			if ir := r.Header.Get("If-Range"); ir != "" && ir != lm {
				r.Header.Del("Range")
			} else if ir != "" {
				r.Header.Del("If-Range")
			}
			fs.ServeHTTP(w, r)
		}))
		ms.mirrors = append(ms.mirrors, m)
	}
	ms.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := ms.mirrors[int(ms.next.Add(1)-1)%len(ms.mirrors)]
		http.Redirect(w, r, m.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(func() {
		ms.origin.Close()
		for _, m := range ms.mirrors {
			m.Close()
		}
	})
	return ms
}

func TestRangesStayOnTheRedirectedMirror(t *testing.T) {
	content := randomBytes(t, 4<<20)
	ms := newMirrorSet(t, content, 3)
	e, st := testEngine()
	j := multiJob("job_mirror", ms.origin.URL+"/debian.iso", 4)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	first := ms.mirrors[0].Listener.Addr().String()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.hits[first] != 3 || len(ms.hits) != 1 {
		t.Fatalf("range requests per mirror %v: all 3 must go to the mirror of the first response (%s)", ms.hits, first)
	}
	if cp := st.get(j.ID); !strings.HasPrefix(cp.EffectiveURL, ms.mirrors[0].URL) {
		t.Fatalf("effective URL %q", cp.EffectiveURL)
	}
}

func TestDoGetPrefersEffectiveURLAndFallsBack(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{} // server -> X-Secret values
	record := func(name string, r *http.Request) {
		mu.Lock()
		seen[name] = append(seen[name], r.Header.Get("X-Secret"))
		mu.Unlock()
	}
	expired := atomic.Bool{}
	effective := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("effective", r)
		if expired.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
	}))
	defer effective.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("source", r)
		w.WriteHeader(http.StatusPartialContent)
	}))
	defer source.Close()
	eu, _ := url.Parse(effective.URL)
	effectiveOtherHost := "http://localhost:" + eu.Port() + "/f" // another host name than the 127.0.0.1 source

	s, err := newRequestSettings(&networkpolicy.RuntimePolicy{
		Policy:       networkpolicy.JobNetworkPolicy{HTTPHeaders: []networkpolicy.HTTPHeader{{Name: "X-Secret", Sensitive: true}}},
		HeaderValues: map[string]string{"x-secret": "v"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	resp, err := s.doGet(ctx, source.URL+"/f", effectiveOtherHost, "bytes=5-", "lm")
	if err != nil || resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	expired.Store(true)
	resp, err = s.doGet(ctx, source.URL+"/f", effectiveOtherHost, "bytes=5-", "lm")
	if err != nil || resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("fallback: %v %v", resp, err)
	}
	resp.Body.Close()
	// Without a range the original link is always used.
	resp, _ = s.doGet(ctx, source.URL+"/f", effectiveOtherHost, "", "")
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(seen["effective"]) != 2 || len(seen["source"]) != 2 {
		t.Fatalf("requests %v", seen)
	}
	for _, v := range seen["effective"] {
		if v != "" {
			t.Fatal("sensitive header sent to the redirected host")
		}
	}
	for _, v := range seen["source"] {
		if v != "v" {
			t.Fatal("sensitive header missing on the original host")
		}
	}
}
