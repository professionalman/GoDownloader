package ytdlp

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A yt-dlp binary that cannot be started must mark the download failed (not hang or panic) and still release the
// usage gate and run the auth cleanup.
func TestCov_RunDownloadStartFailureMarksFailed(t *testing.T) {
	eng := NewEngine(filepath.Join(t.TempDir(), "missing-yt-dlp.exe"), "")
	state := &downloadState{}
	var cleaned, released bool
	eng.runDownload(context.Background(), "job_missing", state, t.TempDir(), []string{"--version"},
		func() { cleaned = true }, func() { released = true })

	state.mu.Lock()
	done, errMsg := state.done, state.err
	state.mu.Unlock()
	if !done || !strings.HasPrefix(errMsg, "failed to start supervised yt-dlp: ") {
		t.Fatalf("state after failed start: done=%v err=%q", done, errMsg)
	}
	if !cleaned || !released {
		t.Fatalf("cleanup=%v usageRelease=%v; both must run on a failed start", cleaned, released)
	}
}
