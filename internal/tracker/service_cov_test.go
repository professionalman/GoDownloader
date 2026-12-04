package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// covRepo is a multi-source repository with error injection.
type covRepo struct {
	mu         sync.Mutex
	sources    map[string]*networkpolicy.TrackerSource
	entries    map[string][]string
	failures   map[string]string
	listErr    error
	getErr     error
	createErr  error
	updateErr  error
	deleteErr  error
	replaceErr error
	recordErr  error
	deleted    []string
}

func newCovRepo(sources ...*networkpolicy.TrackerSource) *covRepo {
	r := &covRepo{sources: map[string]*networkpolicy.TrackerSource{}, entries: map[string][]string{}, failures: map[string]string{}}
	for _, s := range sources {
		r.sources[s.ID] = s
	}
	return r
}

func (r *covRepo) List(context.Context) ([]networkpolicy.TrackerSource, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]networkpolicy.TrackerSource, 0, len(r.sources))
	for _, s := range r.sources {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *covRepo) Get(_ context.Context, id string) (*networkpolicy.TrackerSource, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return nil, r.getErr
	}
	s := r.sources[id]
	if s == nil {
		return nil, nil
	}
	c := *s
	return &c, nil
}

func (r *covRepo) Create(_ context.Context, s *networkpolicy.TrackerSource) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	c := *s
	r.sources[s.ID] = &c
	return nil
}

func (r *covRepo) Update(_ context.Context, s *networkpolicy.TrackerSource) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateErr != nil {
		return r.updateErr
	}
	c := *s
	r.sources[s.ID] = &c
	return nil
}

func (r *covRepo) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deleteErr != nil {
		return r.deleteErr
	}
	delete(r.sources, id)
	r.deleted = append(r.deleted, id)
	return nil
}

func (r *covRepo) Entries(_ context.Context, id string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.entries[id]...), nil
}

func (r *covRepo) EnabledEntries(context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	ids := make([]string, 0, len(r.sources))
	for id, s := range r.sources {
		if s.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		out = append(out, r.entries[id]...)
	}
	return out, nil
}

func (r *covRepo) ReplaceEntries(_ context.Context, s *networkpolicy.TrackerSource, entries []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.replaceErr != nil {
		return r.replaceErr
	}
	c := *s
	r.sources[s.ID] = &c
	r.entries[s.ID] = append([]string(nil), entries...)
	return nil
}

func (r *covRepo) RecordFailure(_ context.Context, id, message string, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recordErr != nil {
		return r.recordErr
	}
	r.failures[id] = message
	return nil
}

type covBus struct {
	mu     sync.Mutex
	events []job.Event
}

func (b *covBus) Publish(e job.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
}
func (b *covBus) Subscribe() <-chan job.Event  { return make(chan job.Event) }
func (b *covBus) Unsubscribe(<-chan job.Event) {}
func (b *covBus) types() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.events))
	for _, e := range b.events {
		out = append(out, e.Type)
	}
	return out
}

func src(id, u string, enabled bool) *networkpolicy.TrackerSource {
	return &networkpolicy.TrackerSource{ID: id, Name: id, URL: u, Enabled: enabled, RefreshIntervalSeconds: 900}
}

