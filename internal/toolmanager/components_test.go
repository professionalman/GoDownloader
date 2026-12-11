package toolmanager

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// fakeCompRelease is one release served by fakeCompGitHub.
type fakeCompRelease struct {
	Tag    string
	Files  map[string][]byte
	Pre    bool
	Draft  bool
	assets []map[string]any
}

type fakeCompGitHub struct {
	srv      *httptest.Server
	mu       sync.Mutex
	repos    map[string][]*fakeCompRelease
	byID     map[int64][]byte
	nextID   int64
	requests []string
}

func newFakeCompGitHub(t *testing.T) *fakeCompGitHub {
	g := &fakeCompGitHub{repos: map[string][]*fakeCompRelease{}, byID: map[int64][]byte{}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.requests = append(g.requests, r.URL.Path)
		var id int64
		if i := strings.Index(r.URL.Path, "/releases/assets/"); i >= 0 {
			fmt.Sscanf(r.URL.Path[i+len("/releases/assets/"):], "%d", &id)
			_, _ = w.Write(g.byID[id])
			return
		}
		repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/releases")
		var out []map[string]any
		for _, rel := range g.repos[repo] {
			out = append(out, map[string]any{"tag_name": rel.Tag, "draft": rel.Draft, "prerelease": rel.Pre, "assets": rel.assets})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

// add puts a release first (GitHub lists newest first).
func (g *fakeCompGitHub) add(repo string, rel *fakeCompRelease) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for name, data := range rel.Files {
		g.nextID++
		g.byID[g.nextID] = data
		rel.assets = append(rel.assets, map[string]any{"id": g.nextID, "name": name, "size": len(data)})
	}
	g.repos[repo] = append([]*fakeCompRelease{rel}, g.repos[repo]...)
}

func compZipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func compSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// componentTestManager answers version probes by file content: "ok:<text>" prints <text>, anything else fails.
func componentTestManager(t *testing.T, g *fakeCompGitHub) *Manager {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("managed components are Windows-only")
	}
	m := New(filepath.Join(t.TempDir(), "data"), newMockExecutionRepo())
	m.componentClientFn = func() *releaseClient {
		c := newReleaseClient(nil)
		c.apiBase, c.requireHTTPS, c.allowedHosts = g.srv.URL, false, map[string]bool{"127.0.0.1": true}
		return c
	}
	m.lookPathFn = func(file string) (string, error) { return "", fmt.Errorf("%s not on PATH", file) }
	m.execCommandFn = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		b, _ := os.ReadFile(name)
		if text, ok := strings.CutPrefix(string(b), "ok:"); ok {
			return exec.CommandContext(ctx, "cmd", "/c", "echo "+text)
		}
		return exec.CommandContext(ctx, "cmd", "/c", "exit 3")
	}
	return m
}

func ffmpegRelease(t *testing.T, tag, branch string, ffmpegExe string) *fakeCompRelease {
	archive := fmt.Sprintf("ffmpeg-n%s-34-g0cad0744d7-win64-gpl-%s.zip", branch, branch)
	old := "ffmpeg-n7.1.3-win64-gpl-7.1.zip"
	z := compZipOf(t, map[string]string{
		"ffmpeg-x/bin/ffmpeg.exe":  ffmpegExe,
		"ffmpeg-x/bin/ffprobe.exe": "ok:ffprobe version " + branch,
		"ffmpeg-x/doc/readme.txt":  "docs",
	})
	zOld := compZipOf(t, map[string]string{"x/bin/ffmpeg.exe": "ok:ffmpeg version 7.1", "x/bin/ffprobe.exe": "ok:ffprobe version 7.1"})
	sums := fmt.Sprintf("%s  %s\n%s  %s\n%s  ffmpeg-master-latest-win64-gpl.zip\n", compSHA(z), archive, compSHA(zOld), old, strings.Repeat("0", 64))
	return &fakeCompRelease{Tag: tag, Files: map[string][]byte{archive: z, old: zOld, "checksums.sha256": []byte(sums), "ffmpeg-master-latest-win64-gpl.zip": []byte("master")}}
}

