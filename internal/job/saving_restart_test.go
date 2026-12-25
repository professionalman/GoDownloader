package job_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/storage"
)

// restart gives e a new manager on the same data, as after a start of GoDownloader.
func (e *networkEnv) restart(service storage.IStorageService) {
	downloads := filepath.Join(e.dir, "downloads")
	e.manager = job.NewManager(e.jobs, e.registry, e.bus, downloads, nil, e.dir)
	e.manager.SetQueueRepository(e.queue)
	e.manager.SetExecutionRepository(e.history)
	e.manager.SetSettingsService(e.settings)
	e.manager.SetStorageService(service)
	e.manager.SetScheduler(job.NewScheduler(e.jobs, e.queue, e.settings.EffectiveMaxConcurrentDownloads, e.manager.DispatchQueuedJob))
}

func (e *networkEnv) storage() *storage.StorageService {
	return storage.NewStorageService(nil, e.settings, nil, filepath.Join(e.dir, "downloads"), e.dir)
}

// failingCompletion is a database that cannot store the first completed download.
type failingCompletion struct {
	job.IJobRepository
	failed atomic.Bool
}

func (r *failingCompletion) Update(ctx context.Context, j *job.Job) error {
	if j.Status == job.StatusCompleted && r.failed.CompareAndSwap(false, true) {
		return errors.New("database is locked")
	}
	return r.IJobRepository.Update(ctx, j)
}

func (r *failingCompletion) UpdateIfStatus(ctx context.Context, j *job.Job, expected job.JobStatus) (bool, error) {
	if j.Status == job.StatusCompleted && r.failed.CompareAndSwap(false, true) {
		return false, errors.New("database is locked")
	}
	return r.IJobRepository.UpdateIfStatus(ctx, j, expected)
}

// The file is in its folder, but the database is busy when the download is stored as completed. The next attempt stores the
// place of the file, not the one that it was moved from, and leaves nothing behind.
func TestCompletedIsStoredLaterWithTheRightFile(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("content")) }))
	defer server.Close()
	for name, video := range map[string]bool{"file": false, "video": true} {
		t.Run(name, func(t *testing.T) {
			e := newNetworkEnv(t, false)
			e.registry.Register("ytdlp", &videoEngine{content: "content"})
			repo := &failingCompletion{IJobRepository: e.jobs}
			downloads := filepath.Join(e.dir, "downloads")
			e.manager = job.NewManager(repo, e.registry, e.bus, downloads, nil, e.dir)
			e.manager.SetQueueRepository(e.queue)
			e.manager.SetExecutionRepository(e.history)
			e.manager.SetSettingsService(e.settings)
			e.manager.SetStorageService(e.storage())
			e.manager.SetScheduler(job.NewScheduler(repo, e.queue, e.settings.EffectiveMaxConcurrentDownloads, e.manager.DispatchQueuedJob))
			taken, want := "file.bin", "file (1).bin"
			if video {
				taken, want = "video.mp4", "video (1).mp4"
			}
			put(t, filepath.Join(downloads, taken), "another file")

			var j *job.Job
			if video {
				j = e.interruptedVideo(t, "video-1", job.StatusQueued, 0)
				e.run(t)
			} else {
				e.run(t)
				var err error
				if j, err = e.manager.CreateWithOptions(ctx, server.URL+"/file.bin", job.CreateOptions{ConflictPolicy: job.ConflictPolicyRename}); err != nil {
					t.Fatal(err)
				}
			}
			done := e.waitStatus(t, j.ID, job.StatusCompleted)
			if !repo.failed.Load() {
				t.Fatal("the test did not reach the busy database")
			}
			if done.FinalPath != filepath.Join(downloads, want) || done.Name != want || done.TotalBytes != 7 || done.CompletedBytes != 7 {
				t.Errorf("stored as %s (%s), %d of %d bytes", done.FinalPath, done.Name, done.CompletedBytes, done.TotalBytes)
			}
			waitUntil(func() bool { _, err := os.Stat(done.WorkDir); return os.IsNotExist(err) })
			if _, err := os.Stat(done.WorkDir); !os.IsNotExist(err) {
				t.Errorf("the work folder is still there: %v", err)
			}
			waitUntil(func() bool {
				rec, _ := e.history.GetFinalizationByJobID(ctx, j.ID)
				return rec != nil && rec.Phase == job.FinalizationPhaseComplete
			})
			if open, err := e.history.GetPendingFinalizations(ctx); err != nil || len(open) != 0 {
				t.Errorf("open records %+v, %v", open, err)
			}
			if err := e.manager.Delete(ctx, j.ID, job.DeleteJobOptions{DeleteFiles: true}); err != nil {
				t.Errorf("the file cannot be deleted: %v", err)
			}
			if names := fileNames(t, downloads); len(names) != 1 || names[0] != taken {
				t.Errorf("left in the folder: %v", names)
			}
		})
	}
}

