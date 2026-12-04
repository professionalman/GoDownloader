package supportbundle

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/buildinfo"
)

// countingCtx reports context.Canceled starting from the failAt-th call to Err.
type countingCtx struct {
	context.Context
	calls  atomic.Int32
	failAt int32
}

func (c *countingCtx) Err() error {
	if c.calls.Add(1) >= c.failAt {
		return context.Canceled
	}
	return nil
}

// cancellingProvider cancels the build context while producing the snapshot.
type cancellingProvider struct{ cancel context.CancelFunc }

func (p cancellingProvider) Snapshot(context.Context) (CoreSnapshot, error) {
	p.cancel()
	return sampleCoreSnapshot(), nil
}

func noTempLeft(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".godownloader-support-") {
			t.Fatalf("residual temporary file: %s", f.Name())
		}
	}
}

func TestBuildCancelledAfterSnapshotCov(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := NewBuilder(cancellingProvider{cancel: cancel}, fakeBuildInfo).Build(ctx, filepath.Join(dir, "a.zip"), sampleHostSnapshot())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "a.zip")); !os.IsNotExist(statErr) {
		t.Fatal("destination must not be written")
	}
	noTempLeft(t, dir)
}

func TestBuildCancelledBeforeReplaceCov(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "a.zip")
	ctx := &countingCtx{Context: context.Background(), failAt: 3}
	replaced := false
	b := NewBuilder(&mockSnapshotProvider{snapshot: sampleCoreSnapshot()}, fakeBuildInfo)
	b.SetReplaceFnForTesting(func(string, string) error { replaced = true; return nil })
	_, err := b.Build(ctx, dest, sampleHostSnapshot())
	if !errors.Is(err, context.Canceled) || replaced {
		t.Fatalf("err = %v replaced = %v", err, replaced)
	}
	noTempLeft(t, dir)
}

func TestBuildProviderErrorWrappedCov(t *testing.T) {
	sentinel := errors.New("core down")
	_, err := NewBuilder(&mockSnapshotProvider{err: sentinel}, fakeBuildInfo).Build(context.Background(), filepath.Join(t.TempDir(), "x.zip"), HostSnapshot{})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "failed to collect core snapshot") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildPayloadCapCov(t *testing.T) {
	dir := t.TempDir()
	core := sampleCoreSnapshot()
	tools := make([]SafeToolDTO, 0, 6000)
	for i := 0; i < 6000; i++ {
		tools = append(tools, SafeToolDTO{Name: "ffmpeg", Version: "6.1.1", PlatformArch: "windows_amd64", Status: "active"})
	}
	core.Tools = tools
	_, err := NewBuilder(&mockSnapshotProvider{snapshot: core}, fakeBuildInfo).Build(context.Background(), filepath.Join(dir, "big.zip"), sampleHostSnapshot())
	if err == nil || !strings.Contains(err.Error(), "exceeds hard cap of 1048576 bytes") {
		t.Fatalf("err = %v", err)
	}
	noTempLeft(t, dir)
	if _, statErr := os.Stat(filepath.Join(dir, "big.zip")); !os.IsNotExist(statErr) {
		t.Fatal("oversized bundle must not be written")
	}
}

func TestBuildDestinationDirIsFileCov(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewBuilder(&mockSnapshotProvider{snapshot: sampleCoreSnapshot()}, fakeBuildInfo).Build(context.Background(), filepath.Join(blocker, "sub", "a.zip"), sampleHostSnapshot())
	if err == nil || !strings.Contains(err.Error(), "ensure destination directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildCreatesMissingDirAndDefaultBuildInfoCov(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "nested", "deeper", "bundle.zip")
	for name, b := range map[string]*Builder{
		"no info provider":  NewBuilder(&mockSnapshotProvider{snapshot: sampleCoreSnapshot()}),
		"nil info provider": NewBuilder(&mockSnapshotProvider{snapshot: sampleCoreSnapshot()}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := b.Build(context.Background(), dest, HostSnapshot{})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != "saved" || res.FileName != "bundle.zip" {
				t.Fatalf("res = %+v", res)
			}
			zr, err := zip.OpenReader(dest)
			if err != nil {
				t.Fatal(err)
			}
			defer zr.Close()
			if len(zr.File) != 9 {
				t.Fatalf("entries = %d", len(zr.File))
			}
			rc, err := zr.File[0].Open()
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			buf := make([]byte, 4096)
			n, _ := rc.Read(buf)
			want := buildinfo.Current().Version
			if !strings.Contains(string(buf[:n]), `"appVersion": "`+want+`"`) {
				t.Fatalf("manifest does not carry default build info %q: %s", want, buf[:n])
			}
		})
	}
	noTempLeft(t, filepath.Dir(dest))
}