func TestInstallFFmpegPicksStableBranchAndActivates(t *testing.T) {
	g := newFakeCompGitHub(t)
	g.add("FFmpeg-Builds/FFmpeg-Builds", &fakeCompRelease{Tag: "latest", Files: map[string][]byte{"checksums.sha256": []byte("x")}}) // rolling tag: skipped
	g.add("FFmpeg-Builds/FFmpeg-Builds", ffmpegRelease(t, "autobuild-2026-12-11-12-45", "9.1", "ok:ffmpeg version 9.1"))
	m := componentTestManager(t, g)
	ctx := context.Background()
	if st := m.ComponentStatus(ComponentFFmpeg); st.Installed || !st.CanInstall {
		t.Fatalf("%+v", st)
	}
	res, err := m.InstallComponent(ctx, ComponentFFmpeg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || !res.RestartRequired || res.Version != "9.1-34-g0cad0744d7" {
		t.Fatalf("%+v", res)
	}
	ff := m.ManagedComponentPath(ComponentFFmpeg, "ffmpeg.exe")
	if ff == "" || m.ManagedComponentPath(ComponentFFmpeg, "ffprobe.exe") == "" || m.ManagedComponentPath(ComponentFFmpeg, "readme.txt") != "" {
		t.Fatal("installed files")
	}
	if st := m.ComponentStatus(ComponentFFmpeg); !st.Installed || st.Version != res.Version || st.Source != "github.com/FFmpeg-Builds/FFmpeg-Builds" {
		t.Fatalf("%+v", st)
	}
	again, err := m.InstallComponent(ctx, ComponentFFmpeg)
	if err != nil || again.Changed {
		t.Fatalf("reinstall of the active version: %+v %v", again, err)
	}
	// Resolution: managed FFmpeg is used (no configured path, nothing on PATH); the running engine had none.
	m.SetEngineFFmpegPath("")
	info, err := m.Resolve(ctx, ToolFFmpeg)
	if err != nil || info.ExecutablePath != ff || info.OwnershipMode != OwnershipManaged {
		t.Fatalf("resolve: %+v %v", info, err)
	}
	st := m.MediaDependencies(ctx)
	if st.FFmpeg.Source != DependencySourceManaged || !st.FFmpeg.RestartRequired || !st.ManagedFFmpeg.Installed || st.FFprobe.State != DependencyAvailable {
		t.Fatalf("media dependencies: %+v %+v", st.FFmpeg, st.FFprobe)
	}
	// A configured FFmpeg still wins.
	dir := t.TempDir()
	cfg := filepath.Join(dir, "ffmpeg.exe")
	_ = os.WriteFile(cfg, []byte("ok:ffmpeg version 6.0"), 0o755)
	m.RegisterConfig(ToolFFmpeg, cfg)
	if info, _ := m.Resolve(ctx, ToolFFmpeg); info.ExecutablePath != cfg {
		t.Fatalf("configured FFmpeg must win: %+v", info)
	}
}

func TestInstallFFmpegUpdateKeepsPreviousAndPrunes(t *testing.T) {
	g := newFakeCompGitHub(t)
	g.add("FFmpeg-Builds/FFmpeg-Builds", ffmpegRelease(t, "autobuild-1", "8.1", "ok:ffmpeg version 8.1"))
	m := componentTestManager(t, g)
	ctx := context.Background()
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err != nil {
		t.Fatal(err)
	}
	first, _ := m.readActive(ComponentFFmpeg)
	g.add("FFmpeg-Builds/FFmpeg-Builds", ffmpegRelease(t, "autobuild-2", "9.1", "ok:ffmpeg version 9.1"))
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err != nil {
		t.Fatal(err)
	}
	second, _ := m.readActive(ComponentFFmpeg)
	if second.PreviousDir != first.Dir || second.Release != "autobuild-2" {
		t.Fatalf("second %+v first %+v", second, first)
	}
	g.add("FFmpeg-Builds/FFmpeg-Builds", ffmpegRelease(t, "autobuild-3", "9.2", "ok:ffmpeg version 9.2"))
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err != nil {
		t.Fatal(err)
	}
	third, _ := m.readActive(ComponentFFmpeg)
	if _, err := os.Stat(filepath.Join(m.componentDir(ComponentFFmpeg), first.Dir)); !os.IsNotExist(err) {
		t.Fatal("versions older than the previous one must be removed")
	}
	if _, err := os.Stat(filepath.Join(m.componentDir(ComponentFFmpeg), third.PreviousDir)); err != nil {
		t.Fatal("previous version not kept")
	}
	entries, _ := os.ReadDir(m.componentDir(ComponentFFmpeg))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("leftover %s", e.Name())
		}
	}
}

