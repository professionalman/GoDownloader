package toolmanager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLiveManagedComponents installs the real FFmpeg and Deno from their pinned GitHub sources. It downloads about
// 250 MB and runs the downloaded programs, so it only runs when GODOWNLOADER_LIVE_COMPONENTS=1 (used inside Windows
// Sandbox; see docs/implementation/V0.9.3_MANAGED_MEDIA_COMPONENTS.md).
func TestLiveManagedComponents(t *testing.T) {
	if os.Getenv("GODOWNLOADER_LIVE_COMPONENTS") != "1" {
		t.Skip("set GODOWNLOADER_LIVE_COMPONENTS=1 to download and run the real components")
	}
	dir := t.TempDir()
	if d := os.Getenv("GODOWNLOADER_LIVE_DIR"); d != "" {
		dir = d
	}
	m := New(filepath.Join(dir, "data"), newMockExecutionRepo())
	m.lookPathFn = func(string) (string, error) { return "", os.ErrNotExist } // only the managed copies count
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()

	for _, name := range []string{ComponentDeno, ComponentFFmpeg} {
		start := time.Now()
		res, err := m.InstallComponent(ctx, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s %s installed in %s (changed=%v)", name, res.Version, time.Since(start).Round(time.Second), res.Changed)
		again, err := m.InstallComponent(ctx, name)
		switch {
		case err != nil && strings.Contains(err.Error(), "download limit"):
			t.Logf("%s reinstall check skipped: %v", name, err) // shared GitHub API quota, not a defect
		case err != nil || again.Changed:
			t.Fatalf("%s reinstall: %+v %v", name, again, err)
		}
	}
	info, err := m.Resolve(ctx, ToolFFmpeg)
	if err != nil || info.OwnershipMode != OwnershipManaged {
		t.Fatalf("ffmpeg resolution: %+v %v", info, err)
	}
	t.Logf("ffmpeg resolved: %s", info.Version)
	st := m.MediaDependencies(ctx)
	if st.FFmpeg.Source != DependencySourceManaged || st.FFprobe.State != DependencyAvailable || st.JavaScriptRuntime.Source != DependencySourceManaged {
		t.Fatalf("media dependencies: ffmpeg %+v ffprobe %+v js %+v", st.FFmpeg, st.FFprobe, st.JavaScriptRuntime)
	}
	t.Logf("ffprobe %s; deno %s", st.FFprobe.Version, st.ManagedDeno.Version)
}