func TestBuildReplaceFailureMessageCov(t *testing.T) {
	dir := t.TempDir()
	b := NewBuilder(&mockSnapshotProvider{snapshot: sampleCoreSnapshot()}, fakeBuildInfo)
	b.SetReplaceFnForTesting(func(string, string) error { return errors.New(`C:\secret\path denied`) })
	_, err := b.Build(context.Background(), filepath.Join(dir, "a.zip"), sampleHostSnapshot())
	if err == nil || err.Error() != "finalize archive to destination: replacement failed" {
		t.Fatalf("err = %v (must not leak raw OS error)", err)
	}
	noTempLeft(t, dir)
}

func TestSanitizersCov(t *testing.T) {
	type fn func(string) string
	cases := []struct {
		name    string
		f       fn
		ok      []string
		bad     []string
		unknown string
	}{
		{"conflict", SanitizeConflictPolicy, []string{"rename", " Overwrite ", "FAIL"}, []string{"", "skip"}, "unknown"},
		{"proxyMode", SanitizeProxyMode, []string{"disabled", " SYSTEM", "custom"}, []string{"pac"}, "unknown"},
		{"proxyProto", SanitizeProxyProtocol, []string{"http", "HTTPS ", "socks5"}, []string{"socks4", ""}, "unknown"},
		{"seeding", SanitizeSeedingMode, []string{"none", "Unlimited", "ratio", "duration", "ratio_or_duration"}, []string{"forever"}, "unknown"},
		{"issue", SanitizeIssueKind, []string{"interrupted_media", "ENGINE_UNAVAILABLE"}, []string{"secret path"}, "other"},
		{"engine", SanitizeEngineName, []string{"aria2", "QBittorrent", "ytdlp", "native"}, []string{"wget"}, "other"},
		{"tool", SanitizeToolName, []string{"yt-dlp", "FFmpeg", "ffprobe", "qbittorrent", "aria2"}, []string{"curl"}, "other"},
		{"purpose", SanitizeProcessPurpose, []string{"download", "MUX", "probe", "analysis"}, []string{"upload"}, "other"},
		{"state", SanitizeProcessState, []string{"running", "Exited", "terminated"}, []string{"zombie"}, "other"},
		{"jobStatus", SanitizeJobStatus, []string{"queued", "analyzing", "awaiting_selection", "downloading", "processing", "paused", "seeding", "completed", "failed", "CANCELLED"}, []string{"deleted"}, "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, in := range tc.ok {
				if got := tc.f(in); got != strings.ToLower(strings.TrimSpace(in)) {
					t.Errorf("%q -> %q", in, got)
				}
			}
			for _, in := range tc.bad {
				if got := tc.f(in); got != tc.unknown {
					t.Errorf("%q -> %q, want %q", in, got, tc.unknown)
				}
			}
		})
	}
}

func TestNormalizeToolVersionCov(t *testing.T) {
	for in, want := range map[string]string{
		"ffmpeg version 6.1.1-full_build-www.gyan.dev Copyright": "6.1.1-full_build-www.gyan.dev",
		"ffmpeg version":        "unknown",
		"v2.0.1":                "2.0.1",
		"V3":                    "3",
		"version":               "version",
		"1.2.3\nsecond line":    "1.2.3",
		"-leading-dash":         "unknown",
		strings.Repeat("9", 49): "unknown",
		strings.Repeat("x", maxRawVersionLength+1): "unknown",
		"C:\\tools\\ffmpeg.exe":                    "unknown",
	} {
		if got := NormalizeToolVersion(in); got != want {
			t.Errorf("NormalizeToolVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildToolsMarshalFailureCov(t *testing.T) {
	dir := t.TempDir()
	core := sampleCoreSnapshot()
	// time.Time cannot be JSON-encoded outside years [0,9999].
	core.Tools = []SafeToolDTO{{Name: "ffmpeg", ProbedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}
	_, err := NewBuilder(&mockSnapshotProvider{snapshot: core}, fakeBuildInfo).Build(context.Background(), filepath.Join(dir, "a.zip"), sampleHostSnapshot())
	if err == nil || !strings.HasPrefix(err.Error(), "marshal tools:") {
		t.Fatalf("err = %v", err)
	}
	noTempLeft(t, dir)
}