// GoDownloader ends while one video is copied to a slow drive and another one waits for its turn. After the next start both
// are saved without another download.
func TestFinishedVideosAreNotDownloadedAgainAfterARestart(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	engine := &videoEngine{content: "video"}
	e.registry.Register("ytdlp", engine)
	drive := slowDrive{StorageService: e.storage(), folder: filepath.Join(e.dir, "downloads"),
		entered: make(chan struct{}), once: new(sync.Once), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(drive.release) })
	defer release()
	e.manager.SetStorageService(drive)
	first := e.interruptedVideo(t, "video-1", job.StatusQueued, 0)
	second := e.interruptedVideo(t, "video-2", job.StatusQueued, 0)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.manager.StartBackgroundTasks(runCtx)
	<-drive.entered
	waitUntil(func() bool { open, _ := e.history.GetPendingFinalizations(ctx); return len(open) == 2 })
	e.manager.SignalStop()
	release()
	e.manager.Stop()

	unfinished := 0
	for _, j := range []*job.Job{first, second} {
		if stored, _ := e.jobs.GetByID(ctx, j.ID); stored.Status != job.StatusCompleted {
			unfinished++
		}
	}
	if unfinished == 0 {
		t.Fatal("both were saved before the end, so this tests nothing")
	}
	e.restart(e.storage())
	e.run(t)
	for _, j := range []*job.Job{first, second} {
		done := e.waitStatus(t, j.ID, job.StatusCompleted)
		if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "video" {
			t.Errorf("%s: %q, %v", j.ID, content, err)
		}
	}
	if starts := engine.started(); len(starts) != 2 {
		t.Errorf("started %d times: %q", len(starts), starts)
	}
	if names := fileNames(t, drive.folder); len(names) != 2 {
		t.Errorf("saved %v", names)
	}
}

// slowOtherDrive is a slowDrive that is known to be another drive, so that files have to be copied.
type slowOtherDrive struct{ slowDrive }

func (slowOtherDrive) NeedsCopy(string, string) bool { return true }

// waitingVideo stores a video whose file is complete and waits to be saved, as an interrupted copy leaves it.
func (e *networkEnv) waitingVideo(t *testing.T, id string) (*job.Job, *job.FinalizationRecord) {
	t.Helper()
	j := e.interruptedVideo(t, id, job.StatusDownloading, 1)
	source := filepath.Join(j.WorkDir, id+".mp4")
	put(t, source, "video")
	rec := &job.FinalizationRecord{JobID: id, StagingPath: source, DestinationPath: filepath.Join(j.DestinationDir, id+".mp4"), ExpectedSize: 5,
		ConflictPolicy: string(j.ConflictPolicy), Phase: job.FinalizationPhasePrepared, CleanupPath: j.WorkDir}
	if err := e.history.SaveFinalizationRecord(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return j, rec
}

// The copies to a slow drive go on after the start without holding it up. A video that still waits can be cancelled.
func TestSavingGoesOnInTheBackgroundAfterTheStart(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	engine := &videoEngine{content: "again"}
	e.registry.Register("ytdlp", engine)
	drive := slowOtherDrive{slowDrive{StorageService: e.storage(), folder: filepath.Join(e.dir, "downloads"),
		entered: make(chan struct{}), once: new(sync.Once), release: make(chan struct{})}}
	release := sync.OnceFunc(func() { close(drive.release) })
	e.manager.SetStorageService(drive)
	videos := map[string]*job.Job{}
	for _, id := range []string{"video-1", "video-2"} {
		videos[id], _ = e.waitingVideo(t, id)
	}
	began := time.Now()
	e.run(t)
	t.Cleanup(release)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the start took %s", took)
	}
	<-drive.entered
	time.Sleep(600 * time.Millisecond) // the monitor leaves both alone
	// One is being copied, so exactly the other one can be cancelled.
	cancelled := ""
	for id := range videos {
		if _, err := e.manager.Cancel(ctx, id); err == nil {
			cancelled += id
		}
	}
	if len(cancelled) != len("video-1") {
		t.Fatalf("cancelled %q", cancelled)
	}
	release()
	for id := range videos {
		if id == cancelled {
			continue
		}
		done := e.waitStatus(t, id, job.StatusCompleted)
		if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "video" {
			t.Errorf("%q, %v", content, err)
		}
	}
	waitUntil(func() bool {
		open, _ := e.history.GetFinalizationByJobID(ctx, cancelled)
		return open.Phase == job.FinalizationPhaseFailed
	})
	if j, _ := e.jobs.GetByID(ctx, cancelled); j.Status != job.StatusCancelled {
		t.Errorf("the cancelled video is %s", j.Status)
	}
	if starts := engine.started(); len(starts) != 0 {
		t.Errorf("downloaded again: %q", starts)
	}
	if names := fileNames(t, drive.folder); len(names) != 1 {
		t.Errorf("saved %v", names)
	}
}

