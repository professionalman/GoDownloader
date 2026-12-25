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

// Closing GoDownloader keeps the files. A download that was cancelled starts over, although GoDownloader did not crash and
// Windows is still running. See TestVideoAfterACrash for a crash.
func TestVideoAfterARestart(t *testing.T) {
	for name, cancelled := range map[string]bool{"closed": false, "cancelled": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			bin, j, starts := pauseSetup(t)
			e := NewEngine(bin, "")
			if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
				t.Fatal(err)
			}
			waitFor(t, e, j, "progress", loading)
			if cancelled {
				if err := e.Cancel(ctx, j); err != nil {
					t.Fatal(err)
				}
			}
			e.Shutdown()
			if sealed := storage.WorkDirSealed(j.WorkDir, j.ID); sealed == cancelled {
				t.Fatalf("sealed: %v", sealed)
			}
			if storage.WorkDirInterrupted(j.WorkDir, j.ID) {
				t.Error("counts as a crash")
			}
			e = NewEngine(bin, "")
			if err := e.Resume(ctx, j); err != nil {
				t.Fatal(err)
			}
			checkVideo(t, waitFor(t, e, j, "end", completed))
			if s := starts(); len(s) != 2 || (s[1] == "0") != cancelled {
				t.Errorf("starts with %q chunks", s)
			}
		})
	}
}

// The network is gone when a paused video is continued: nothing of it may be lost.
func TestVideoThatCannotContinueKeepsItsFiles(t *testing.T) {
	for reason, want := range map[string]job.JobStatus{"no network": job.StatusPaused, "yt-dlp is gone": job.StatusPaused, "Requested format is not available": job.StatusFailed} {
		t.Run(reason, func(t *testing.T) {
			ctx := context.Background()
			bin, j, starts := pauseSetup(t)
			e := NewEngine(bin, "")
			if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
				t.Fatal(err)
			}
			st := waitFor(t, e, j, "progress", loading)
			if err := e.Pause(ctx, j); err != nil {
				t.Fatal(err)
			}
			j.Progress, j.CompletedBytes, j.TotalBytes = st.Progress, st.CompletedBytes, st.TotalBytes
			t.Setenv("FAKE_YTDLP_FAIL", reason)
			if reason == "yt-dlp is gone" {
				e.ytdlpPath, reason = bin+".missing", "failed to start"
			}
			if err := e.Resume(ctx, j); err != nil {
				t.Fatal(err)
			}
			st = waitFor(t, e, j, "end", func(st *job.EngineStatus) bool { return st.Status != job.StatusDownloading })
			if st.Status != want || !strings.Contains(st.Error, reason) || st.Progress != j.Progress {
				t.Fatalf("%+v", st)
			}
			if want == job.StatusFailed {
				return // the formats are read again
			}
			t.Setenv("FAKE_YTDLP_FAIL", "")
			e.ytdlpPath = bin
			if err := e.Resume(ctx, j); err != nil {
				t.Fatal(err)
			}
			checkVideo(t, waitFor(t, e, j, "end", completed))
			if s := starts(); len(s) != 2 || s[1] == "0" {
				t.Errorf("starts with %q chunks", s)
			}
		})
	}
}

// The connection is lost while a video is loaded for the first time.
func TestVideoThatBreaksOffIsPaused(t *testing.T) {
	const chunks = 10 // of 5 bytes
	before := worthKeeping
	t.Cleanup(func() { worthKeeping = before })
	for name, tt := range map[string]struct {
		enough int64
		live   bool
		want   job.JobStatus
	}{
		"much is there":   {5 * chunks, false, job.StatusPaused},
		"little is there": {5*chunks + 1, false, job.StatusFailed},
		"live stream":     {5 * chunks, true, job.StatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			bin, j, starts := pauseSetup(t)
			worthKeeping = tt.enough
			if tt.live {
				j.MediaInfo = &job.MediaInfo{IsLive: true}
			}
			t.Setenv("FAKE_YTDLP_BREAK", fmt.Sprint(chunks))
			e := NewEngine(bin, "")
			if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
				t.Fatal(err)
			}
			st := waitFor(t, e, j, "end", func(st *job.EngineStatus) bool { return st.Status != job.StatusDownloading })
			if st.Status != tt.want || !strings.Contains(st.Error, "connection lost") {
				t.Fatalf("%+v", st)
			}
			if tt.want == job.StatusFailed {
				return
			}
			t.Setenv("FAKE_YTDLP_BREAK", "")
			if err := e.Resume(ctx, j); err != nil {
				t.Fatal(err)
			}
			checkVideo(t, waitFor(t, e, j, "end", completed))
			if s := starts(); len(s) != 2 || s[1] != fmt.Sprint(chunks) {
				t.Errorf("starts with %q chunks", s)
			}
		})
	}
}

