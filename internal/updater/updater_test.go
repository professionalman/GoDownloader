package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func manifestFor(version string, installer []byte) Manifest {
	sum := sha256.Sum256(installer)
	return Manifest{Schema: 1, App: AppName, Version: version, Notes: "notes " + version,
		Installer: Installer{Name: "GoDownloader-Setup-" + version + ".exe", Size: int64(len(installer)), SHA256: hex.EncodeToString(sum[:])}}
}

func signed(t *testing.T, m Manifest, priv ed25519.PrivateKey) ([]byte, []byte) {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)))
}

func TestVersionCompare(t *testing.T) {
	order := []string{"0.9.1-alpha", "0.9.1-alpha.1", "0.9.1-alpha.beta", "0.9.1-beta", "0.9.1-beta.2", "0.9.1-beta.11", "0.9.1-rc.1", "0.9.1", "0.9.2", "0.10.0", "1.0.0"}
	for i := 0; i < len(order)-1; i++ {
		a, _ := ParseVersion(order[i])
		b, _ := ParseVersion(order[i+1])
		if a.Compare(b) != -1 || b.Compare(a) != 1 {
			t.Errorf("%s should sort before %s", order[i], order[i+1])
		}
	}
	v, err := ParseVersion("v1.2.3+build.5")
	if err != nil || v.String() != "1.2.3" || v.Compare(v) != 0 {
		t.Fatalf("%v %v", v, err)
	}
	for _, bad := range []string{"(devel)", "1.2", "", "1.2.3.4"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestVerifyManifest(t *testing.T) {
	pub, priv := testKey(t)
	m := manifestFor("0.9.2", []byte("installer"))
	data, sig := signed(t, m, priv)
	got, err := VerifyManifest(data, sig, []ed25519.PublicKey{pub})
	if err != nil || got.Version != "0.9.2" {
		t.Fatalf("%v %v", got, err)
	}
	otherPub, _ := testKey(t)
	if _, err := VerifyManifest(data, sig, []ed25519.PublicKey{otherPub}); !errors.Is(err, ErrBadSignature) {
		t.Fatal("a signature by another key must be rejected")
	}
	tampered := []byte(strings.Replace(string(data), "0.9.2", "9.9.9", 1))
	if _, err := VerifyManifest(tampered, sig, []ed25519.PublicKey{pub}); !errors.Is(err, ErrBadSignature) {
		t.Fatal("a changed manifest must be rejected")
	}
	if _, err := VerifyManifest(data, []byte("not base64!"), []ed25519.PublicKey{pub}); !errors.Is(err, ErrBadSignature) {
		t.Fatal("garbage signature accepted")
	}
	if _, err := VerifyManifest(data, sig, nil); err == nil {
		t.Fatal("missing key accepted")
	}
	for name, mutate := range map[string]func(*Manifest){
		"schema":    func(m *Manifest) { m.Schema = 2 },
		"app":       func(m *Manifest) { m.App = "Other" },
		"path name": func(m *Manifest) { m.Installer.Name = `..\GoDownloader-Setup-1.exe` },
		"size":      func(m *Manifest) { m.Installer.Size = 0 },
		"huge":      func(m *Manifest) { m.Installer.Size = MaxInstallerBytes + 1 },
		"sha":       func(m *Manifest) { m.Installer.SHA256 = "abc" },
		"version":   func(m *Manifest) { m.Version = "latest" },
	} {
		bad := m
		mutate(&bad)
		d, s := signed(t, bad, priv)
		if _, err := VerifyManifest(d, s, []ed25519.PublicKey{pub}); err == nil {
			t.Errorf("%s: invalid manifest accepted", name)
		}
	}
	if len(PublicKeys()) == 0 {
		t.Fatal("the application must have a built-in update key")
	}
}

// fakeGitHub serves releases like the GitHub API (asset downloads via the API URL).
type fakeGitHub struct {
	srv      *httptest.Server
	mu       sync.Mutex
	releases []map[string]any
	assets   map[int64][]byte
	nextID   int64
	requests int
	refuse   func(w http.ResponseWriter, r *http.Request) bool // answers a request itself when it returns true
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{assets: map[int64][]byte{}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.requests++
		if g.refuse != nil && g.refuse(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/releases") {
			_ = json.NewEncoder(w).Encode(g.releases)
			return
		}
		var id int64
		if _, err := fmt.Sscanf(r.URL.Path, "/assets/%d", &id); err == nil {
			if r.Header.Get("Accept") != "application/octet-stream" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write(g.assets[id])
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) addRelease(tag string, draft bool, files map[string][]byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var assets []map[string]any
	for name, data := range files {
		g.nextID++
		g.assets[g.nextID] = data
		assets = append(assets, map[string]any{"id": g.nextID, "name": name, "size": len(data), "url": fmt.Sprintf("%s/assets/%d", g.srv.URL, g.nextID)})
	}
	g.releases = append(g.releases, map[string]any{"tag_name": tag, "draft": draft, "assets": assets})
}

func (g *fakeGitHub) client(pub ed25519.PublicKey) *Client {
	c := NewClient([]ed25519.PublicKey{pub})
	c.HTTP.Transport.(*http.Transport).Proxy = nil // the proxy settings of this PC do not matter here
	c.APIBase = g.srv.URL
	c.RequireHTTPS = false
	c.AllowedHosts = map[string]bool{"127.0.0.1": true}
	return c
}

func release(t *testing.T, priv ed25519.PrivateKey, version string, installer []byte) map[string][]byte {
	m := manifestFor(version, installer)
	data, sig := signed(t, m, priv)
	return map[string][]byte{ManifestAsset: data, SignatureAsset: sig, m.Installer.Name: installer}
}

func TestClientFindsNewestSignedReleaseAndDownloads(t *testing.T) {
	pub, priv := testKey(t)
	_, otherPriv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.1", false, release(t, priv, "0.9.1", []byte("old")))
	g.addRelease("v0.9.3", false, release(t, priv, "0.9.3", []byte("newest installer bytes")))
	g.addRelease("v0.9.2", false, release(t, priv, "0.9.2", []byte("middle")))
	g.addRelease("v9.0.0", false, release(t, otherPriv, "9.0.0", []byte("forged"))) // wrong key: ignored
	g.addRelease("v9.9.9", true, release(t, priv, "9.9.9", []byte("draft")))        // drafts ignored
	g.addRelease("v0.9.4", false, map[string][]byte{"notes.txt": []byte("no manifest")})
	c := g.client(pub)

	cur, _ := ParseVersion("0.9.1")
	av, err := c.Latest(context.Background(), cur)
	if err != nil || av == nil || av.Manifest.Version != "0.9.3" {
		t.Fatalf("%+v %v", av, err)
	}
	dir := t.TempDir()
	var last int64
	path, err := c.Download(context.Background(), av, dir, func(done, total int64) { last = done })
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "newest installer bytes" || last != int64(len(b)) || filepath.Base(path) != "GoDownloader-Setup-0.9.3.exe" {
		t.Fatalf("download %q %d", b, last)
	}
	// A second download reuses the verified file.
	if p2, err := c.Download(context.Background(), av, dir, nil); err != nil || p2 != path {
		t.Fatal(err)
	}

	newest, _ := ParseVersion("0.9.3")
	if av, err := c.Latest(context.Background(), newest); err != nil || av != nil {
		t.Fatalf("up to date: %+v %v", av, err)
	}
}

func TestClientRejectsTamperedInstallerAndForeignHosts(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	files := release(t, priv, "1.0.0", []byte("genuine installer"))
	files["GoDownloader-Setup-1.0.0.exe"] = []byte("evil installer!!!") // same size, different bytes
	g.addRelease("v1.0.0", false, files)
	c := g.client(pub)
	cur, _ := ParseVersion("0.9.1")
	av, err := c.Latest(context.Background(), cur)
	if err != nil || av == nil {
		t.Fatalf("%v %v", av, err)
	}
	dir := t.TempDir()
	if _, err := c.Download(context.Background(), av, dir, nil); err == nil {
		t.Fatal("tampered installer accepted")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("rejected download left files: %v", entries)
	}

	only, _ := testKey(t)
	g2 := newFakeGitHub(t)
	g2.addRelease("v2.0.0", false, release(t, priv, "2.0.0", []byte("x")))
	if av, err := g2.client(only).Latest(context.Background(), cur); av != nil || err != nil {
		t.Fatalf("a forged release must be skipped: %+v %v", av, err)
	}
	strict := NewClient([]ed25519.PublicKey{pub})
	strict.APIBase = g.srv.URL // http and 127.0.0.1: not allowed in production
	if _, err := strict.Latest(context.Background(), cur); err == nil {
		t.Fatal("production client must refuse non-HTTPS and non-GitHub hosts")
	}
}

func TestServiceFlow(t *testing.T) {
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.2", false, release(t, priv, "0.9.2", []byte("installer-0.9.2")))
	data := t.TempDir()
	s := NewService(Options{CurrentVersion: "0.9.1", DataDir: data, DBPath: filepath.Join(data, "d.db"), Keys: []ed25519.PublicKey{pub}, Client: g.client(pub)})
	if st := s.Status(); st.State != StateIdle {
		t.Fatalf("%+v", st)
	}
	if err := s.Install(); err == nil {
		t.Fatal("install without a downloaded update")
	}
	if st := s.Check(context.Background()); st.State != StateAvailable || st.AvailableVersion != "0.9.2" || st.Notes != "notes 0.9.2" || st.LastChecked == nil {
		t.Fatalf("%+v", st)
	}
	if st := s.Download(context.Background()); st.State != StateReady || st.Downloaded != int64(len("installer-0.9.2")) {
		t.Fatalf("%+v", st)
	}
	self := filepath.Join(t.TempDir(), "GoDownloader.exe")
	_ = os.WriteFile(self, []byte("current program"), 0o755)
	s.SelfExe = func() (string, error) { return self, nil }
	var helperExe, planPath string
	s.StartHelper = func(h, p string) error { helperExe, planPath = h, p; return nil }
	quit := make(chan struct{})
	s.Quit = func() { close(quit) }
	if err := s.Install(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-quit:
	case <-time.After(2 * time.Second):
		t.Fatal("application not asked to quit")
	}
	if b, _ := os.ReadFile(helperExe); string(b) != "current program" {
		t.Fatal("helper is not a copy of the running program")
	}
	var plan Plan
	b, _ := os.ReadFile(planPath)
	if err := json.Unmarshal(b, &plan); err != nil || plan.ToVersion != "0.9.2" || plan.FromVersion != "0.9.1" || plan.TargetExe != self || plan.WaitPID != os.Getpid() {
		t.Fatalf("plan %+v %v", plan, err)
	}

	if st := NewService(Options{CurrentVersion: "(devel)", DataDir: data, Keys: []ed25519.PublicKey{pub}}).Status(); st.State != StateUnsupported {
		t.Fatalf("development build: %+v", st)
	}
	if st := NewService(Options{CurrentVersion: "1.0.0", DataDir: data}).Status(); st.State != StateUnsupported {
		t.Fatalf("no key: %+v", st)
	}
	g.mu.Lock()
	g.releases = nil
	g.mu.Unlock()
	s2 := NewService(Options{CurrentVersion: "0.9.2", DataDir: t.TempDir(), Keys: []ed25519.PublicKey{pub}, Client: g.client(pub)})
	if st := s2.Check(context.Background()); st.State != StateUpToDate {
		t.Fatalf("%+v", st)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s2.Run(ctx, time.Millisecond, time.Hour); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
}

// helperEnv builds a helper with fake processes around a real target file.
type helperEnv struct {
	h         *Helper
	target    string
	state     string
	started   []string
	installed bool
}

func newHelperEnv(t *testing.T, installerExit int, newVersionHealthy bool) *helperEnv {
	dir := t.TempDir()
	e := &helperEnv{target: filepath.Join(dir, "GoDownloader.exe"), state: filepath.Join(dir, "updates")}
	_ = os.WriteFile(e.target, []byte("version 0.9.1"), 0o755)
	_ = writeJSON(filepath.Join(e.state, planFile), map[string]string{"pending": "yes"})
	p := Plan{FromVersion: "0.9.1", ToVersion: "0.9.2", Installer: "setup.exe", TargetExe: e.target, DBPath: filepath.Join(dir, "d.db"), WaitPID: 123, StateDir: e.state}
	e.h = &Helper{Plan: p, ExitTimeout: time.Second, HealthTimeout: 300 * time.Millisecond, Poll: 10 * time.Millisecond,
		WaitExit: func(int, time.Duration) error { return nil },
		LockFree: func(string) bool { return true },
		RunInstaller: func(string) (int, error) {
			if installerExit == 0 {
				_ = os.WriteFile(e.target, []byte("version 0.9.2"), 0o755)
				e.installed = true
			} else {
				_ = os.WriteFile(e.target, []byte("half-written"), 0o755) // a failing installer may leave damage
			}
			return installerExit, nil
		},
		StartApp: func(exe string) (int, <-chan int, error) {
			b, _ := os.ReadFile(exe)
			e.started = append(e.started, string(b))
			if string(b) == "version 0.9.2" && newVersionHealthy {
				MarkHealthy(e.state, "0.9.2")
			}
			return 999, nil, nil
		},
		StopApp: func(int) {},
	}
	return e
}

func TestHelperUpdates(t *testing.T) {
	e := newHelperEnv(t, 0, true)
	res := e.h.Run()
	if res.Outcome != OutcomeUpdated || !e.installed {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(e.target); string(b) != "version 0.9.2" || len(e.started) != 1 {
		t.Fatalf("target %q started %v", b, e.started)
	}
	if r := LastResult(e.state); r == nil || r.Outcome != OutcomeUpdated || r.To != "0.9.2" {
		t.Fatalf("result %+v", r)
	}
	if _, err := os.Stat(filepath.Join(e.state, planFile)); !os.IsNotExist(err) {
		t.Fatal("plan not removed")
	}
	if b, _ := os.ReadFile(filepath.Join(e.state, "rollback", "GoDownloader.exe")); string(b) != "version 0.9.1" {
		t.Fatal("previous version not kept")
	}
}

func TestHelperRollsBackWhenInstallerFails(t *testing.T) {
	e := newHelperEnv(t, 2, true)
	res := e.h.Run()
	if res.Outcome != OutcomeRolledBack || !strings.Contains(res.Reason, "exit code 2") {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(e.target); string(b) != "version 0.9.1" {
		t.Fatalf("previous version not restored: %q", b)
	}
	if len(e.started) != 1 || e.started[0] != "version 0.9.1" {
		t.Fatalf("started %v", e.started)
	}
}

func TestHelperRollsBackWhenNewVersionIsUnhealthy(t *testing.T) {
	e := newHelperEnv(t, 0, false)
	stopped := false
	e.h.StopApp = func(int) { stopped = true }
	res := e.h.Run()
	if res.Outcome != OutcomeRolledBack || res.Reason != "the new version did not start correctly" || !stopped {
		t.Fatalf("%+v stopped=%v", res, stopped)
	}
	if b, _ := os.ReadFile(e.target); string(b) != "version 0.9.1" {
		t.Fatalf("previous version not restored: %q", b)
	}
	if len(e.started) != 2 || e.started[1] != "version 0.9.1" {
		t.Fatalf("started %v", e.started)
	}
}

func TestHelperDoesNothingWhileAppRuns(t *testing.T) {
	e := newHelperEnv(t, 0, true)
	e.h.LockFree = func(string) bool { return false }
	ran := false
	e.h.RunInstaller = func(string) (int, error) { ran = true; return 0, nil }
	res := e.h.Run()
	if res.Outcome != OutcomeFailed || ran {
		t.Fatalf("%+v installer ran=%v", res, ran)
	}
	noProgram := newHelperEnv(t, 0, true)
	_ = os.Remove(noProgram.target)
	res = noProgram.h.Run()
	if res.Outcome != OutcomeFailed || strings.Contains(res.Reason, noProgram.target) || strings.HasSuffix(res.Reason, ".") {
		t.Fatalf("%+v", res) // the page shows the reason inside a sentence
	}
	e2 := newHelperEnv(t, 0, true)
	e2.h.WaitExit = func(int, time.Duration) error { return errors.New("still running") }
	if res := e2.h.Run(); res.Outcome != OutcomeFailed {
		t.Fatalf("%+v", res)
	}
}

func TestRunHelperFromFileAndHealth(t *testing.T) {
	dir := t.TempDir()
	if _, err := RunHelperFromFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing plan accepted")
	}
	_ = os.WriteFile(filepath.Join(dir, "p.json"), []byte(`{"targetExe":""}`), 0o644)
	if _, err := RunHelperFromFile(filepath.Join(dir, "p.json")); err == nil {
		t.Fatal("incomplete plan accepted")
	}
	MarkHealthy(dir, "1.0.0") // no plan: nothing written
	if ReadHealth(dir) != "" {
		t.Fatal("health written without a pending update")
	}
	if err := waitProcessExit(os.Getpid(), 50*time.Millisecond); err == nil {
		t.Fatal("own process reported as exited")
	}
}
