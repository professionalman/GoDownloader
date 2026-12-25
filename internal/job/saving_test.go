package job_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
	"downloader/internal/storage"
)

// waitStatus waits until the stored job has the status and returns it.
func (e *networkEnv) waitStatus(t *testing.T, id string, status job.JobStatus) *job.Job {
	t.Helper()
	var j *job.Job
	waitUntil(func() bool {
		j, _ = e.jobs.GetByID(context.Background(), id)
		return j != nil && j.Status == status
	})
	if j == nil || j.Status != status {
		t.Fatalf("job is not %s: %+v", status, j)
	}
	return j
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
		t.Fatal(err)
	}
}

func fileNames(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != storage.WorkDirMarkerFilename {
			names = append(names, entry.Name())
		}
	}
	return names
}

// The file is downloaded, but one with its name is already in the folder. The user moves that one away and presses Retry:
// the finished file is saved without asking the server again.
func TestRetrySavesTheFinishedFile(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("the new file"))
	}))
	defer server.Close()

	e := newNetworkEnv(t, false)
	j, err := e.manager.CreateWithOptions(ctx, server.URL+"/setup.exe?key=secret", job.CreateOptions{ConflictPolicy: job.ConflictPolicyFail})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(j.DestinationDir, "setup.exe")
	put(t, target, "the file of the user")
	e.run(t)

	failed := e.waitStatus(t, j.ID, job.StatusFailed)
	if want := "The file is downloaded, but it could not be saved to " + j.DestinationDir + ": a file with this name already exists. Retry saves it without downloading again."; failed.Error != want {
		t.Fatalf("message %q\nwant    %q", failed.Error, want)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "the file of the user" {
		t.Fatalf("the existing file is now %q (%v)", content, err)
	}
	before := requests.Load()
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if _, err := e.manager.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	done := e.waitStatus(t, j.ID, job.StatusCompleted)
	content, err := os.ReadFile(target)
	if err != nil || string(content) != "the new file" || done.FinalPath != target || done.Error != "" || requests.Load() != before {
		t.Fatalf("%q (%v), %d more requests, job %+v", content, err, requests.Load()-before, done)
	}
	if runtime.GOOS == "windows" {
		if mark, err := os.ReadFile(target + ":Zone.Identifier"); err != nil || !strings.Contains(string(mark), "ZoneId=3\r\nHostUrl=http://127.0.0.1/\r\n") {
			t.Errorf("mark of the web %q, %v", mark, err)
		}
	}
}

// aria2 would load the file again and give it a second name next to the unsaved one.
func TestUnsavedFileOfAria2(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	e.registry.SetDirectEngine("aria2")
	j, err := e.manager.CreateWithOptions(ctx, "https://example.com/f.bin", job.CreateOptions{ConflictPolicy: job.ConflictPolicyFail})
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(j.DestinationDir, "f.bin"), "old")
	if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: job.QueueActionStart}); err != nil {
		t.Fatal(err)
	}
	finished := filepath.Join(j.WorkDir, "f.bin")
	put(t, finished, "new")
	running, _ := e.jobs.GetByID(ctx, j.ID)
	e.manager.UpdateJobFromEngine(ctx, running, &job.EngineStatus{Status: job.StatusCompleted, OutputPath: finished, CompletedBytes: 3, TotalBytes: 3, Progress: 100}, true)
	failed, _ := e.jobs.GetByID(ctx, j.ID)
	if failed.CompletedBytes != 0 || failed.Progress != 0 {
		t.Errorf("the removed file still counts: %d bytes, %v %%", failed.CompletedBytes, failed.Progress)
	}
	if failed.Status != job.StatusFailed || !strings.HasSuffix(failed.Error, "a file with this name already exists. Retry downloads it again.") {
		t.Fatalf("%s: %q", failed.Status, failed.Error)
	}
	if left := fileNames(t, j.WorkDir); len(left) != 0 {
		t.Fatalf("work folder contains %v", left)
	}
}

