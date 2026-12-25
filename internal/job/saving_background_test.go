package job_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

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
// same name for the slow drive waits and gets its own name, and a cancel that comes too late does not lose the file.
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
	cancelled := make(chan error, 1)
	go func() {
		_, err := e.manager.Cancel(ctx, first.ID)
		cancelled <- err
	}()
	for range 3 {
		e.waitStatus(t, add("/3/file.bin", filepath.Join(e.dir, "fast")).ID, job.StatusCompleted)
	}
	for _, waiting := range []*job.Job{first, second} {
		if j, _ := e.jobs.GetByID(ctx, waiting.ID); j.Status == job.StatusCompleted {
			t.Fatalf("job %s is completed before its file was saved", j.ID)
		}
	}
	release()
	if err := <-cancelled; err == nil {
		t.Error("the finished download was cancelled")
	}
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
}
