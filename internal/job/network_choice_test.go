package job_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/database"
	"downloader/internal/engine"
	"downloader/internal/engine/nativehttp"
	"downloader/internal/events"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/securestore"
	"downloader/internal/settings"
	"downloader/internal/storage"
)

// startRecorder is an engine that only notes what it was started with. Its proxy types are those of the real one.
type startRecorder struct {
	fakeEngine
	caps    networkpolicy.EngineCapabilities
	started []*networkpolicy.RuntimePolicy
	resumed []*networkpolicy.RuntimePolicy
	sources []string
}

func (e *startRecorder) Capabilities() networkpolicy.EngineCapabilities { return e.caps }
func (e *startRecorder) Start(_ context.Context, j *job.Job, _ string) (string, error) {
	e.started = append(e.started, j.RuntimeNetworkPolicy())
	e.sources = append(e.sources, j.Source)
	return "gid", nil
}
func (e *startRecorder) Resume(_ context.Context, j *job.Job) error {
	e.resumed = append(e.resumed, j.RuntimeNetworkPolicy())
	return nil
}

// networkEnv is a manager with a real database, Settings with encrypted secrets, and the real built-in engine.
type networkEnv struct {
	dir      string
	manager  *job.Manager
	jobs     *database.SQLiteJobRepository
	secrets  *database.SQLiteSecretRepository
	history  *database.SQLiteExecutionRepository
	queue    job.IQueueRepository
	bus      job.IEventBus
	settings *settings.SettingsService
	registry *engine.Registry
	aria2    *startRecorder
	media    *startRecorder
}

func newNetworkEnv(t *testing.T, withSecrets bool) *networkEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := database.New(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &networkEnv{dir: dir, jobs: database.NewSQLiteJobRepository(db), secrets: database.NewSQLiteSecretRepository(db)}
	var store *securestore.Store
	if withSecrets {
		t.Setenv("V0.7_SETTINGS_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32))))
		cipher, err := securestore.NewFromEnvironment()
		if err != nil {
			t.Fatal(err)
		}
		store = securestore.NewStore(e.secrets, cipher)
	}
	downloads := filepath.Join(dir, "downloads")
	e.settings = settings.NewSettingsService(database.NewSQLiteSettingsRepository(db), downloads, dir, store)
	e.history = database.NewSQLiteExecutionRepository(db)
	queue := database.NewSQLiteQueueRepository(db)
	e.queue, e.bus = queue, events.NewInMemoryBus()

	httpOnly := []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP}
	e.aria2 = &startRecorder{caps: networkpolicy.EngineCapabilities{ProxyProtocols: httpOnly}}
	e.media = &startRecorder{}
	e.registry = engine.NewRegistry()
	e.registry.Register("aria2", e.aria2)
	e.registry.Register("ytdlp", e.media)
	e.registry.Register(nativehttp.EngineName, nativehttp.New(e.history))
	e.registry.SetDefaultDirectEngine(nativehttp.EngineName)

	e.manager = job.NewManager(e.jobs, e.registry, e.bus, downloads, database.NewSQLiteTorrentRepository(db), dir)
	e.manager.SetQueueRepository(queue)
	e.manager.SetExecutionRepository(e.history)
	e.manager.SetSettingsService(e.settings)
	e.manager.SetStorageService(storage.NewStorageService(nil, e.settings, nil, downloads, dir))
	e.manager.SetScheduler(job.NewScheduler(e.jobs, queue, e.settings.EffectiveMaxConcurrentDownloads, e.manager.DispatchQueuedJob))
	return e
}

// run starts the background work (scheduler, monitor) until the test ends.
func (e *networkEnv) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	e.manager.StartBackgroundTasks(ctx)
	t.Cleanup(func() {
		cancel()
		e.manager.Stop()
	})
}

func (e *networkEnv) save(t *testing.T, raw string) {
	t.Helper()
	var req settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := e.settings.UpdatePowerSettings(context.Background(), &req); err != nil {
		t.Fatal(err)
	}
}