func TestEmptyFiles(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	e := newNetworkEnv(t, false)
	direct, err := e.manager.Create(ctx, server.URL+"/empty.txt")
	if err != nil {
		t.Fatal(err)
	}
	e.registry.Register("ytdlp", &videoEngine{content: ""})
	video := e.interruptedVideo(t, "0f8fad5b-video", job.StatusQueued, 0)
	e.run(t)

	done := e.waitStatus(t, direct.ID, job.StatusCompleted)
	if fi, err := os.Stat(filepath.Join(direct.DestinationDir, "empty.txt")); err != nil || fi.Size() != 0 || done.Progress != 100 {
		t.Fatalf("empty file: %v, job %+v", err, done)
	}
	failed := e.waitStatus(t, video.ID, job.StatusFailed)
	if failed.Error != "The downloaded file is empty or incomplete. Retry downloads it again." || len(fileNames(t, video.DestinationDir)) != 1 {
		t.Fatalf("empty video: %q, folder %v", failed.Error, fileNames(t, video.DestinationDir))
	}
}

type freeBytes int64

func (f freeBytes) FreeBytes(string) (int64, error) { return int64(f), nil }

// Nine tenths of the file are stored, and there is room for the rest only.
func TestDownloadGoesOnWhenTheRestFits(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	e.registry.SetDirectEngine("aria2")
	e.manager.SetStorageService(storage.NewStorageService(nil, e.settings, freeBytes(1<<30+100), filepath.Join(e.dir, "downloads"), e.dir))
	j, err := e.manager.Create(ctx, "https://example.com/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	j.TotalBytes = 1000
	if err := e.jobs.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(j.WorkDir, storage.WorkDirMarkerFilename), j.ID)
	put(t, filepath.Join(j.WorkDir, "f.bin"), strings.Repeat("x", 900))
	if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: job.QueueActionStart}); err != nil || len(e.aria2.started) != 1 {
		t.Fatalf("%v, started %d times", err, len(e.aria2.started))
	}
}

func TestFullDriveIsExplained(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	e.manager.SetStorageService(storage.NewStorageService(nil, e.settings, freeBytes(512<<20), filepath.Join(e.dir, "downloads"), e.dir))
	j, err := e.manager.Create(ctx, "https://example.com/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: job.QueueActionStart}); !errors.Is(err, storage.ErrInsufficientDiskSpace) {
		t.Fatal(err)
	}
	stored, _ := e.jobs.GetByID(ctx, j.ID)
	if stored.Status != job.StatusFailed || !strings.HasPrefix(stored.Error, "Not enough free space on ") || !strings.HasSuffix(stored.Error, " 512.0 MiB free. GoDownloader keeps 1.0 GiB free (Settings > Storage).") {
		t.Fatalf("%s: %q", stored.Status, stored.Error)
	}
}

// otherDrive is the storage service of a PC whose download folder is on another drive.
type otherDrive struct{ *storage.StorageService }

func (otherDrive) NeedsCopy(string, string) bool { return true }

func TestCopyingToAnotherDriveIsShownButNotStored(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("content")) }))
	defer server.Close()
	e := newNetworkEnv(t, false)
	e.manager.SetStorageService(otherDrive{storage.NewStorageService(nil, e.settings, nil, filepath.Join(e.dir, "downloads"), e.dir)})
	seen := e.bus.Subscribe()
	defer e.bus.Unsubscribe(seen)
	j, err := e.manager.Create(ctx, server.URL+"/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	e.run(t)
	saving := false
	for timeout := time.After(20 * time.Second); ; {
		select {
		case event := <-seen:
			if event.Job.Error == "Saving the file to "+j.DestinationDir+"..." && event.Job.Status == job.StatusDownloading {
				saving = true
			}
			if event.Type != job.EventJobCompleted {
				continue
			}
			if stored, _ := e.jobs.GetByID(ctx, j.ID); !saving || event.Job.Error != "" || stored.Error != "" {
				t.Fatalf("shown %v, finished with %q, stored %q", saving, event.Job.Error, stored.Error)
			}
			return
		case <-timeout:
			t.Fatal("the download did not finish")
		}
	}
}