func TestCRUDPassThroughCov(t *testing.T) {
	ctx := context.Background()
	repo := newCovRepo(src("a", "http://a.example", true), src("b", "http://b.example", false))
	repo.entries["a"] = []string{"udp://x:1"}
	repo.entries["b"] = []string{"udp://y:1"}
	bus := &covBus{}
	s := NewService(repo, bus)

	list, err := s.List(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "a" {
		t.Fatalf("List = %v, %v", list, err)
	}
	if e, _ := s.Entries(ctx, "b"); len(e) != 1 || e[0] != "udp://y:1" {
		t.Fatalf("Entries = %v", e)
	}
	if e, _ := s.EnabledEntries(ctx); len(e) != 1 || e[0] != "udp://x:1" {
		t.Fatalf("EnabledEntries = %v", e)
	}

	created, err := s.Create(ctx, networkpolicy.TrackerSourceInput{Name: "  New  ", URL: " https://n.example/list ", Enabled: true, RefreshIntervalSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.ID, "tracker_") || len(created.ID) != len("tracker_")+8 || created.Name != "New" || created.URL != "https://n.example/list" || created.CreatedAt.IsZero() || !created.CreatedAt.Equal(created.UpdatedAt) {
		t.Fatalf("created = %+v", created)
	}
	if got, _ := repo.Get(ctx, created.ID); got == nil || got.Name != "New" {
		t.Fatalf("not persisted: %+v", got)
	}
	if _, err := s.Create(ctx, networkpolicy.TrackerSourceInput{Name: "", URL: "https://x"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("create validation err = %v", err)
	}
	repo.createErr = errors.New("disk full")
	if _, err := s.Create(ctx, networkpolicy.TrackerSourceInput{Name: "n", URL: "https://x.example", RefreshIntervalSeconds: 900}); err == nil || err.Error() != "disk full" {
		t.Fatalf("create repo err = %v", err)
	}

	// Delete paths.
	if err := s.Delete(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing = %v", err)
	}
	if err := s.Delete(ctx, "b"); err != nil || len(repo.deleted) != 1 || repo.deleted[0] != "b" {
		t.Fatalf("delete = %v deleted=%v", err, repo.deleted)
	}
	repo.getErr = errors.New("get boom")
	if err := s.Delete(ctx, "a"); err == nil || err.Error() != "get boom" {
		t.Fatalf("delete get err = %v", err)
	}
	if len(bus.types()) != 0 {
		t.Fatalf("unexpected events: %v", bus.types())
	}
}

func TestUpdateErrorsAndEventCov(t *testing.T) {
	ctx := context.Background()
	repo := newCovRepo(src("a", "http://a.example", true))
	bus := &covBus{}
	s := NewService(repo, bus)
	in := networkpolicy.TrackerSourceInput{Name: "x", URL: "https://x.example", Enabled: true, RefreshIntervalSeconds: 900}

	if _, err := s.Update(ctx, "missing", in); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
	repo.getErr = errors.New("get boom")
	if _, err := s.Update(ctx, "a", in); err == nil || err.Error() != "get boom" {
		t.Fatalf("get err = %v", err)
	}
	repo.getErr = nil
	repo.updateErr = errors.New("update boom")
	if _, err := s.Update(ctx, "a", in); err == nil || err.Error() != "update boom" {
		t.Fatalf("update err = %v", err)
	}
	if len(bus.types()) != 0 {
		t.Fatalf("events on failure: %v", bus.types())
	}
	repo.updateErr = nil
	got, err := s.Update(ctx, "a", in)
	if err != nil || got.URL != "https://x.example" {
		t.Fatalf("update = %+v %v", got, err)
	}
	if types := bus.types(); len(types) != 1 || types[0] != job.EventTrackerSourceUpdated {
		t.Fatalf("events = %v", types)
	}
}

func TestRefreshSuccessSendsConditionalsAndPublishesCov(t *testing.T) {
	var gotETag, gotIMS string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotETag, gotIMS = r.Header.Get("If-None-Match"), r.Header.Get("If-Modified-Since")
		w.Header().Set("ETag", `"v2"`)
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2026 07:28:00 GMT")
		fmt.Fprint(w, "# comment\n\nhttps://t.example/announce\n  udp://t.example:80  \nhttps://t.example/announce\n")
	}))
	defer server.Close()
	source := src("a", server.URL, true)
	source.ETag = `"v1"`
	source.LastModified = "Tue, 20 Oct 2026 07:28:00 GMT"
	source.LastError = "old"
	repo := newCovRepo(source)
	bus := &covBus{}
	got, err := NewService(repo, bus).Refresh(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if gotETag != `"v1"` || gotIMS != "Tue, 20 Oct 2026 07:28:00 GMT" {
		t.Fatalf("conditionals = %q %q", gotETag, gotIMS)
	}
	if got.ETag != `"v2"` || got.LastModified != "Wed, 21 Oct 2026 07:28:00 GMT" || got.TrackerCount != 2 || got.LastError != "" || got.LastSuccessAt == nil || got.LastCheckedAt == nil {
		t.Fatalf("source = %+v", got)
	}
	if e := repo.entries["a"]; len(e) != 2 || e[0] != "https://t.example/announce" || e[1] != "udp://t.example:80" {
		t.Fatalf("entries = %v", e)
	}
	if types := bus.types(); len(types) != 1 || types[0] != job.EventTrackerSourceUpdated {
		t.Fatalf("events = %v", types)
	}
}

func TestRefreshFailureModesCov(t *testing.T) {
	big := strings.Repeat("a", maxResponseBytes+1)
	tooManyLines := strings.Repeat("udp://t.example:80\n", maxTrackerLines+1)
	handlers := map[string]http.HandlerFunc{
		"status": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", http.StatusNotFound) },
		"contentLength": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(big)))
			_, _ = w.Write([]byte(big))
		},
		"chunkedBig": func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush() // forces chunked encoding, unknown length
			_, _ = w.Write([]byte(big))
		},
		"truncated": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("udp://t.example:80\n"))
		},
		"badEntry":     func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ftp://t.example/x\n") },
		"tooManyLines": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tooManyLines) },
	}
	cases := []struct {
		name    string
		handler string
		wantMsg string
	}{
		{"non-200", "status", "source returned HTTP 404"},
		{"content-length too big", "contentLength", "tracker source exceeds 2 MiB"},
		{"chunked too big", "chunkedBig", "tracker source exceeds 2 MiB"},
		{"truncated body", "truncated", "failed to read tracker source"},
		{"invalid entry", "badEntry", "unsupported tracker URL scheme"},
		{"too many lines", "tooManyLines", "tracker source exceeds 10000 lines"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(handlers[tc.handler])
			defer server.Close()
			repo := newCovRepo(src("a", server.URL, true))
			repo.entries["a"] = []string{"udp://last-good:1"}
			bus := &covBus{}
			got, err := NewService(repo, bus).Refresh(context.Background(), "a")
			if !errors.Is(err, ErrFetch) || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("err = %v, want %q", err, tc.wantMsg)
			}
			if got == nil || got.LastError != tc.wantMsg || got.LastCheckedAt == nil {
				t.Fatalf("source = %+v", got)
			}
			if repo.failures["a"] != tc.wantMsg {
				t.Fatalf("recorded failure = %q", repo.failures["a"])
			}
			if e := repo.entries["a"]; len(e) != 1 || e[0] != "udp://last-good:1" {
				t.Fatalf("last-good entries replaced: %v", e)
			}
			if types := bus.types(); len(types) != 1 || types[0] != job.EventTrackerSourceFailed {
				t.Fatalf("events = %v", types)
			}
		})
	}
}