// GoDownloader ended before it closed the record of a file. The job was already over, and that stays so.
func TestOpenRecordDoesNotChangeAnEndedJob(t *testing.T) {
	ctx := context.Background()
	for _, status := range []job.JobStatus{job.StatusCancelled, job.StatusCompleted} {
		for _, phase := range []job.FinalizationPhase{job.FinalizationPhasePrepared, job.FinalizationPhaseInProgress, job.FinalizationPhaseValidated} {
			t.Run(string(status)+" "+string(phase), func(t *testing.T) {
				e := newNetworkEnv(t, false)
				j, rec := e.waitingVideo(t, "video-1")
				j.Status, j.Error = status, ""
				if err := errors.Join(os.Remove(rec.StagingPath), e.jobs.Update(ctx, j), e.history.UpdateFinalizationPhase(ctx, rec.ID, phase, "")); err != nil {
					t.Fatal(err)
				}
				e.manager.Recover(ctx) // the user has moved the saved file away
				if stored, _ := e.jobs.GetByID(ctx, j.ID); stored.Status != status || stored.Error != "" {
					t.Errorf("became %s: %s", stored.Status, stored.Error)
				}
				if closed, _ := e.history.GetFinalizationByJobID(ctx, j.ID); closed.Phase != job.FinalizationPhaseComplete && closed.Phase != job.FinalizationPhaseFailed {
					t.Errorf("the record is still %s", closed.Phase)
				}
			})
		}
	}
}

// A failed download from before work folders existed names its unfinished file in the download folder. Retry loads the whole
// file into a work folder, and that one is saved.
func TestRetryOfAnOldDownloadSavesTheNewFile(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	e.registry.Register("aria2", &wholeFileEngine{})
	partial := filepath.Join(e.dir, "downloads", "file.bin")
	put(t, partial, "part")
	j := &job.Job{ID: "old", Source: "https://example.com/file.bin", Name: "file.bin", Type: job.TypeDownload, Engine: "aria2", EngineID: "gone",
		Status: job.StatusFailed, Priority: job.JobPriorityNormal, DestinationDir: filepath.Dir(partial), FinalPath: partial,
		ConflictPolicy: job.ConflictPolicyRename, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.jobs.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	if _, err := e.manager.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	done := e.waitStatus(t, j.ID, job.StatusCompleted)
	if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "the whole file" || filepath.Dir(done.FinalPath) != filepath.Dir(partial) {
		t.Fatalf("%s contains %q, %v", done.FinalPath, content, err)
	}
}

// resumableVideo is an engine whose download can continue; it notes the network settings and the progress it gets.
type resumableVideo struct {
	videoEngine
	resumed []job.Job
}

func (v *resumableVideo) Resume(_ context.Context, j *job.Job) error {
	v.mu.Lock()
	v.resumed = append(v.resumed, *j)
	v.mu.Unlock()
	return os.WriteFile(filepath.Join(j.WorkDir, "video.mp4"), []byte(v.content), 0o644)
}

// GoDownloader was closed in order during a video. It continues with what is there, however often that happens.
func TestVideoContinuesAfterClosing(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	engine := &resumableVideo{videoEngine: videoEngine{content: "video"}}
	e.registry.Register("ytdlp", engine)
	j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 12)
	j.EngineID, j.Progress, j.CompletedBytes, j.TotalBytes = j.ID, 40, 40, 100
	if err := errors.Join(e.jobs.Update(ctx, j), storage.SealWorkDir(j.WorkDir, j.ID)); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	e.waitStatus(t, j.ID, job.StatusCompleted)
	if len(engine.started()) != 0 || len(engine.resumed) != 1 {
		t.Fatalf("started %q, resumed %d times", engine.started(), len(engine.resumed))
	}
	if got := engine.resumed[0]; got.Progress != 40 || got.CompletedBytes != 40 || got.RuntimeNetworkPolicy() == nil {
		t.Errorf("resumed with %+v", got)
	}
	if latest, err := e.history.GetLatestExecution(ctx, j.ID); err != nil || latest.AttemptNumber != 12 {
		t.Errorf("counted as another start: %+v, %v", latest, err)
	}
}

