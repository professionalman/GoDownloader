package job_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// expiringServer has one file. Its links are valid for a while: until ends says which ones are.
type expiringServer struct {
	*httptest.Server
	content []byte
	etag    string
	part    int // it sends only so much of the file, and then nothing until the link has expired; 0 = everything

	mu      sync.Mutex
	valid   string
	expired chan struct{}
	asked   []http.Header
}

func newExpiringServer(t *testing.T, content []byte, etag, valid string) *expiringServer {
	t.Helper()
	s := &expiringServer{content: content, etag: etag, valid: valid, expired: make(chan struct{})}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *expiringServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.asked = append(s.asked, r.Header.Clone())
	valid, part, expired := s.valid, s.part, s.expired
	s.mu.Unlock()
	if r.URL.Query().Get("until") != valid {
		http.Error(w, "expired", http.StatusForbidden)
		return
	}
	w.Header().Set("ETag", s.etag)
	if part > 0 {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", fmt.Sprint(len(s.content)))
		_, _ = w.Write(s.content[:part])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-expired:
		case <-r.Context().Done():
		}
		panic(http.ErrAbortHandler)
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(s.content))
}

// renew ends the link that was valid so far. From now on the server sends whole files for the new one.
func (s *expiringServer) renew(valid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.valid, s.part, s.asked = valid, 0, nil
	close(s.expired)
	s.expired = make(chan struct{})
}

func (s *expiringServer) requests() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

func (s *expiringServer) link(signIn, until string) string {
	return strings.Replace(s.URL, "://", "://"+signIn, 1) + "/file.bin?until=" + until
}

func randomContent(size int) []byte {
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(content)
	return content
}

const firstPart = 2 << 20

// A download stops because its link has expired, or the user has paused it. With a new link it continues. The passwords and
// keys for the old server stay with it.
func TestNewLinkForADownload(t *testing.T) {
	const page = "http://forum.example.com/thread/7?session=secret"
	for name, c := range map[string]struct{ elsewhere, paused bool }{
		"same server":                {false, false},
		"same server while paused":   {false, true},
		"other server":               {true, false},
		"other server, while paused": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			content := randomContent(6 << 20)
			old := newExpiringServer(t, content, `"old"`, "noon")
			old.part = firstPart
			e := newNetworkEnv(t, true)
			e.run(t)
			headers := []networkpolicy.HTTPHeader{{Name: "X-Api-Key", Value: "key", Sensitive: true}, {Name: "X-Plain", Value: "plain"}}
			j, err := e.manager.CreateWithOptions(ctx, old.link("user:password@", "noon"), job.CreateOptions{NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{
				HTTPHeaders: &headers, Referrer: page, DirectConnections: &networkpolicy.DirectConnectionPolicy{Split: 1, MaxConnectionsPerServer: 1, MinSplitSizeBytes: 1 << 20}}})
			if err != nil {
				t.Fatal(err)
			}
			waitUntil(func() bool {
				j, _ = e.jobs.GetByID(ctx, j.ID)
				return j.CompletedBytes >= firstPart
			})
			if c.paused {
				if _, err := e.manager.Pause(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
				e.waitStatus(t, j.ID, job.StatusPaused)
				old.renew("midnight")
			} else {
				old.renew("midnight")
				j = e.waitStatus(t, j.ID, job.StatusFailed)
				if want := "The server refused access to the file (403). The link may have expired or may need a sign-in. The part already downloaded is kept."; j.Error != want {
					t.Fatalf("it failed with %q, want %q", j.Error, want)
				}
				old.mu.Lock()
				old.asked = nil
				old.mu.Unlock()
			}

			server, link, signIn, referrer := old, old.link("", "midnight"), "user:password", page
			if c.elsewhere {
				server = newExpiringServer(t, content, `"new"`, "midnight")
				server.URL = strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
				link, signIn, referrer = server.link("new:new-password@", "midnight"), "new:new-password", "http://forum.example.com/"
			}
			j, err = e.manager.ReplaceLink(ctx, j.ID, " "+link+"\n")
			if err != nil {
				t.Fatal(err)
			}
			if want := server.link("", "midnight"); j.Source != want {
				t.Errorf("the link is now %q, want %q", j.Source, want)
			}
			wantHeaders := []string{"X-Api-Key", "X-Plain"}
			if c.elsewhere {
				wantHeaders = wantHeaders[1:]
			}
			var names []string
			for _, h := range j.NetworkPolicy.HTTPHeaders {
				names = append(names, h.Name)
			}
			if !slices.Equal(names, wantHeaders) {
				t.Errorf("the headers are now %v, want %v", names, wantHeaders)
			}
			done := e.waitCompleted(t, j.ID)
			if got, err := os.ReadFile(done.FinalPath); err != nil || !bytes.Equal(got, content) {
				t.Fatalf("the file is wrong (%v)", err)
			}

			requests := server.requests()
			if len(requests) == 0 {
				t.Fatal("the new link was not used")
			}
			for i, h := range requests {
				user, password, _ := (&http.Request{Header: h}).BasicAuth()
				if got := user + ":" + password; got != signIn {
					t.Errorf("request %d: signed in as %q, want %q", i, got, signIn)
				}
				if got := h.Get("Referer"); got != referrer {
					t.Errorf("request %d: page %q, want %q", i, got, referrer)
				}
				if got := h.Get("X-Api-Key") != ""; got == c.elsewhere || h.Get("X-Plain") != "plain" {
					t.Errorf("request %d: headers %v", i, h)
				}
				if h.Get("Range") == "" {
					t.Errorf("request %d asks for the whole file", i)
				}
			}
			if c.elsewhere && len(old.requests()) > 0 {
				t.Errorf("the old server was asked %d times more", len(old.requests()))
			}
			if left, err := e.secrets.HasSecret(ctx, "job", j.ID, "header:x-api-key"); err != nil || left == c.elsewhere {
				t.Errorf("the key for the old server is stored: %v (%v)", left, err)
			}
		})
	}
}

