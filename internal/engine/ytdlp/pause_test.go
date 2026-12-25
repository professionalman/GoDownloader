package ytdlp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/storage"
)

const fakeChunks = 60

// pauseSetup returns a video job and a yt-dlp that writes numbered chunks and continues an existing .part file.
func pauseSetup(t *testing.T) (bin string, j *job.Job, starts func() []string) {
	t.Helper()
	bin = buildFakeYtDlp(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "starts.txt")
	t.Setenv("FAKE_YTDLP_CHUNKS", fmt.Sprint(fakeChunks))
	t.Setenv("FAKE_YTDLP_STARTS", log)
	j = &job.Job{ID: "video", Source: "https://example.com/v", Type: job.TypeMedia, Engine: "ytdlp", WorkDir: filepath.Join(dir, "work")}
	if err := errors.Join(os.Mkdir(j.WorkDir, 0o755), storage.WriteWorkDirMarker(j.WorkDir, j.ID)); err != nil {
		t.Fatal(err)
	}
	return bin, j, func() []string {
		data, _ := os.ReadFile(log)
		return strings.Fields(string(data)) // how many chunks were there at each start
	}
}

func waitFor(t *testing.T, e *Engine, j *job.Job, what string, ok func(*job.EngineStatus) bool) *job.EngineStatus {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if st, err := e.Status(context.Background(), j); err == nil && ok(st) {
			return st
		}
	}
	st, err := e.Status(context.Background(), j)
	t.Fatalf("no %s: %+v, %v", what, st, err)
	return nil
}

func loading(st *job.EngineStatus) bool {
	return st.Status == job.StatusDownloading && st.Progress >= 20
}
func completed(st *job.EngineStatus) bool { return st.Status == job.StatusCompleted }

func checkVideo(t *testing.T, st *job.EngineStatus) {
	t.Helper()
	var want strings.Builder
	for n := range fakeChunks {
		fmt.Fprintf(&want, "%04d\n", n)
	}
	if got, err := os.ReadFile(st.OutputPath); err != nil || string(got) != want.String() {
		t.Fatalf("the video is damaged: %v, %q", err, got)
	}
}

func TestVideoIsPausedAndContinued(t *testing.T) {
	ctx := context.Background()
	bin, j, starts := pauseSetup(t)
	e := NewEngine(bin, "")
	if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e, j, "progress", loading)
	if err := e.Pause(ctx, j); err != nil {
		t.Fatal(err)
	}
	paused, err := e.Status(ctx, j)
	if err != nil || paused.Status != job.StatusPaused {
		t.Fatalf("after the pause: %+v, %v", paused, err)
	}
	if err := e.Pause(ctx, j); err != nil { // a second click
		t.Fatal(err)
	}
	j.Progress, j.CompletedBytes, j.TotalBytes = paused.Progress, paused.CompletedBytes, paused.TotalBytes
	if err := e.Resume(ctx, j); err != nil {
		t.Fatal(err)
	}
	if st, err := e.Status(ctx, j); err != nil || st.Progress < paused.Progress {
		t.Errorf("the progress fell from %v to %+v, %v", paused.Progress, st, err)
	}
	checkVideo(t, waitFor(t, e, j, "end", completed))
	if s := starts(); len(s) != 2 || s[0] != "0" || s[1] == "0" {
		t.Errorf("starts with %q chunks", s)
	}
}

// Closing GoDownloader keeps the files, a crash does not: nobody knows whether they are complete then.
func TestVideoAfterARestart(t *testing.T) {
	for name, crashed := range map[string]bool{"closed": false, "crashed": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			bin, j, starts := pauseSetup(t)
			e := NewEngine(bin, "")
			if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
				t.Fatal(err)
			}
			waitFor(t, e, j, "progress", loading)
			if crashed {
				if err := e.Cancel(ctx, j); err != nil { // ends the process without securing anything
					t.Fatal(err)
				}
				if err := e.waitUntilEnded(j.ID); err != nil {
					t.Fatal(err)
				}
			}
			e.Shutdown()
			if sealed := storage.WorkDirSealed(j.WorkDir, j.ID); sealed == crashed {
				t.Fatalf("sealed: %v", sealed)
			}
			e = NewEngine(bin, "")
			if err := e.Resume(ctx, j); err != nil {
				t.Fatal(err)
			}
			checkVideo(t, waitFor(t, e, j, "end", completed))
			if s := starts(); len(s) != 2 || (s[1] == "0") != crashed {
				t.Errorf("starts with %q chunks", s)
			}
		})
	}
}

func TestVideoThatIsPutTogetherIsNotPaused(t *testing.T) {
	e := NewEngine("yt-dlp", "")
	j := &job.Job{ID: "v", Type: job.TypeMedia}
	e.downloads[j.ID] = &downloadState{cancel: func() { t.Error("stopped") }, postProc: true, finished: make(chan struct{})}
	var appErr *job.AppError
	if err := e.Pause(context.Background(), j); !errors.As(err, &appErr) || appErr.Code != job.ErrInvalidJobState {
		t.Fatalf("Pause = %v", err)
	}
}