func (e *networkEnv) waitCompleted(t *testing.T, id string) *job.Job {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		j, err := e.jobs.GetByID(context.Background(), id)
		if err == nil && j != nil && j.Status == job.StatusCompleted {
			return j
		}
		if j != nil && j.Status == job.StatusFailed || time.Now().After(deadline) {
			t.Fatalf("job did not complete: %+v (%v)", j, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertRefused(t *testing.T, err error, message string) {
	t.Helper()
	var appErr *job.AppError
	if !errors.As(err, &appErr) || appErr.Message != message {
		t.Fatalf("error = %v, want %q", err, message)
	}
}

const proxySettings = `{"network":{"proxy":{"mode":"custom","protocol":"%s","host":"%s","port":%s,"username":"user"},"proxyPassword":"%s"}}`

// The proxy password is changed while the download waits in the queue. Every engine starts with the new one, and the
// stored job contains neither.
func TestStartUsesTheCurrentProxyPassword(t *testing.T) {
	ctx := context.Background()

	t.Run("built-in engine", func(t *testing.T) {
		var mu sync.Mutex
		var signIns []string
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			signIns = append(signIns, r.Header.Get("Proxy-Authorization"))
			mu.Unlock()
			_, _ = w.Write([]byte("through the proxy"))
		}))
		defer proxy.Close()
		host, port, _ := strings.Cut(strings.TrimPrefix(proxy.URL, "http://"), ":")

		e := newNetworkEnv(t, true)
		e.save(t, fmt.Sprintf(proxySettings, "http", host, port, "old-password"))
		j, err := e.manager.Create(ctx, "http://files.example.invalid/f.bin")
		if err != nil {
			t.Fatal(err)
		}
		e.save(t, fmt.Sprintf(proxySettings, "http", host, port, "new-password"))
		e.run(t)
		e.waitCompleted(t, j.ID)
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:new-password"))
		mu.Lock()
		defer mu.Unlock()
		if len(signIns) == 0 {
			t.Fatal("the proxy was not used")
		}
		for _, got := range signIns {
			if got != want {
				t.Fatalf("signed in to the proxy with %q", got)
			}
		}
	})

	for name, engineName := range map[string]string{"aria2": "aria2", "yt-dlp": "ytdlp"} {
		t.Run(name, func(t *testing.T) {
			e := newNetworkEnv(t, true)
			e.registry.SetDirectEngine("aria2")
			e.save(t, fmt.Sprintf(proxySettings, "http", "p.local", "8080", "old-password"))
			id := "job_media"
			if engineName == "aria2" {
				j, err := e.manager.Create(ctx, "https://example.com/f.bin")
				if err != nil {
					t.Fatal(err)
				}
				id = j.ID
			} else {
				policy, _, err := e.settings.ResolveJobPolicy(ctx, id, job.TypeMedia, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := e.jobs.Create(ctx, &job.Job{ID: id, Source: "https://example.com/v", Type: job.TypeMedia, Engine: "ytdlp", Status: job.StatusQueued, NetworkPolicy: policy}); err != nil {
					t.Fatal(err)
				}
			}
			e.save(t, fmt.Sprintf(proxySettings, "http", "p.local", "8080", "new-password"))
			if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: id, Action: job.QueueActionStart}); err != nil {
				t.Fatal(err)
			}
			eng, _ := e.registry.Get(engineName)
			started := eng.(*startRecorder).started
			if len(started) != 1 || started[0].ProxyPassword != "new-password" {
				t.Fatalf("started with %+v", started)
			}
			stored, _ := e.jobs.GetByID(ctx, id)
			if raw, _ := json.Marshal(stored); bytes.Contains(raw, []byte("-password")) {
				t.Fatalf("password in the stored job: %s", raw)
			}
		})
	}
}