// A link to another file changes nothing that is here. The right link continues afterwards.
func TestWrongNewLink(t *testing.T) {
	ctx := context.Background()
	content := randomContent(6 << 20)
	old := newExpiringServer(t, content, `"old"`, "noon")
	old.part = firstPart
	e := newNetworkEnv(t, true)
	e.run(t)
	j, err := e.manager.Create(ctx, old.link("", "noon"))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(func() bool {
		j, _ = e.jobs.GetByID(ctx, j.ID)
		return j.CompletedBytes >= firstPart
	})
	old.renew("midnight")
	e.waitStatus(t, j.ID, job.StatusFailed)

	wrong := newExpiringServer(t, randomContent(5<<20), `"wrong"`, "midnight")
	if _, err := e.manager.ReplaceLink(ctx, j.ID, wrong.link("", "midnight")); err != nil {
		t.Fatal(err)
	}
	waitUntil(func() bool {
		j, _ = e.jobs.GetByID(ctx, j.ID)
		return j.Status == job.StatusFailed
	})
	if want := "The new link leads to a different file. The part already downloaded is kept."; j.Error != want {
		t.Fatalf("with the wrong link: %s %q, want %q", j.Status, j.Error, want)
	}
	if j.CompletedBytes < firstPart || j.TotalBytes != int64(len(content)) {
		t.Errorf("%d of %d bytes are shown", j.CompletedBytes, j.TotalBytes)
	}

	if _, err := e.manager.ReplaceLink(ctx, j.ID, old.link("", "midnight")); err != nil {
		t.Fatal(err)
	}
	done := e.waitCompleted(t, j.ID)
	if got, err := os.ReadFile(done.FinalPath); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the file is wrong (%v)", err)
	}
	for i, h := range old.requests() {
		if h.Get("Range") == "" && i > 0 { // the first one came from the failed attempt with the old link
			t.Errorf("request %d asks for the whole file", i)
		}
	}
}