// yt-dlp does not correct a file that it finds complete, unless it is told to. It may have been stopped just before.
func TestContinuedVideoIsCorrected(t *testing.T) {
	ctx := context.Background()
	bin, j, _ := pauseSetup(t)
	args := filepath.Join(t.TempDir(), "args.txt")
	t.Setenv("FAKE_YTDLP_RECORD_ARGS", args)
	e := NewEngine(bin, "")
	for _, continued := range []bool{false, true} {
		if err := e.Resume(ctx, j); err != nil {
			t.Fatal(err)
		}
		waitFor(t, e, j, "progress", loading)
		if err := e.Pause(ctx, j); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(args); err != nil || strings.Contains(string(data), "--fixup\nforce\n") != continued {
			t.Errorf("continued %v: %v, %s", continued, err, data)
		}
	}
}

// What was recorded of a live stream cannot be joined with a later part.
func TestLiveStreamIsNotPaused(t *testing.T) {
	ctx := context.Background()
	bin, j, _ := pauseSetup(t)
	j.MediaInfo = &job.MediaInfo{IsLive: true}
	e := NewEngine(bin, "")
	if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e, j, "progress", loading)
	var refused *job.AppError
	if err := e.Pause(ctx, j); !errors.As(err, &refused) || refused.Code != job.ErrInvalidJobState {
		t.Errorf("Pause = %v", err)
	}
	e.Shutdown()
	if storage.WorkDirSealed(j.WorkDir, j.ID) {
		t.Error("the recording would be continued")
	}
}