func TestInstallFailuresLeaveActiveVersion(t *testing.T) {
	g := newFakeCompGitHub(t)
	g.add("FFmpeg-Builds/FFmpeg-Builds", ffmpegRelease(t, "autobuild-1", "8.1", "ok:ffmpeg version 8.1"))
	m := componentTestManager(t, g)
	ctx := context.Background()
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err != nil {
		t.Fatal(err)
	}
	good, _ := m.readActive(ComponentFFmpeg)

	// A program that does not run is never activated.
	g.add("FFmpeg-Builds/FFmpeg-Builds", ffmpegRelease(t, "autobuild-2", "9.1", "not an executable"))
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err == nil || !strings.Contains(err.Error(), "does not run") {
		t.Fatalf("broken build accepted: %v", err)
	}
	// An archive that does not match the published checksum is refused.
	bad := ffmpegRelease(t, "autobuild-3", "9.2", "ok:ffmpeg version 9.2")
	for name := range bad.Files {
		if strings.HasPrefix(name, "ffmpeg-n9.2") {
			bad.Files[name] = append(bad.Files[name], 'x')
		}
	}
	g.add("FFmpeg-Builds/FFmpeg-Builds", bad)
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("tampered archive accepted: %v", err)
	}
	// An archive without ffprobe is refused.
	z := compZipOf(t, map[string]string{"x/bin/ffmpeg.exe": "ok:ffmpeg version 9.3"})
	name := "ffmpeg-n9.3-1-gabc-win64-gpl-9.3.zip"
	g.add("FFmpeg-Builds/FFmpeg-Builds", &fakeCompRelease{Tag: "autobuild-4", Files: map[string][]byte{name: z, "checksums.sha256": []byte(compSHA(z) + "  " + name + "\n")}})
	if _, err := m.InstallComponent(ctx, ComponentFFmpeg); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("incomplete archive accepted: %v", err)
	}
	if now, _ := m.readActive(ComponentFFmpeg); now.Dir != good.Dir {
		t.Fatalf("active version changed by a failed install: %+v", now)
	}
	if _, err := m.InstallComponent(ctx, "curl"); err == nil {
		t.Fatal("unknown component accepted")
	}
}