func TestNewLinkThatIsRefused(t *testing.T) {
	ctx := context.Background()
	const (
		direct = "Only a download with the built-in engine can get a new link."
		pause  = "Pause the download before you give it a new link."
		link   = "https://files.example.com/new.bin"
	)
	e := newNetworkEnv(t, false)
	add := func(id string, kind, engine string, status job.JobStatus) {
		t.Helper()
		j := &job.Job{ID: id, Type: kind, Engine: engine, Status: status, Source: "https://files.example.com/old.bin", CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := e.jobs.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		kind    string
		engine  string
		status  job.JobStatus
		link    string
		message string
	}{
		{job.TypeMedia, "ytdlp", job.StatusFailed, link, direct},
		{job.TypeTorrent, "aria2", job.StatusPaused, link, direct},
		{job.TypeDownload, "aria2", job.StatusPaused, link, direct},
		{job.TypeDownload, "gone", job.StatusPaused, link, direct},
		{job.TypeDownload, "native_http", job.StatusDownloading, link, pause},
		{job.TypeDownload, "native_http", job.StatusQueued, link, pause},
		{job.TypeDownload, "native_http", job.StatusCompleted, link, pause},
		{job.TypeDownload, "native_http", job.StatusPaused, "", "The link is not valid. Check it and try again."},
		{job.TypeDownload, "native_http", job.StatusPaused, "magnet:?xt=urn:btih:c12fe1c06bba254a9dc9f519b335aa7c1367a88a", "GoDownloader can download only web addresses (http and https), FTP addresses (ftp and ftps) and magnet links."},
		{job.TypeDownload, "native_http", job.StatusPaused, "https://www.youtube.com/watch?v=aqz-KE-bpKQ", "This link leads to a page, not to the file. Add it as a new download."},
		{job.TypeDownload, "native_http", job.StatusFailed, "https://user:secret@files.example.com/new.bin", "The link contains a password, but secure storage is not available on this PC. Remove the password from the link."},
	} {
		id := fmt.Sprintf("job_%s_%s_%s_%d", c.kind, c.engine, c.status, len(c.link))
		add(id, c.kind, c.engine, c.status)
		_, err := e.manager.ReplaceLink(ctx, id, c.link)
		assertRefused(t, err, c.message)
		if j, err := e.jobs.GetByID(ctx, id); err != nil || j.Status != c.status || j.Source != "https://files.example.com/old.bin" {
			t.Errorf("%s was changed: %+v, %v", id, j, err)
		}
	}
	_, err := e.manager.ReplaceLink(ctx, "job_unknown", link)
	var appErr *job.AppError
	if !errors.As(err, &appErr) || appErr.Code != job.ErrJobNotFound {
		t.Errorf("unknown job: %v", err)
	}
}

// resumedMeanwhile is an engine whose download continues in the moment in which it gets a new link.
type resumedMeanwhile struct {
	startRecorder
	jobs job.IJobRepository
	fail error
}

func (e *resumedMeanwhile) LinkReplaced(ctx context.Context, id string) error {
	if e.fail != nil {
		return e.fail
	}
	j, err := e.jobs.GetByID(ctx, id)
	if err != nil {
		return err
	}
	j.Status = job.StatusDownloading
	return e.jobs.Update(ctx, j)
}

func TestNewLinkWhenSomethingComesInBetween(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	engine := &resumedMeanwhile{jobs: e.jobs}
	e.registry.Register("native_http", engine)
	j := &job.Job{ID: "job_busy", Type: job.TypeDownload, Engine: "native_http", Status: job.StatusPaused, Source: "https://a.example.com/f.bin", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.jobs.Create(ctx, j); err != nil {
		t.Fatal(err)
	}

	engine.fail = errors.New("database is locked")
	_, err := e.manager.ReplaceLink(ctx, j.ID, "https://b.example.com/f.bin")
	assertRefused(t, err, "The new link could not be saved. Try again.")
	engine.fail = nil
	_, err = e.manager.ReplaceLink(ctx, j.ID, "https://user:password@b.example.com/f.bin")
	assertRefused(t, err, "The download changed in the meantime. Try again.")

	stored, err := e.jobs.GetByID(ctx, j.ID)
	if err != nil || stored.Source != j.Source || stored.NetworkPolicy.HasSignIn {
		t.Errorf("the job was changed: %+v, %v", stored, err)
	}
	if left, err := e.secrets.HasSecret(ctx, "job", j.ID, "sign_in"); err != nil || left {
		t.Errorf("the new password is stored: %v, %v", left, err)
	}
	if len(engine.resumed) > 0 || len(engine.started) > 0 {
		t.Error("the engine was started")
	}
}

// The password of a new link is neither shown nor stored in the clear.
func TestPasswordInTheNewLink(t *testing.T) {
	ctx := context.Background()
	content := randomContent(1 << 20)
	server := newExpiringServer(t, content, `"v"`, "midnight")
	e := newNetworkEnv(t, true)
	address, _ := url.Parse(server.URL)
	j := &job.Job{ID: "job_secret", Type: job.TypeDownload, Engine: "native_http", Status: job.StatusFailed, Source: server.link("", "noon"), CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.jobs.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	changed, err := e.manager.ReplaceLink(ctx, j.ID, "http://user:pass%20word@"+address.Host+"/file.bin?until=midnight")
	if err != nil || strings.Contains(changed.Source, "word") || !changed.NetworkPolicy.HasSignIn {
		t.Fatalf("%+v, %v", changed, err)
	}
	e.waitCompleted(t, j.ID)
	for _, h := range server.requests() {
		if user, password, _ := (&http.Request{Header: h}).BasicAuth(); user != "user" || password != "pass word" {
			t.Errorf("signed in as %q with %q", user, password)
		}
	}
	for _, file := range []string{"test.db", "test.db-wal"} {
		stored, err := os.ReadFile(filepath.Join(e.dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(stored, []byte("pass%20word")) || bytes.Contains(stored, []byte("pass word")) {
			t.Errorf("%s contains the password", file)
		}
	}
}
