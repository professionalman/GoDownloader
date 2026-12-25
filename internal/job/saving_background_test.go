package job_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/storage"
)

// slowDrive is the storage service of a PC on which saving to one folder takes until release is closed.
type slowDrive struct {
	*storage.StorageService
	folder  string
	entered chan struct{}
	once    *sync.Once
	release chan struct{}
}

func (s slowDrive) FinalizeFileToPath(ctx context.Context, src, dst string, overwrite bool) error {
	if filepath.Dir(dst) == s.folder {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.StorageService.FinalizeFileToPath(ctx, src, dst, overwrite)
}

// While a finished file is copied to a slow drive, other downloads show their progress and finish. A second file with the
// same name for the slow drive waits and gets its own name. One that waits can still be cancelled. A cancel that comes too
// late is refused soon, not after the copy, and does not lose the file.
func TestSlowSavingHoldsUpNoOtherDownload(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(r.URL.Path)) }))
	defer server.Close()
	e := newNetworkEnv(t, false)
	drive := slowDrive{
		StorageService: storage.NewStorageService(nil, e.settings, nil, filepath.Join(e.dir, "downloads"), e.dir),
		folder:         filepath.Join(e.dir, "slow"), entered: make(chan struct{}), once: new(sync.Once), release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(drive.release) })
	e.manager.SetStorageService(drive)
	e.run(t)
	t.Cleanup(release) // before the manager is stopped, which waits for the copy
	add := func(path, folder string) *job.Job {
		t.Helper()
		j, err := e.manager.CreateWithOptions(ctx, server.URL+path, job.CreateOptions{DestinationDir: folder, ConflictPolicy: job.ConflictPolicyRename})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}

	first := add("/1/file.bin", drive.folder)
	<-drive.entered
	second := add("/2/file.bin", drive.folder)
	unwanted := add("/4/unwanted.bin", drive.folder)
	waitUntil(func() bool {
		return len(fileNames(t, unwanted.WorkDir)) == 1 && fileNames(t, unwanted.WorkDir)[0] == "unwanted.bin"
	})
	time.Sleep(600 * time.Millisecond) // the monitor has seen that it is finished
	began := time.Now()
	if j, err := e.manager.Cancel(ctx, unwanted.ID); err != nil || j.Status != job.StatusCancelled {
		t.Errorf("a finished download that waits for its turn cannot be cancelled: %v", err)
	}
	if _, err := e.manager.Cancel(ctx, first.ID); err == nil {
		t.Error("a file was cancelled while it was saved")
	}
	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("the answers took %s", took)
	}
	for range 3 {
		e.waitStatus(t, add("/3/file.bin", filepath.Join(e.dir, "fast")).ID, job.StatusCompleted)
	}
	for _, waiting := range []*job.Job{first, second} {
		if j, _ := e.jobs.GetByID(ctx, waiting.ID); j.Status == job.StatusCompleted {
			t.Fatalf("job %s is completed before its file was saved", j.ID)
		}
	}
	release()
	saved := map[string]string{}
	for _, waiting := range []*job.Job{first, second} {
		path := e.waitStatus(t, waiting.ID, job.StatusCompleted).FinalPath
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		saved[string(content)] = path
	}
	if names := fileNames(t, drive.folder); len(names) != 2 || saved["/1/file.bin"] == saved["/2/file.bin"] || len(saved) != 2 {
		t.Fatalf("saved %v, folder %v", saved, names)
	}
	if j, _ := e.jobs.GetByID(ctx, unwanted.ID); j.Status != job.StatusCancelled {
		t.Fatalf("the cancelled download is %s", j.Status)
	}
}

// slowCleanup is a storage service that needs until release is closed to remove the first work folder.
type slowCleanup struct {
	*storage.StorageService
	entered, release chan struct{}
	once             *sync.Once
}

func (s slowCleanup) CleanupWorkDir(ctx context.Context, jobID, workDir string) error {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.StorageService.CleanupWorkDir(ctx, jobID, workDir)
}

// A download is stored as completed a moment before its work folder is removed. A delete at this moment waits: it used to
// remove the file, stumble over the work folder and leave a completed download without its file.
func TestDeleteWaitsForTheEndOfSaving(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("content")) }))
	defer server.Close()
	e := newNetworkEnv(t, false)
	slow := slowCleanup{
		StorageService: storage.NewStorageService(nil, e.settings, nil, filepath.Join(e.dir, "downloads"), e.dir),
		entered:        make(chan struct{}), release: make(chan struct{}), once: new(sync.Once),
	}
	release := sync.OnceFunc(func() { close(slow.release) })
	e.manager.SetStorageService(slow)
	e.run(t)
	t.Cleanup(release)
	j, err := e.manager.CreateWithOptions(ctx, server.URL+"/file.bin", job.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	<-slow.entered
	done := e.waitStatus(t, j.ID, job.StatusCompleted)
	deleted := make(chan error, 1)
	go func() { deleted <- e.manager.Delete(ctx, j.ID, job.DeleteJobOptions{DeleteFiles: true}) }()
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(done.FinalPath); err != nil {
		t.Errorf("the file was removed before the download was ready for it: %v", err)
	}
	release()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if left, _ := e.jobs.GetByID(ctx, j.ID); left != nil || len(fileNames(t, done.DestinationDir)) != 0 {
		t.Fatalf("left: %+v, %v", left, fileNames(t, done.DestinationDir))
	}
}