// videoEngine stands for yt-dlp: a started video is finished at once, with the given content.
type videoEngine struct {
	fakeEngine
	content string

	mu     sync.Mutex
	starts []string // selected format and the files that were already in the work folder
}

func (v *videoEngine) Start(_ context.Context, j *job.Job, dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	start := j.MediaInfo.SelectedFmt
	for _, entry := range entries {
		if entry.Name() != storage.WorkDirMarkerFilename {
			start += " " + entry.Name()
		}
	}
	v.mu.Lock()
	v.starts = append(v.starts, start)
	v.mu.Unlock()
	return j.ID, os.WriteFile(filepath.Join(dir, "video.mp4"), []byte(v.content), 0o644)
}

func (v *videoEngine) Status(_ context.Context, j *job.Job) (*job.EngineStatus, error) {
	return &job.EngineStatus{Status: job.StatusCompleted, OutputPath: filepath.Join(j.WorkDir, "video.mp4")}, nil
}

func (v *videoEngine) started() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.starts...)
}

// interruptedVideo stores a video as GoDownloader leaves it behind when it ends: started the given number of times.
func (e *networkEnv) interruptedVideo(t *testing.T, id string, status job.JobStatus, starts int) *job.Job {
	t.Helper()
	ctx := context.Background()
	j := &job.Job{ID: id, Source: "https://example.com/v", Name: "Video", Type: job.TypeMedia, Engine: "ytdlp", Status: status, Priority: job.JobPriorityNormal,
		DestinationDir: filepath.Join(e.dir, "downloads"), WorkDir: filepath.Join(e.dir, "tmp", id), ConflictPolicy: job.ConflictPolicyRename,
		MediaInfo: &job.MediaInfo{SelectedFmt: "137", Formats: []job.MediaFormat{{FormatID: "137"}}}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if status != job.StatusQueued {
		j.EngineID, j.Progress, j.CompletedBytes, j.TotalBytes, j.Error = id, 60, 6, 10, "old reason"
	}
	if err := e.jobs.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(j.WorkDir, storage.WorkDirMarkerFilename), id)
	if status == job.StatusQueued {
		if err := e.queue.Enqueue(ctx, &job.QueueEntry{JobID: id, Position: 1, Action: job.QueueActionStart, EnqueuedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return j
	}
	put(t, filepath.Join(j.WorkDir, "video.f137.mp4.part"), "partial")
	for n := 1; n <= starts; n++ {
		if err := e.history.CreateExecution(ctx, &job.JobExecution{JobID: id, AttemptNumber: n, EngineFamily: job.EngineFamilyYtDlp, RuntimeMode: job.RuntimeModeManaged}); err != nil {
			t.Fatal(err)
		}
	}
	return j
}

func TestVideosStartAgainAfterARestart(t *testing.T) {
	ctx := context.Background()
	for _, status := range []job.JobStatus{job.StatusDownloading, job.StatusProcessing} {
		t.Run(string(status), func(t *testing.T) {
			e := newNetworkEnv(t, false)
			engine := &videoEngine{content: "video"}
			e.registry.Register("ytdlp", engine)
			j := e.interruptedVideo(t, "video-1", status, 3)
			e.run(t)
			done := e.waitStatus(t, j.ID, job.StatusCompleted)
			if starts := engine.started(); len(starts) != 1 || starts[0] != "137" {
				t.Errorf("started with %q, want the chosen format and an empty work folder", starts)
			}
			if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "video" || done.Error != "" {
				t.Errorf("%q, %v, job %+v", content, err, done)
			}
			if latest, err := e.history.GetLatestExecution(ctx, j.ID); err != nil || latest.AttemptNumber != 4 {
				t.Errorf("start not counted: %+v, %v", latest, err)
			}
			if s := e.manager.GetRecoverySummary(); s.RequeuedMediaJobs != 1 || s.InterruptedMediaJobs != 0 || len(s.Issues) != 0 {
				t.Errorf("summary %+v", s)
			}
		})
	}
}

// Every start makes GoDownloader crash. The video stops being started again, and the queue does not keep it either.
func TestVideoThatEndsGoDownloaderIsNotStartedForEver(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 1)
	starts := 1
	for ; starts < 50; starts++ {
		e.manager.Recover(ctx)
		stored, _ := e.jobs.GetByID(ctx, j.ID)
		if stored.Status == job.StatusFailed {
			break
		}
		if stored.Status != job.StatusQueued || stored.EngineID != "" || stored.Error != "" || stored.CompletedBytes != 0 || stored.Progress != 0 {
			t.Fatalf("after start %d: %+v", starts, stored)
		}
		if err := e.manager.DispatchQueuedJob(ctx, &job.QueuedJob{JobID: j.ID, Action: job.QueueActionStart}); err != nil {
			t.Fatal(err)
		}
	}
	if starts != 10 {
		t.Fatalf("%d starts", starts)
	}
	if s := e.manager.GetRecoverySummary(); s.InterruptedMediaJobs != 1 || s.RequeuedMediaJobs != 0 {
		t.Errorf("summary %+v", s)
	}
}

func TestVideoThatCannotStartAgainFails(t *testing.T) {
	ctx := context.Background()
	for name, breakJob := range map[string]func(*networkEnv, *job.Job){
		"no format chosen":        func(e *networkEnv, j *job.Job) { j.MediaInfo.SelectedFmt = "" },
		"no information about it": func(e *networkEnv, j *job.Job) { j.MediaInfo = nil },
		"work folder of another job": func(e *networkEnv, j *job.Job) {
			_ = os.WriteFile(filepath.Join(j.WorkDir, storage.WorkDirMarkerFilename), []byte("x"), 0o644)
		},
		"no record of an earlier start": nil,
	} {
		t.Run(name, func(t *testing.T) {
			e := newNetworkEnv(t, false)
			starts := 1
			if breakJob == nil {
				starts = 0
			}
			j := e.interruptedVideo(t, "video-1", job.StatusDownloading, starts)
			if breakJob != nil {
				breakJob(e, j)
			}
			if err := e.jobs.Update(ctx, j); err != nil {
				t.Fatal(err)
			}
			e.manager.Recover(ctx)
			if stored, _ := e.jobs.GetByID(ctx, j.ID); stored.Status != job.StatusFailed || stored.Error != "Media download was interrupted by application restart. Retry the job." {
				t.Fatalf("%s %q", stored.Status, stored.Error)
			}
		})
	}
}

func TestPauseAndCancelWinOverTheRestartOfAVideo(t *testing.T) {
	ctx := context.Background()
	for name, act := range map[job.JobStatus]func(*networkEnv, string) error{
		job.StatusPaused:    func(e *networkEnv, id string) error { _, err := e.manager.Pause(ctx, id); return err },
		job.StatusCancelled: func(e *networkEnv, id string) error { _, err := e.manager.Cancel(ctx, id); return err },
	} {
		t.Run(string(name), func(t *testing.T) {
			e := newNetworkEnv(t, false)
			engine := &videoEngine{content: "video"}
			e.registry.Register("ytdlp", engine)
			j := e.interruptedVideo(t, "video-1", job.StatusDownloading, 1)
			e.manager.Recover(ctx)
			if err := act(e, j.ID); err != nil {
				t.Fatal(err)
			}
			e.run(t)
			other := e.interruptedVideo(t, "video-2", job.StatusQueued, 0) // proves that the queue was worked through
			e.manager.GetScheduler().Kick()
			e.waitStatus(t, other.ID, job.StatusCompleted)
			if stored, _ := e.jobs.GetByID(ctx, j.ID); stored.Status != name || len(engine.started()) != 1 {
				t.Fatalf("%s, %d videos started", stored.Status, len(engine.started()))
			}
		})
	}
}

// The user cleaned up the folder with the unfinished files while GoDownloader was closed: the download starts over.
func TestDownloadWithoutItsWorkFolderStartsOver(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("content")) }))
	defer server.Close()
	e := newNetworkEnv(t, false)
	j, err := e.manager.Create(ctx, server.URL+"/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	j.Status, j.Engine, j.EngineID = job.StatusDownloading, nativehttp.EngineName, j.ID
	if err := e.jobs.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := e.history.SaveHTTPCheckpoint(ctx, &job.HTTPCheckpoint{JobID: j.ID, CheckpointVersion: 1, EffectiveURL: j.Source, ETag: `"a"`, ContentLength: 7,
		RangeSupported: true, StagingPath: filepath.Join(j.WorkDir, "f.bin.part"), VerifiedBytes: 4}, nil); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	done := e.waitCompleted(t, j.ID)
	if content, err := os.ReadFile(done.FinalPath); err != nil || string(content) != "content" {
		t.Fatalf("%q, %v", content, err)
	}
}