// offlineVideo cannot continue its download, as without a network.
type offlineVideo struct{ resumableVideo }

func (*offlineVideo) Status(context.Context, *job.Job) (*job.EngineStatus, error) {
	return &job.EngineStatus{Status: job.StatusPaused, Error: "no network", Progress: 40, CompletedBytes: 40, TotalBytes: 100}, nil
}

func TestVideoThatCannotContinueIsPaused(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	e.registry.Register("ytdlp", &offlineVideo{})
	j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 1)
	if err := storage.SealWorkDir(j.WorkDir, j.ID); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	got := e.waitStatus(t, j.ID, job.StatusPaused)
	if got.Error != "no network" || got.Progress != 40 || got.CompletedBytes != 40 {
		t.Errorf("%+v", got)
	}
	if _, err := os.Stat(filepath.Join(j.WorkDir, "video.f137.mp4.part")); err != nil {
		t.Error(err)
	}
	if caps, err := e.manager.JobCapabilities(ctx, j.ID); err != nil || !caps.Resume.MutableNow {
		t.Errorf("%+v, %v", caps, err)
	}
}

// movingVideo makes progress each time it is asked, and has come further than that when it is paused.
type movingVideo struct {
	resumableVideo
	asked  atomic.Int64
	paused atomic.Bool
}

func (v *movingVideo) Pause(context.Context, *job.Job) error {
	v.paused.Store(true)
	return nil
}

func (v *movingVideo) Status(context.Context, *job.Job) (*job.EngineStatus, error) {
	if v.paused.Load() {
		return &job.EngineStatus{Status: job.StatusPaused, Progress: 80, CompletedBytes: 800, TotalBytes: 1000}, nil
	}
	n := v.asked.Add(1)
	return &job.EngineStatus{Status: job.StatusDownloading, Progress: float64(n), CompletedBytes: 10 * n, TotalBytes: 1000}, nil
}

// Progress is stored only every few seconds. The last value must not get lost with a pause or when GoDownloader ends: the
// window would show an older one.
func TestLastProgressOfAVideoIsStored(t *testing.T) {
	for _, pause := range []bool{true, false} {
		ctx := context.Background()
		e := newNetworkEnv(t, false)
		engine := &movingVideo{}
		e.registry.Register("ytdlp", engine)
		j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 1)
		if err := storage.SealWorkDir(j.WorkDir, j.ID); err != nil {
			t.Fatal(err)
		}
		e.run(t)
		for deadline := time.Now().Add(30 * time.Second); engine.asked.Load() < 3; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the video does not load")
			}
		}
		if pause {
			if got, err := e.manager.Pause(ctx, j.ID); err != nil || got.Progress != 80 {
				t.Fatalf("%+v, %v", got, err)
			}
		} else {
			e.manager.Stop()
		}
		got, err := e.jobs.GetByID(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := float64(engine.asked.Load() - 1) // an answer during the end is not used
		if pause {
			want = 80
		}
		if got.Progress < want || got.CompletedBytes != int64(got.Progress*10) || got.TotalBytes != 1000 {
			t.Errorf("pause %v: stored %.0f %%, %d bytes; want %.0f %%", pause, got.Progress, got.CompletedBytes, want)
		}
	}
}

