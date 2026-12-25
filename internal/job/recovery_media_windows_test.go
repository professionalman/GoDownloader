package job_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"downloader/internal/job"
	"downloader/internal/storage"
)

// Only GoDownloader crashed during a video. It continues with what is there, and that counts as another start.
func TestVideoContinuesAfterACrash(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	engine := &resumableVideo{videoEngine: videoEngine{content: "video"}}
	e.registry.Register("ytdlp", engine)
	j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 3)
	if err := storage.NoteWorkDirUse(j.WorkDir, j.ID); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.waitStatus(t, j.ID, job.StatusCompleted)
	if len(engine.started()) != 0 || len(engine.resumed) != 1 || engine.resumed[0].Progress != 60 {
		t.Fatalf("started %q, resumed %+v", engine.started(), engine.resumed)
	}
	if latest, err := e.history.GetLatestExecution(ctx, j.ID); err != nil || latest.AttemptNumber != 4 {
		t.Errorf("start not counted: %+v, %v", latest, err)
	}
}

// Each time the video continues, GoDownloader crashes. That ends after as many starts as with a video that starts over.
func TestVideoThatCrashesWhileItContinuesIsNotStartedForEver(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	engine := &resumableVideo{}
	e.registry.Register("ytdlp", engine)
	j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 1)
	starts := 1
	for ; starts < 50; starts++ {
		if err := storage.NoteWorkDirUse(j.WorkDir, j.ID); err != nil {
			t.Fatal(err)
		}
		e.manager.Recover(ctx)
		stored, err := e.jobs.GetByID(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Status == job.StatusFailed {
			break
		}
		entry, err := e.queue.Get(ctx, j.ID)
		if err != nil || entry == nil || entry.Action != job.QueueActionResume || stored.Progress != 60 {
			t.Fatalf("after start %d: %+v, %+v, %v", starts, stored, entry, err)
		}
		if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: entry.Action, RetryCount: entry.RetryCount}); err != nil {
			t.Fatal(err)
		}
	}
	if starts != 10 || len(engine.resumed) != 9 {
		t.Fatalf("%d starts, %d continued", starts, len(engine.resumed))
	}
	if _, err := os.Stat(filepath.Join(j.WorkDir, "video.f137.mp4.part")); err != nil {
		t.Errorf("the files are gone: %v", err)
	}
}