// Work folders next to the downloads are cleaned up at the start like those in the temporary folder. A folder there that
// this installation does not know can belong to another one.
func TestWorkFoldersNextToTheDownloadsAreCleanedUp(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, false)
	hidden := filepath.Join(e.dir, "downloads", ".godownloader")
	folder := func(id string, status job.JobStatus) string {
		dir := filepath.Join(hidden, id)
		put(t, filepath.Join(dir, storage.WorkDirMarkerFilename), id)
		put(t, filepath.Join(dir, "f.part"), "partial")
		if status != "" {
			if err := e.jobs.Create(ctx, &job.Job{ID: id, Source: "https://example.com/" + id, Type: job.TypeDownload, Engine: nativehttp.EngineName, Status: status, WorkDir: dir,
				DestinationDir: filepath.Dir(hidden), CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	folder("cancelled", job.StatusCancelled)
	folder("failed", job.StatusFailed)
	folder("paused", job.StatusPaused)
	folder("unknown", "")
	// A temporary folder the user no longer uses can be on a network drive that does not answer: it is not opened.
	earlier := filepath.Join(e.dir, "earlier", "done")
	put(t, filepath.Join(earlier, storage.WorkDirMarkerFilename), "done")
	if err := e.jobs.Create(ctx, &job.Job{ID: "done", Source: "https://example.com/done", Type: job.TypeDownload, Engine: nativehttp.EngineName, Status: job.StatusCompleted,
		WorkDir: earlier, DestinationDir: filepath.Dir(hidden), CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	if _, err := os.Stat(earlier); err != nil {
		t.Errorf("earlier temporary folder: %v", err)
	}
	if left := strings.Join(fileNames(t, hidden), " "); left != "failed paused unknown" {
		t.Fatalf("left: %s", left)
	}
}

// GoDownloader or the PC ended while a finished file was being saved.
func TestSavingGoesOnAfterARestart(t *testing.T) {
	ctx := context.Background()
	const unusable = "The downloaded file is empty or incomplete. Retry downloads it again."
	for _, c := range []struct {
		name     string
		jobType  string
		policy   job.FilenameConflictPolicy
		source   string
		target   string // what is at the recorded name
		halfCopy bool
		failure  string
		want     map[string]string // files in the folder afterwards
	}{
		{name: "damaged file", jobType: job.TypeDownload, policy: job.ConflictPolicyOverwrite, target: "old film", failure: unusable, want: map[string]string{"film.mp4": "old film"}},
		{name: "damaged video", jobType: job.TypeMedia, policy: job.ConflictPolicyOverwrite, target: "old film", failure: unusable, want: map[string]string{"film.mp4": "old film"}},
		{name: "copy complete, rename", jobType: job.TypeDownload, policy: job.ConflictPolicyRename, source: "new", target: "new", want: map[string]string{"film.mp4": "new"}},
		{name: "copy complete, fail", jobType: job.TypeDownload, policy: job.ConflictPolicyFail, source: "new", target: "new", want: map[string]string{"film.mp4": "new"}},
		{name: "copy complete, overwrite", jobType: job.TypeDownload, policy: job.ConflictPolicyOverwrite, source: "new", target: "new", want: map[string]string{"film.mp4": "new"}},
		{name: "other file of the same size", jobType: job.TypeDownload, policy: job.ConflictPolicyRename, source: "new", target: "own", want: map[string]string{"film.mp4": "own", "film (1).mp4": "new"}},
		{name: "half copy, name taken", jobType: job.TypeMedia, policy: job.ConflictPolicyRename, source: "new", target: "user", halfCopy: true, want: map[string]string{"film.mp4": "user", "film (1).mp4": "new"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newNetworkEnv(t, false)
			j := &job.Job{ID: "job_ab12cd34", Source: "https://example.com/film.mp4", Name: "film.mp4", Type: c.jobType, Engine: nativehttp.EngineName, Status: job.StatusProcessing,
				DestinationDir: filepath.Join(e.dir, "downloads"), WorkDir: filepath.Join(e.dir, "tmp", "job_ab12cd34"), ConflictPolicy: c.policy, CreatedAt: time.Now(), UpdatedAt: time.Now()}
			if err := e.jobs.Create(ctx, j); err != nil {
				t.Fatal(err)
			}
			source, target := filepath.Join(j.WorkDir, "film.mp4"), filepath.Join(j.DestinationDir, "film.mp4")
			put(t, filepath.Join(j.WorkDir, storage.WorkDirMarkerFilename), j.ID)
			put(t, source, c.source)
			if c.halfCopy {
				// The copy that is cut off gets its name from the code that makes it.
				restore := storage.SetRenameFuncForTest(func(from, _ string) error {
					if from != source {
						panic("the PC switches off")
					}
					return errors.New("another drive")
				})
				func() {
					defer func() { _ = recover() }()
					_ = storage.MoveOrCopyFileExact(source, target, true)
				}()
				restore()
				if names := fileNames(t, j.DestinationDir); len(names) != 1 || names[0] == "film.mp4" {
					t.Fatalf("no half copy: %v", names)
				}
			}
			put(t, target, c.target)
			if err := e.history.SaveFinalizationRecord(ctx, &job.FinalizationRecord{ID: "rec", JobID: j.ID, StagingPath: source, DestinationPath: target, ExpectedSize: 3,
				ConflictPolicy: string(c.policy), Phase: job.FinalizationPhaseInProgress, CleanupPath: j.WorkDir, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			e.manager.Recover(ctx)

			got := map[string]string{}
			for _, name := range fileNames(t, j.DestinationDir) {
				content, err := os.ReadFile(filepath.Join(j.DestinationDir, name))
				if err != nil {
					t.Fatal(err)
				}
				got[name] = string(content)
			}
			if !maps.Equal(got, c.want) {
				t.Errorf("files %v, want %v", got, c.want)
			}
			stored, _ := e.jobs.GetByID(ctx, j.ID)
			if c.failure != "" {
				if stored.Status != job.StatusFailed || stored.Error != c.failure {
					t.Errorf("%s: %q", stored.Status, stored.Error)
				}
				return
			}
			if stored.Status != job.StatusCompleted || got[filepath.Base(stored.FinalPath)] != "new" || len(fileNames(t, j.WorkDir)) != 0 {
				t.Errorf("job %+v, work folder %v", stored, fileNames(t, j.WorkDir))
			}
			if runtime.GOOS == "windows" {
				if mark, err := os.ReadFile(stored.FinalPath + ":Zone.Identifier"); err != nil || !strings.Contains(string(mark), "ZoneId=3") {
					t.Errorf("mark of the web %q, %v", mark, err)
				}
			}
		})
	}
}