// wholeFileEngine finishes a download at once in the folder it is given.
type wholeFileEngine struct{ fakeEngine }

func (*wholeFileEngine) Start(_ context.Context, j *job.Job, dir string) (string, error) {
	return "new", os.WriteFile(filepath.Join(dir, "file.bin"), []byte("the whole file"), 0o644)
}

func (*wholeFileEngine) Status(_ context.Context, j *job.Job) (*job.EngineStatus, error) {
	return &job.EngineStatus{Status: job.StatusCompleted, OutputPath: filepath.Join(j.WorkDir, "file.bin")}, nil
}

// The first attempt saved the video but not its subtitles. The second attempt saves its own video.
func TestVideoOfTheSecondAttemptIsSaved(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	e.registry.Register("ytdlp", &videoEngine{content: "second"})
	j := e.interruptedVideo(t, "video-1", job.StatusQueued, 0)
	j.FinalPath = filepath.Join(j.DestinationDir, "video.mp4") // stored by the first attempt; the user has deleted the file
	if err := e.jobs.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	done := e.waitStatus(t, j.ID, job.StatusCompleted)
	if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "second" {
		t.Fatalf("%s contains %q, %v", done.FinalPath, content, err)
	}
}

// knownVideoEngine is a videoEngine that, like yt-dlp, knows only what it started itself.
type knownVideoEngine struct{ *videoEngine }

func (v knownVideoEngine) Status(ctx context.Context, j *job.Job) (*job.EngineStatus, error) {
	if len(v.started()) == 0 {
		return nil, errors.New("no active download")
	}
	return v.videoEngine.Status(ctx, j)
}

// The database is busy when a file that was saved after the start is stored as completed. That is tried again, and the video
// is neither failed nor downloaded again. It makes no difference whether the file had to be copied.
func TestSavingAfterTheStartSurvivesABusyDatabase(t *testing.T) {
	for name, copied := range map[string]bool{"another drive": true, "same drive": false} {
		t.Run(name, func(t *testing.T) {
			e := newNetworkEnv(t, false)
			engine := &videoEngine{content: "again"}
			e.registry.Register("ytdlp", knownVideoEngine{engine})
			repo := &failingCompletion{IJobRepository: e.jobs}
			j, _ := e.waitingVideo(t, "video-1")
			downloads := filepath.Join(e.dir, "downloads")
			e.manager = job.NewManager(repo, e.registry, e.bus, downloads, nil, e.dir)
			e.manager.SetQueueRepository(e.queue)
			e.manager.SetExecutionRepository(e.history)
			e.manager.SetSettingsService(e.settings)
			e.manager.SetStorageService(e.storage())
			if copied {
				e.manager.SetStorageService(slowOtherDrive{slowDrive{StorageService: e.storage()}})
			}
			e.manager.SetScheduler(job.NewScheduler(repo, e.queue, e.settings.EffectiveMaxConcurrentDownloads, e.manager.DispatchQueuedJob))
			e.run(t)
			done := e.waitStatus(t, j.ID, job.StatusCompleted)
			if !repo.failed.Load() {
				t.Fatal("the test did not reach the busy database")
			}
			if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "video" {
				t.Errorf("%s contains %q, %v", done.FinalPath, content, err)
			}
			if starts, names := engine.started(), fileNames(t, downloads); len(starts) != 0 || len(names) != 1 {
				t.Errorf("started %q, saved %v", starts, names)
			}
		})
	}
}

// A paused job whose file still has to be copied does not hold up the start either.
func TestPausedJobIsSavedInTheBackgroundAfterTheStart(t *testing.T) {
	e := newNetworkEnv(t, false)
	drive := slowOtherDrive{slowDrive{StorageService: e.storage(), folder: filepath.Join(e.dir, "downloads"),
		entered: make(chan struct{}), once: new(sync.Once), release: make(chan struct{})}}
	e.manager.SetStorageService(drive)
	j, _ := e.waitingVideo(t, "video-1")
	j.Status = job.StatusPaused
	if err := e.jobs.Update(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(8*time.Second, func() { close(drive.release) })
	began := time.Now()
	e.run(t)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the start took %s", took)
	}
	e.waitStatus(t, j.ID, job.StatusCompleted)
}