// yt-dlp damages some videos when it continues to put fragments together, so it always begins with that again.
func TestFragmentsAreUsedAgain(t *testing.T) {
	ctx := context.Background()
	bin, j, starts := pauseSetup(t)
	t.Setenv("FAKE_YTDLP_FRAGMENTS", "1")
	e := NewEngine(bin, "")
	for round := range 3 {
		if err := e.Resume(ctx, j); err != nil {
			t.Fatal(err)
		}
		st := waitFor(t, e, j, "progress", func(st *job.EngineStatus) bool { return st.Progress >= float64(20*(round+1)) })
		if want := int64(st.Progress/100*fakeChunks*5 + 0.5); st.CompletedBytes != want || st.TotalBytes < 299 || st.TotalBytes > 301 {
			t.Errorf("round %d: %.1f %%, but %d of %d bytes", round, st.Progress, st.CompletedBytes, st.TotalBytes)
		}
		j.Progress, j.CompletedBytes, j.TotalBytes = st.Progress, st.CompletedBytes, st.TotalBytes
		if round == 1 { // GoDownloader is closed
			e.Shutdown()
			e = NewEngine(bin, "")
		} else if err := e.Pause(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Resume(ctx, j); err != nil {
		t.Fatal(err)
	}
	st := waitFor(t, e, j, "end", completed)
	checkVideo(t, st)
	if s := starts(); len(s) != 4 || s[0] != "0" || s[1] == "0" || s[2] <= s[1] || s[3] <= s[2] {
		t.Errorf("starts with %q fragments", s)
	}
	if left, _ := filepath.Glob(filepath.Join(j.WorkDir, "*Frag*")); len(left) > 0 {
		t.Errorf("%d fragments take up space", len(left))
	}
}

// What is missing in a live stream cannot be loaded later.
func TestLiveStreamKeepsNoFragments(t *testing.T) {
	for live, want := range map[bool]bool{false: true, true: false} {
		ctx := context.Background()
		bin, j, _ := pauseSetup(t)
		args := filepath.Join(t.TempDir(), "args.txt")
		t.Setenv("FAKE_YTDLP_RECORD_ARGS", args)
		j.MediaInfo = &job.MediaInfo{IsLive: live}
		e := NewEngine(bin, "")
		if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
			t.Fatal(err)
		}
		waitFor(t, e, j, "progress", loading)
		e.Shutdown()
		data, err := os.ReadFile(args)
		for _, option := range []string{"--keep-fragments", "--abort-on-unavailable-fragments"} {
			if err != nil || strings.Contains(string(data), option+"\n") != want {
				t.Errorf("live %v, %s: %v, %s", live, option, err, data)
			}
		}
	}
}

func TestFilesThatAreKept(t *testing.T) {
	dir := t.TempDir()
	if err := storage.WriteWorkDirMarker(dir, "job"); err != nil {
		t.Fatal(err)
	}
	keep := []string{
		"done.mp4", "picture.mp4.part-Frag1", "picture.mp4.part-Frag12", "renaming.mp4.part-Frag1",
		"one piece.mp4.part",
	}
	drop := []string{
		"done.mp4.part-Frag1", "picture.mp4.part", "picture.mp4.ytdl", "picture.mp4.part-Frag13.part",
		"renaming.mp4.part", // complete, but not renamed yet
		"empty.mp4.part", "empty.mp4.ytdl",
	}
	for _, name := range append(keep, drop...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	seal(dir, "job")
	if !storage.WorkDirSealed(dir, "job") {
		t.Error("not sealed")
	}
	for i, name := range append(keep, drop...) {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != (i < len(keep)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFinishedVideoWithAnUnreadableNameIsFound(t *testing.T) {
	ctx := context.Background()
	bin, j, _ := pauseSetup(t)
	t.Setenv("FAKE_YTDLP_CHUNKS", "3")
	t.Setenv("FAKE_YTDLP_GARBLED", "1") // yt-dlp prints special characters of a title as question marks
	e := NewEngine(bin, "")
	if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
		t.Fatal(err)
	}
	st := waitFor(t, e, j, "end", func(st *job.EngineStatus) bool {
		return st.Status != job.StatusDownloading && st.Status != job.StatusProcessing
	})
	if st.Status != job.StatusCompleted || filepath.Base(st.OutputPath) != "video.mp4" {
		t.Fatalf("%+v", st)
	}
}

// GoDownloader ends after yt-dlp has finished and before the video was taken over.
func TestFinishedVideoIsFoundAtTheNextStart(t *testing.T) {
	ctx := context.Background()
	bin, j, starts := pauseSetup(t)
	e := NewEngine(bin, "")
	if _, err := e.Start(ctx, j, j.WorkDir); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e, j, "end", completed)
	e.Shutdown()
	if !storage.WorkDirSealed(j.WorkDir, j.ID) || len(starts()) != 1 {
		t.Error("the finished video would be loaded again")
	}
}

// A video is cancelled while its files are being secured after a pause. The folder can be deleted as soon as Cancel returns.
func TestCancelWaitsForTheFiles(t *testing.T) {
	ctx := context.Background()
	e := NewEngine("yt-dlp", "")
	state := &downloadState{cancel: func() {}, finished: make(chan struct{})}
	e.downloads["v"] = state
	cancelled := make(chan error, 1)
	go func() { cancelled <- e.Cancel(ctx, &job.Job{ID: "v"}) }()
	select {
	case <-cancelled:
		t.Fatal("did not wait")
	case <-time.After(100 * time.Millisecond):
	}
	close(state.finished)
	if err := <-cancelled; err != nil {
		t.Fatal(err)
	}
}