// The proxy is changed while an aria2 download is paused. It continues with the new one, or not at all when aria2 cannot
// use it: going on with the old one would be a connection the user has just forbidden.
func TestAria2ResumesWithTheCurrentProxy(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	e.registry.SetDirectEngine("aria2")
	e.save(t, fmt.Sprintf(proxySettings, "http", "old.local", "8080", "old-password"))
	j, err := e.manager.Create(ctx, "https://example.com/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	j.EngineID = "gid"
	if err := e.jobs.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	e.save(t, fmt.Sprintf(proxySettings, "http", "new.local", "8080", "new-password"))
	resume := &job.QueuedJob{JobID: j.ID, Action: job.QueueActionResume}
	if err := e.manager.DispatchQueuedJob(ctx, resume); err != nil {
		t.Fatal(err)
	}
	if got := e.aria2.resumed; len(got) != 1 || got[0] == nil || got[0].Policy.Proxy.Host != "new.local" || got[0].ProxyPassword != "new-password" {
		t.Fatalf("resumed with %+v", got)
	}

	e.save(t, fmt.Sprintf(proxySettings, "socks5", "new.local", "1080", "new-password"))
	if err := e.manager.DispatchQueuedJob(ctx, resume); err == nil || len(e.aria2.resumed) != 1 {
		t.Fatalf("resumed %d times with a proxy that aria2 cannot use: %v", len(e.aria2.resumed), err)
	}
}

// SOCKS5 works with the built-in engine. aria2 cannot use it: the user learns that when adding the download, or at the
// start when Settings changed later.
func TestProxyTypeOfTheEngine(t *testing.T) {
	ctx := context.Background()
	const refused = "aria2 supports only HTTP proxies. Choose the built-in engine in Settings > Direct Downloads, or use an HTTP proxy."
	password := "typed-password"
	socks := &networkpolicy.JobNetworkPolicyOverride{ProxyPassword: &password,
		Proxy: &networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: "p.local", Port: 1080, Username: "u"}}
	const link = "https://example.com/f.bin"

	e := newNetworkEnv(t, true)
	if j, err := e.manager.CreateWithOptions(ctx, link, job.CreateOptions{NetworkPolicy: socks}); err != nil || j.NetworkPolicy.Proxy.Protocol != networkpolicy.ProxyProtocolSOCKS5 {
		t.Fatalf("built-in engine: %+v, %v", j, err)
	}

	e = newNetworkEnv(t, true)
	e.registry.SetDirectEngine("aria2")
	_, err := e.manager.CreateWithOptions(ctx, link, job.CreateOptions{NetworkPolicy: socks})
	assertRefused(t, err, refused)
	if n, _ := e.secrets.CountSecrets(ctx); n != 0 {
		t.Fatalf("%d secrets stored for a refused download", n)
	}
	queued, err := e.manager.Create(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	e.save(t, fmt.Sprintf(proxySettings, "socks5", "p.local", "1080", "pw"))
	_, err = e.manager.Create(ctx, link)
	assertRefused(t, err, refused)
	assertRefused(t, e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: queued.ID, Action: job.QueueActionStart}),
		"aria2 supports only HTTP proxies. Use an HTTP proxy, or add the link again with the built-in engine.")
	if len(e.aria2.started) != 0 {
		t.Fatal("aria2 was started")
	}
}

