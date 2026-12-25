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

// yt-dlp can be stopped between any two steps of adding a fragment.
func TestPartsThatWouldBeContinuedAtTheWrongPlace(t *testing.T) {
	const good = `{"downloader": {"current_fragment": {"index": 7}, "fragment_count": 9}}`
	now := time.Now()
	for _, c := range []struct {
		name  string
		count string // content of a.mp4.ytdl; "-" when there is none
		added time.Time
		parts partState
		keeps bool
	}{
		{"counted", good, now.Add(-time.Millisecond), partState{fragments: true}, true},
		{"at the same moment", good, now, partState{fragments: true}, true},
		{"not counted yet", good, now.Add(time.Second), partState{fragments: true}, false},
		{"count being written", "", now.Add(-time.Millisecond), partState{fragments: true}, false},
		{"count half written", good[:30], now.Add(-time.Millisecond), partState{fragments: true}, false},
		{"complete, not renamed yet", "-", now, partState{fragments: true}, false},
		{"loaded in one piece", "-", now, partState{}, true},
		{"drive full while a fragment was added", good, now.Add(-time.Millisecond), partState{fragments: true, writeError: true}, false},
		{"drive full, loaded in one piece", "-", now, partState{writeError: true}, true},
	} {
		dir := t.TempDir()
		if err := storage.WriteWorkDirMarker(dir, "job"); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{"a.mp4.part": "part", "a.mp4.ytdl": c.count, "b.mp4": "complete"}
		for name, content := range files {
			at := now
			if name == "a.mp4.part" {
				at = c.added
			}
			path := filepath.Join(dir, name)
			if content == "-" {
				continue
			}
			if err := errors.Join(os.WriteFile(path, []byte(content), 0o644), os.Chtimes(path, at, at)); err != nil {
				t.Fatal(err)
			}
		}
		seal(dir, "job", c.parts)
		_, partErr := os.Stat(filepath.Join(dir, "a.mp4.part"))
		_, countErr := os.Stat(filepath.Join(dir, "a.mp4.ytdl"))
		_, otherErr := os.Stat(filepath.Join(dir, "b.mp4"))
		if (partErr == nil) != c.keeps || (countErr == nil) != (c.keeps && c.count != "-") || otherErr != nil || !storage.WorkDirSealed(dir, "job") {
			t.Errorf("%s: part %v, count %v, other file %v, sealed %v", c.name, partErr, countErr, otherErr, storage.WorkDirSealed(dir, "job"))
		}
	}
}

func TestFileErrors(t *testing.T) {
	for text, want := range map[string]bool{
		"ERROR: unable to write data: [Errno 28] No space left on device":                                   true,
		"ERROR: unable to open for writing: [Errno 13] Permission denied: 'a.mp4.part'":                     true,
		"ERROR: Unable to download webpage: <urlopen error [Errno 11001] getaddrinfo failed>":               false,
		"ERROR: unable to download video data: [WinError 10054] An existing connection was forcibly closed": false,
	} {
		if fileErrorRe.MatchString(text) != want {
			t.Error(text)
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

func TestProgressOfFragments(t *testing.T) {
	for line, want := range map[string]bool{
		progressPrefix + "10.0%|1|10|NA|5|1|3":  true,
		progressPrefix + "10.0%|1|10|NA|5|1|0":  true,
		progressPrefix + "10.0%|1|10|NA|5|1|NA": false,
		progressPrefix + "10.0%|1|10|NA|5|1":    false,
	} {
		if p := parseProgressLine(line); p == nil || p.Fragment != want || p.DownloadedBytes != 1 {
			t.Errorf("%s: %+v", line, p)
		}
	}
}