func TestRefreshRepositoryAndTransportErrorsCov(t *testing.T) {
	ctx := context.Background()
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "udp://t.example:80\n")
	}))
	defer okServer.Close()
	notModified := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer notModified.Close()

	t.Run("not found", func(t *testing.T) {
		if _, err := NewService(newCovRepo(), nil).Refresh(ctx, "x"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("get error", func(t *testing.T) {
		repo := newCovRepo()
		repo.getErr = errors.New("get boom")
		if _, err := NewService(repo, nil).Refresh(ctx, "x"); err == nil || err.Error() != "get boom" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("bad request url", func(t *testing.T) {
		repo := newCovRepo(src("a", "://bad", true))
		if _, err := NewService(repo, nil).Refresh(ctx, "a"); err == nil || errors.Is(err, ErrFetch) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("transport error is sanitized", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		u := strings.Replace(dead.URL, "http://", "http://user:secret@", 1)
		dead.Close()
		repo := newCovRepo(src("a", u, true))
		_, err := NewService(repo, nil).Refresh(ctx, "a")
		if !errors.Is(err, ErrFetch) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(repo.failures["a"], "secret") || repo.failures["a"] == "" {
			t.Fatalf("recorded = %q", repo.failures["a"])
		}
	})
	t.Run("record failure error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
		defer server.Close()
		repo := newCovRepo(src("a", server.URL, true))
		repo.recordErr = errors.New("record boom")
		bus := &covBus{}
		if _, err := NewService(repo, bus).Refresh(ctx, "a"); err == nil || err.Error() != "record boom" {
			t.Fatalf("err = %v", err)
		}
		if len(bus.types()) != 0 {
			t.Fatalf("events = %v", bus.types())
		}
	})
	t.Run("304 update error", func(t *testing.T) {
		repo := newCovRepo(src("a", notModified.URL, true))
		repo.updateErr = errors.New("update boom")
		if _, err := NewService(repo, nil).Refresh(ctx, "a"); err == nil || err.Error() != "update boom" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("304 clears last error", func(t *testing.T) {
		s := src("a", notModified.URL, true)
		s.LastError = "previous"
		repo := newCovRepo(s)
		got, err := NewService(repo, nil).Refresh(ctx, "a")
		if err != nil || got.LastError != "" || got.LastCheckedAt == nil || repo.sources["a"].LastError != "" {
			t.Fatalf("got = %+v err = %v", got, err)
		}
	})
	t.Run("replace entries error", func(t *testing.T) {
		repo := newCovRepo(src("a", okServer.URL, true))
		repo.replaceErr = errors.New("replace boom")
		bus := &covBus{}
		if _, err := NewService(repo, bus).Refresh(ctx, "a"); err == nil || err.Error() != "replace boom" {
			t.Fatalf("err = %v", err)
		}
		if len(bus.types()) != 0 {
			t.Fatalf("events = %v", bus.types())
		}
	})
	t.Run("context cancelled while waiting for slot", func(t *testing.T) {
		s := NewService(newCovRepo(src("a", okServer.URL, true)), nil)
		for i := 0; i < cap(s.sem); i++ {
			s.sem <- struct{}{}
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := s.Refresh(cctx, "a"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestRedirectPolicyCov(t *testing.T) {
	ctx := context.Background()
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "udp://t.example:80\n")
	}))
	defer tls.Close()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/scheme":
			http.Redirect(w, r, tls.URL+"/list", http.StatusFound)
		case "/creds":
			http.Redirect(w, r, strings.Replace(server.URL, "http://", "http://u:p@", 1)+"/list", http.StatusFound)
		case "/ok":
			http.Redirect(w, r, "/list", http.StatusFound)
		case "/list":
			fmt.Fprint(w, "udp://t.example:80\n")
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		path, want string
	}{
		{"/loop", "too many redirects"},
		{"/scheme", "scheme-changing redirects are not allowed"},
		{"/creds", "unsafe redirect target"},
		{"/ok", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			repo := newCovRepo(src("a", server.URL+tc.path, true))
			got, err := NewService(repo, nil).Refresh(ctx, "a")
			if tc.want == "" {
				if err != nil || got.TrackerCount != 1 {
					t.Fatalf("got = %+v err = %v", got, err)
				}
				return
			}
			if !errors.Is(err, ErrFetch) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v want %q", err, tc.want)
			}
		})
	}
}

func TestParseEntriesOversizedLineCov(t *testing.T) {
	_, err := parseEntries(strings.NewReader(strings.Repeat("a", maxResponseBytes+2)))
	if err == nil || !strings.Contains(err.Error(), "oversized line") {
		t.Fatalf("err = %v", err)
	}
}

func TestSanitizeErrorCov(t *testing.T) {
	if got := sanitizeError("https://user:pw@host.example/path"); got != "https://host.example/path" {
		t.Fatalf("got %q", got)
	}
	if got := sanitizeError("line1\nline2\ttab\x00"); got != "line1line2tab" {
		t.Fatalf("got %q", got)
	}
	if got := sanitizeError(strings.Repeat("x", 400)); len(got) != 300 {
		t.Fatalf("len = %d", len(got))
	}
	if got := sanitizeError("plain message"); got != "plain message" {
		t.Fatalf("got %q", got)
	}
}

func TestRefreshAllAndDueCov(t *testing.T) {
	ctx := context.Background()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "udp://t.example:80\n")
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()

	repo := newCovRepo(src("good", good.URL, true), src("bad", bad.URL, true), src("off", bad.URL, false))
	s := NewService(repo, nil)
	errs := s.RefreshAll(ctx)
	if len(errs) != 1 || !errors.Is(errs[0], ErrFetch) || !strings.Contains(errs[0].Error(), "HTTP 503") {
		t.Fatalf("errs = %v", errs)
	}
	if len(repo.entries["good"]) != 1 || repo.failures["off"] != "" {
		t.Fatalf("entries=%v failures=%v", repo.entries, repo.failures)
	}

	// refreshDue reports failures from due sources.
	repo2 := newCovRepo(src("bad", bad.URL, true))
	if errs := NewService(repo2, nil).refreshDue(ctx, time.Now()); len(errs) != 1 {
		t.Fatalf("due errs = %v", errs)
	}

	repo.listErr = errors.New("list boom")
	if errs := s.RefreshAll(ctx); len(errs) != 1 || errs[0].Error() != "list boom" {
		t.Fatalf("errs = %v", errs)
	}
	if errs := s.refreshDue(ctx, time.Now()); len(errs) != 1 || errs[0].Error() != "list boom" {
		t.Fatalf("due errs = %v", errs)
	}
}

func TestRunStopsOnCancelCov(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		NewService(newCovRepo(), nil).Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}
