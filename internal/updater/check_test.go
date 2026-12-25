package updater

import (
	"context"
	"crypto/ed25519"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"downloader/internal/sysproxy"
)

func version(t *testing.T, s string) Version {
	t.Helper()
	v, err := ParseVersion(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (g *fakeGitHub) set(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f()
}

func (g *fakeGitHub) requestCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requests
}

// refusePath answers requests whose path ends in suffix with status and headers.
func refusePath(suffix string, status int, headers map[string]string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, suffix) {
			return false
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		return true
	}
}

func newService(t *testing.T, g *fakeGitHub, pub ed25519.PublicKey, current string) *Service {
	t.Helper()
	data := t.TempDir()
	return NewService(Options{CurrentVersion: current, DataDir: data, DBPath: filepath.Join(data, "d.db"), Client: g.client(pub)})
}

func TestClientUsesTheWindowsProxy(t *testing.T) {
	proxy := NewClient(nil).HTTP.Transport.(*http.Transport).Proxy
	if reflect.ValueOf(proxy).Pointer() != reflect.ValueOf(sysproxy.Proxy).Pointer() {
		t.Fatal("update requests do not use the proxy that Windows is configured with")
	}
}

// A check that could not ask GitHub must never say that the version is up to date.
func TestCheckThatFailsIsNotUpToDate(t *testing.T) {
	pub, priv := testKey(t)
	reset := time.Now().Add(20 * time.Minute)
	limited := "GitHub limits update checks per network. Try again after " + reset.Format("15:04") + "."
	unexpected := "Could not check for updates: GitHub did not answer as expected. GoDownloader tries again later."
	offline := "Could not check for updates: GitHub could not be reached. GoDownloader tries again later."
	dropped := func(suffix string) func(http.ResponseWriter, *http.Request) bool {
		return func(_ http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, suffix) {
				panic(http.ErrAbortHandler)
			}
			return false
		}
	}
	for name, tc := range map[string]struct {
		refuse func(http.ResponseWriter, *http.Request) bool
		want   string
	}{
		"list: server error":  {refusePath("/releases", 503, nil), unexpected},
		"list: connection":    {dropped("/releases"), offline},
		"list: not a list":    {func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte("<html>")); return true }, unexpected},
		"asset: server error": {refusePath("/assets/1", 502, nil), unexpected},
		"asset: connection":   {dropped("/assets/2"), offline},
		"hourly limit": {refusePath("/releases", 403, map[string]string{
			"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10)}), limited},
		"limit on an asset": {refusePath("/assets/1", 429, map[string]string{
			"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10)}), limited},
		"limit without a time": {refusePath("/releases", 429, map[string]string{"Retry-After": "soon"}),
			"GitHub limits update checks per network. Try again later."},
		"forbidden for another reason": {refusePath("/releases", 403, nil), unexpected},
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGitHub(t)
			m := manifestFor("0.9.4", []byte("installer"))
			data, sig := signed(t, m, priv)
			g.addRelease("v0.9.4", false, map[string][]byte{ManifestAsset: data}) // asset 1
			g.addRelease("v0.9.4", false, map[string][]byte{SignatureAsset: sig}) // asset 2
			g.releases = []map[string]any{{"tag_name": "v0.9.4", "assets": append(
				g.releases[0]["assets"].([]map[string]any), g.releases[1]["assets"].([]map[string]any)...)}}
			g.refuse = tc.refuse
			if st := newService(t, g, pub, "0.9.3").Check(context.Background()); st.State != StateError || st.Error != tc.want {
				t.Fatalf("state %s, error %q, want %q", st.State, st.Error, tc.want)
			}
		})
	}
}

func TestCheckAsksGitHubOnlyAboutReleasesThatCanBeNewer(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	for _, v := range []string{"0.9.5", "0.9.4", "0.9.3", "0.9.2"} {
		g.addRelease("v"+v, false, release(t, priv, v, []byte(v)))
	}
	c := g.client(pub)
	if av, err := c.Latest(context.Background(), version(t, "0.9.5")); av != nil || err != nil {
		t.Fatalf("%+v %v", av, err)
	}
	if n := g.requestCount(); n != 1 {
		t.Fatalf("%d requests for a copy that is up to date, want only the list", n)
	}
	g.set(func() { g.requests = 0 })
	if av, err := c.Latest(context.Background(), version(t, "0.9.3")); err != nil || av == nil || av.Manifest.Version != "0.9.5" {
		t.Fatalf("%+v %v", av, err)
	}
	if n := g.requestCount(); n != 3 {
		t.Fatalf("%d requests, want the list and the two files of the newest release", n)
	}

	// The tag only saves requests: a release whose tag says nothing is looked at.
	g.addRelease("december", false, release(t, priv, "0.9.6", []byte("0.9.6")))
	if av, err := c.Latest(context.Background(), version(t, "0.9.5")); err != nil || av == nil || av.Manifest.Version != "0.9.6" {
		t.Fatalf("release with an unreadable tag: %+v %v", av, err)
	}
}

func TestCheckSkipsBadReleasesAndOffersTheNextOne(t *testing.T) {
	pub, priv := testKey(t)
	_, forger := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.9", false, release(t, forger, "0.9.9", []byte("forged")))
	noInstaller := release(t, priv, "0.9.8", []byte("gone"))
	delete(noInstaller, "GoDownloader-Setup-0.9.8.exe")
	g.addRelease("v0.9.8", false, noInstaller)
	g.addRelease("v0.9.7", false, map[string][]byte{ManifestAsset: make([]byte, maxSmallAsset+1), SignatureAsset: []byte("x")})
	if st := newService(t, g, pub, "0.9.3").Check(context.Background()); st.State != StateUpToDate || st.Error != "" {
		t.Fatalf("only unusable releases: %+v", st)
	}
	g.addRelease("v0.9.4", false, release(t, priv, "0.9.4", []byte("good")))
	if st := newService(t, g, pub, "0.9.3").Check(context.Background()); st.State != StateAvailable || st.AvailableVersion != "0.9.4" {
		t.Fatalf("%+v", st)
	}
}

func TestStableCopiesAreOfferedStableReleasesOnly(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	add := func(v, channel string) {
		m := manifestFor(v, []byte(v))
		m.Channel = channel
		data, sig := signed(t, m, priv)
		g.addRelease("v"+v, false, map[string][]byte{ManifestAsset: data, SignatureAsset: sig, m.Installer.Name: []byte(v)})
	}
	add("1.4.0", "nightly") // a channel this version does not know
	add("1.3.0", "")        // published before channels existed: beta
	add("1.2.0", ChannelBeta)
	add("1.1.0", ChannelStable)
	for channel, want := range map[string]string{ChannelStable: "1.1.0", ChannelBeta: "1.3.0", "": "1.3.0"} {
		c := g.client(pub)
		c.Channel = channel
		if av, err := c.Latest(context.Background(), version(t, "1.0.0")); err != nil || av == nil || av.Manifest.Version != want {
			t.Errorf("channel %q: %+v %v, want %s", channel, av, err, want)
		}
	}
}

func TestSecondUpdateKey(t *testing.T) {
	main, _ := testKey(t)
	backup, backupPriv := testKey(t)
	data, sig := signed(t, manifestFor("1.0.0", []byte("x")), backupPriv)
	if _, err := VerifyManifest(data, sig, []ed25519.PublicKey{main, backup}); err != nil {
		t.Fatalf("a release signed with the backup key was refused: %v", err)
	}
	if keys := PublicKeys(); len(keys) != 2 || keys[0].Equal(keys[1]) {
		t.Fatalf("%d different update keys are built in, want 2", len(keys))
	}
	old := backupPublicKeyBase64
	t.Cleanup(func() { backupPublicKeyBase64 = old })
	backupPublicKeyBase64 = "damaged"
	if n := len(PublicKeys()); n != 1 {
		t.Fatalf("%d built-in keys with a damaged second one", n)
	}
}

// Once the user has been told about a release, a later check does not take it away again.
func TestKnownUpdateSurvivesLaterChecks(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.4", false, release(t, priv, "0.9.4", []byte("four")))
	s := newService(t, g, pub, "0.9.3")
	broken := func() { g.set(func() { g.refuse = refusePath("/releases", 500, nil) }) }
	works := func() { g.set(func() { g.refuse = nil }) }
	ctx := context.Background()

	s.Check(ctx)
	broken()
	if st := s.Check(ctx); st.State != StateAvailable || st.AvailableVersion != "0.9.4" || !strings.HasPrefix(st.Error, "Could not check") {
		t.Fatalf("available, then a failed check: %+v", st)
	}
	g.set(func() { g.refuse = func(w http.ResponseWriter, _ *http.Request) bool { panic(http.ErrAbortHandler) } })
	if st := s.Download(ctx); st.State != StateAvailable || st.Error != "The update could not be downloaded: GitHub could not be reached. Try again." {
		t.Fatalf("failed download: %+v", st)
	}
	works()
	if st := s.Download(ctx); st.State != StateReady || st.Error != "" {
		t.Fatalf("second download: %+v", st)
	}
	if st := s.Check(ctx); st.State != StateReady || st.Error != "" {
		t.Fatalf("ready, then the same release: %+v", st)
	}
	broken()
	if st := s.Check(ctx); st.State != StateReady || st.Error == "" {
		t.Fatalf("ready, then a failed check: %+v", st)
	}
	works()
	releases := g.releases
	g.set(func() { g.releases = nil })
	if st := s.Check(ctx); st.State != StateReady || st.AvailableVersion != "0.9.4" || st.Error != "" {
		t.Fatalf("ready, then no release: %+v", st)
	}
	g.set(func() { g.releases = releases })

	// A newer release replaces the version and the downloaded installer together.
	g.addRelease("v0.9.5", false, release(t, priv, "0.9.5", []byte("five")))
	if st := s.Check(ctx); st.State != StateAvailable || st.AvailableVersion != "0.9.5" {
		t.Fatalf("newer release: %+v", st)
	}
	if err := s.Install(); err == nil {
		t.Fatal("the installer of 0.9.4 could be started as 0.9.5")
	}
	if st := s.Download(ctx); st.State != StateReady {
		t.Fatalf("%+v", st)
	}
	if b, _ := os.ReadFile(s.installer); string(b) != "five" {
		t.Fatalf("installer content %q", b)
	}
}

// The files of a release can be uploaded again, for example to correct the notes. GitHub then gives them new addresses.
func TestKnownUpdateFollowsFilesThatWereUploadedAgain(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	ctx := context.Background()
	m := manifestFor("0.9.4", []byte("four"))
	upload := func(notes string) {
		m.Notes = notes
		data, sig := signed(t, m, priv)
		g.set(func() { g.releases, g.assets = nil, map[int64][]byte{} })
		g.addRelease("v0.9.4", false, map[string][]byte{ManifestAsset: data, SignatureAsset: sig, m.Installer.Name: []byte("four")})
	}
	upload("first")
	s := newService(t, g, pub, "0.9.3")
	s.Check(ctx)

	upload("second")
	if st := s.Download(ctx); st.State != StateAvailable || st.Error == "" {
		t.Fatalf("the old address still works: %+v", st)
	}
	if st := s.Check(ctx); st.State != StateAvailable || st.Notes != "second" {
		t.Fatalf("%+v", st)
	}
	if st := s.Download(ctx); st.State != StateReady {
		t.Fatalf("the update cannot be downloaded any more: %+v", st)
	}

	upload("third")
	if st := s.Check(ctx); st.State != StateReady || st.Notes != "third" || s.installer == "" {
		t.Fatalf("the downloaded installer was given up: %+v", st)
	}
}

// Problems of this PC are told without paths, with what to do next.
func TestLocalProblemsAreToldInPlainWords(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.4", false, release(t, priv, "0.9.4", []byte("four")))
	s := newService(t, g, pub, "0.9.3")
	plain := func(text, start string) {
		t.Helper()
		if !strings.HasPrefix(text, start+": ") || !strings.HasSuffix(text, ". Try again.") ||
			strings.Contains(text, "..") || strings.Contains(text, filepath.Dir(s.stateDir)) {
			t.Fatalf("text %q", text)
		}
	}
	s.Check(context.Background())
	if err := os.WriteFile(s.stateDir, nil, 0o644); err != nil { // a file where the folder has to be
		t.Fatal(err)
	}
	plain(s.Download(context.Background()).Error, "The update could not be downloaded")
	if err := os.Remove(s.stateDir); err != nil {
		t.Fatal(err)
	}
	if st := s.Download(context.Background()); st.State != StateReady {
		t.Fatalf("%+v", st)
	}
	s.SelfExe = func() (string, error) { return filepath.Join(s.stateDir, "missing.exe"), nil }
	err := s.Install()
	if err == nil {
		t.Fatal("a missing program was accepted")
	}
	plain(err.Error(), "The update could not be started")
	if st := s.Status(); st.State != StateReady || st.Error != err.Error() {
		t.Fatalf("%+v", st)
	}

	if runtime.GOOS == "windows" {
		full := &fs.PathError{Op: "write", Path: `C:\folder\setup.exe.partial`, Err: syscall.Errno(112)}
		want := "The update could not be downloaded: There is not enough space on the disk. Free some space and try again."
		if got := userText("The update could not be downloaded", full, "Try again."); got != want {
			t.Fatalf("full drive: %q", got)
		}
	}
}

// A test build can never be updated by a release, so the signing step must be able to recognise it.
func TestBuildsWithTestUpdatesAreRecognised(t *testing.T) {
	if !ReleaseUpdates() {
		t.Fatal("a normal build counts as a test build")
	}
	for name, setting := range map[string]*string{"key": &publicKeyBase64, "server": &testReleaseAPI} {
		old := *setting
		*setting = "http://127.0.0.1:1"
		if ReleaseUpdates() {
			t.Errorf("a build with a test %s counts as a release", name)
		}
		*setting = old
	}
}

// A check that is still running does not disturb the update that the user has started meanwhile.
func TestCheckDuringDownloadKeepsTheDownload(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.4", false, release(t, priv, "0.9.4", []byte("four")))
	s := newService(t, g, pub, "0.9.3")
	s.Check(context.Background())

	g.addRelease("v0.9.5", false, release(t, priv, "0.9.5", []byte("five")))
	g.set(func() {
		g.refuse = func(_ http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/releases") {
				s.set(func(st *Status) { st.State = StateDownloading }) // the click arrives while GitHub answers
			}
			return false
		}
	})
	if st := s.Check(context.Background()); st.State != StateDownloading || st.AvailableVersion != "0.9.4" || s.available.Manifest.Version != "0.9.4" {
		t.Fatalf("%+v", st)
	}
}

func TestDownloadedInstallerIsFoundAgainAfterARestart(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.4", false, release(t, priv, "0.9.4", []byte("four")))
	first := newService(t, g, pub, "0.9.3")
	first.Check(context.Background())
	if st := first.Download(context.Background()); st.State != StateReady {
		t.Fatalf("%+v", st)
	}

	second := NewService(Options{CurrentVersion: "0.9.3", DataDir: filepath.Dir(first.stateDir), Client: g.client(pub)})
	second.Check(context.Background())
	before := g.requestCount()
	if st := second.Download(context.Background()); st.State != StateReady || second.installer != first.installer {
		t.Fatalf("%+v", st)
	}
	if g.requestCount() != before {
		t.Fatal("the complete installer was downloaded a second time")
	}
}

func TestAutomaticCheckIsRepeatedOnceAfterAFailure(t *testing.T) {
	pub, _ := testKey(t)
	g := newFakeGitHub(t)
	asked := make(chan struct{}, 10)
	g.refuse = func(w http.ResponseWriter, _ *http.Request) bool {
		asked <- struct{}{}
		w.WriteHeader(500)
		return true
	}
	s := newService(t, g, pub, "0.9.3")
	s.checkRetry = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx, 0, time.Hour); close(done) }()
	defer func() { cancel(); <-done }()
	for range 2 {
		select {
		case <-asked:
		case <-time.After(30 * time.Second):
			t.Fatal("the failed check was not repeated")
		}
	}
	select {
	case <-asked:
		t.Fatal("a third attempt before the next daily check")
	case <-time.After(200 * time.Millisecond):
	}
}