func TestInstallDenoWithPowerShellChecksum(t *testing.T) {
	g := newFakeCompGitHub(t)
	z := compZipOf(t, map[string]string{"deno.exe": "ok:deno 2.9.9 (stable, release, x86_64-pc-windows-msvc)"})
	sum := fmt.Sprintf("\nAlgorithm : SHA256\nHash      : %s\nPath      : C:\\a\\deno\\deno-x86_64-pc-windows-msvc.zip\n", strings.ToUpper(compSHA(z)))
	g.add("denoland/deno", &fakeCompRelease{Tag: "v3.0.0-rc.1", Pre: true, Files: map[string][]byte{"deno-x86_64-pc-windows-msvc.zip": []byte("rc"), "deno-x86_64-pc-windows-msvc.zip.sha256sum": []byte("x")}})
	g.mu.Lock()
	g.repos["denoland/deno"] = nil
	g.mu.Unlock()
	g.add("denoland/deno", &fakeCompRelease{Tag: "v2.9.9", Files: map[string][]byte{"deno-x86_64-pc-windows-msvc.zip": z, "deno-x86_64-pc-windows-msvc.zip.sha256sum": []byte(sum)}})
	g.add("denoland/deno", &fakeCompRelease{Tag: "v3.0.0-rc.1", Pre: true, Files: map[string][]byte{"deno-x86_64-pc-windows-msvc.zip": []byte("rc"), "deno-x86_64-pc-windows-msvc.zip.sha256sum": []byte("x")}})
	m := componentTestManager(t, g)
	ctx := context.Background()
	if st := m.MediaDependencies(ctx).JavaScriptRuntime; st.Detected {
		t.Fatalf("%+v", st)
	}
	res, err := m.InstallComponent(ctx, ComponentDeno)
	if err != nil || res.Version != "2.9.9" {
		t.Fatalf("%+v %v", res, err)
	}
	deno := m.ManagedComponentPath(ComponentDeno, "deno.exe")
	if deno == "" {
		t.Fatal("deno not installed")
	}
	m.SetEngineDenoDir("") // the engine started without managed Deno
	js := m.MediaDependencies(ctx).JavaScriptRuntime
	if !js.Detected || js.Source != DependencySourceManaged || !js.RestartRequired {
		t.Fatalf("%+v", js)
	}
	m.SetEngineDenoDir(filepath.Dir(deno))
	if js := m.MediaDependencies(ctx).JavaScriptRuntime; js.RestartRequired {
		t.Fatalf("engine already uses it: %+v", js)
	}
}

func TestComponentHelpers(t *testing.T) {
	for in, want := range map[string]string{"9.1-34-g0cad": "9.1-34-g0cad", "../x": "..x", "": "v", "a b/c": "abc"} {
		if got := safeDirName(in); got != want {
			t.Errorf("safeDirName(%q) = %q", in, got)
		}
	}
	if _, err := denoSpec.sumOf([]byte("nothing here"), ""); err == nil {
		t.Error("missing deno hash accepted")
	}
	if h, err := denoSpec.sumOf([]byte(strings.Repeat("ab", 32)+"  deno.zip"), ""); err != nil || h != strings.Repeat("ab", 32) {
		t.Errorf("plain sha256sum format: %q %v", h, err)
	}
	if _, err := ffmpegSpec.sumOf([]byte("x  other.zip"), "a.zip"); err == nil {
		t.Error("unlisted archive accepted")
	}
	if err := extractComponent(filepath.Join(t.TempDir(), "missing.zip"), t.TempDir(), nil); err == nil {
		t.Error("missing archive accepted")
	}
	m := New(filepath.Join(t.TempDir(), "data"), newMockExecutionRepo())
	_ = os.MkdirAll(m.componentDir(ComponentDeno), 0o755)
	_ = os.WriteFile(filepath.Join(m.componentDir(ComponentDeno), "active.json"), []byte(`{"dir":"..\\evil"}`), 0o644)
	if m.ManagedComponentPath(ComponentDeno, "deno.exe") != "" {
		t.Error("an active.json pointing outside the component folder must be ignored")
	}
	if st := m.ComponentStatus("nope"); st.Reason == "" {
		t.Error("unknown component status")
	}
}

func TestReleaseClientRateLimitMessage(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "primary":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1797016113")
			w.WriteHeader(http.StatusForbidden)
		case "secondary":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	c := newReleaseClient(nil)
	c.apiBase, c.requireHTTPS, c.allowedHosts = srv.URL, false, map[string]bool{"127.0.0.1": true}

	for _, tc := range []struct{ mode, want string }{
		{"primary", "download limit for this network has been reached; try again after "},
		{"secondary", "download limit for this network has been reached; try again after "},
		{"plain", "unexpected HTTP 403"},
	} {
		mode = tc.mode
		_, err := c.listReleases(context.Background(), "/repos/x/y/releases")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.mode, err, tc.want)
		}
	}
}