// A name and password in the link reach the server they are for and nobody else: not a server it redirects to, and no
// place where GoDownloader stores, shows or logs the link.
func TestPasswordInTheLink(t *testing.T) {
	type request struct {
		user, password string
		signedIn       bool
	}
	cases := map[string]struct {
		credentials string
		headers     []networkpolicy.HTTPHeader
		want        request
		secrets     []string
	}{
		"percent-encoded": {credentials: "us%40er:p%3Aa%2Fs%20s-%C3%BC@", want: request{"us@er", "p:a/s s-ü", true}, secrets: []string{"p%3Aa%2Fs%20s", "p:a/s s-ü"}},
		"empty password":  {credentials: "only-name:@", want: request{"only-name", "", true}, secrets: []string{"only-name"}},
		"name alone":      {credentials: "only-name@", want: request{"only-name", "", true}, secrets: []string{"only-name"}},
		"nothing":         {credentials: ":@"},
		"own header wins": {credentials: "link:link-password@", headers: []networkpolicy.HTTPHeader{{Name: "Authorization", Value: "Basic " + base64.StdEncoding.EncodeToString([]byte("typed:typed-password"))}},
			want: request{"typed", "typed-password", true}, secrets: []string{"link-password", "typed-password"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)

			var mu sync.Mutex
			var origin, other []request
			note := func(list *[]request, r *http.Request) {
				user, password, ok := r.BasicAuth()
				mu.Lock()
				*list = append(*list, request{user, password, ok})
				mu.Unlock()
			}
			storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				note(&other, r)
				_, _ = w.Write([]byte("content"))
			}))
			defer storage.Close()
			elsewhere := strings.Replace(storage.URL, "127.0.0.1", "localhost", 1) + "/stored.bin"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				note(&origin, r)
				http.Redirect(w, r, elsewhere, http.StatusFound)
			}))
			defer server.Close()

			e := newNetworkEnv(t, true)
			opts := job.CreateOptions{}
			if c.headers != nil {
				opts.NetworkPolicy = &networkpolicy.JobNetworkPolicyOverride{HTTPHeaders: &c.headers}
			}
			address := strings.TrimPrefix(server.URL, "http://")
			j, err := e.manager.CreateWithOptions(context.Background(), "http://"+c.credentials+address+"/f%20x.bin?id=a%2Fb", opts)
			if err != nil {
				t.Fatal(err)
			}
			if want := "http://" + address + "/f%20x.bin?id=a%2Fb"; j.Source != want {
				t.Fatalf("link of the job = %q, want %q", j.Source, want)
			}
			e.run(t)
			done := e.waitCompleted(t, j.ID)

			mu.Lock()
			defer mu.Unlock()
			if len(origin) == 0 || len(other) == 0 {
				t.Fatalf("requests: %v %v", origin, other)
			}
			for _, got := range origin {
				if got != c.want {
					t.Errorf("the server got %+v, want %+v", got, c.want)
				}
			}
			for _, got := range other {
				if got.signedIn {
					t.Errorf("another host got the credentials: %+v", got)
				}
			}

			shown, _ := json.Marshal([]*job.Job{j, done})
			places := map[string][]byte{"job": shown, "log": logged.Bytes()}
			for _, file := range []string{"test.db", "test.db-wal"} {
				if places[file], err = os.ReadFile(filepath.Join(e.dir, file)); err != nil {
					t.Fatal(err)
				}
			}
			for place, content := range places {
				for _, secret := range append(c.secrets, base64.StdEncoding.EncodeToString([]byte(c.want.user+":"+c.want.password))) {
					if len(c.secrets) > 0 && bytes.Contains(content, []byte(secret)) {
						t.Errorf("%s contains %q", place, secret)
					}
				}
			}
		})
	}
}

func TestLinksThatAreRefused(t *testing.T) {
	ctx := context.Background()
	const torrentFile = "This link points to a .torrent file. Download the file in your browser, then add it with the paperclip button next to the link box."
	e := newNetworkEnv(t, false)
	for link, message := range map[string]string{
		"https://user:secret@example.com/f.bin":   "The link contains a password, but secure storage is not available on this PC. Remove the password from the link.",
		"https://user:sec/ret@example.com/f.bin":  "The link is not valid. Check it and try again.",
		"https://example.com/linux.torrent":       torrentFile,
		"HTTP://example.com/a/Linux.Torrent?x=1":  torrentFile,
		"https://example.com/get?file=x.torrent#": torrentFile,
	} {
		_, err := e.manager.Create(ctx, link)
		assertRefused(t, err, message)
	}
	if jobs, _ := e.jobs.List(ctx); len(jobs) != 0 {
		t.Fatalf("refused links left jobs: %+v", jobs)
	}

	// aria2 signs in with the link itself, as before.
	e.registry.SetDirectEngine("aria2")
	const link = "https://user:secret@example.com/f.bin"
	if j, err := e.manager.Create(ctx, link); err != nil || j.Source != link {
		t.Fatalf("aria2: %+v, %v", j, err)
	}
}
