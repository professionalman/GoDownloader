package job_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
)

// A user's database can contain downloads that 0.9.2 left at "downloading, 62 %", or marked as failed at its next start,
// although their file was saved. After the update they are finished, without a second download. Without the file, the record alone does not complete a job.
func TestDownloadLeftUnfinishedByAnOlderVersion(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lost.bin" {
			requests.Add(1)
		}
		_, _ = w.Write([]byte("second"))
	}))
	defer server.Close()

	e := newNetworkEnv(t, false)
	leftBehind := func(name string, status job.JobStatus) (id, file string) {
		t.Helper()
		j, err := e.manager.Create(ctx, server.URL+"/"+name)
		if err != nil {
			t.Fatal(err)
		}
		file = filepath.Join(j.DestinationDir, name)
		now := time.Now()
		if err := e.history.SaveFinalizationRecord(ctx, &job.FinalizationRecord{ID: name, JobID: j.ID, StagingPath: filepath.Join(j.WorkDir, name),
			DestinationPath: file, ExpectedSize: 7, Phase: job.FinalizationPhaseComplete, CreatedAt: now, UpdatedAt: now, CompletedAt: &now}); err != nil {
			t.Fatal(err)
		}
		j.Status, j.Engine, j.EngineID = status, nativehttp.EngineName, j.ID
		j.Progress, j.CompletedBytes, j.TotalBytes = 62, 4, 7
		if err := e.jobs.Update(ctx, j); err != nil {
			t.Fatal(err)
		}
		return j.ID, file
	}
	savedID, saved := leftBehind("saved.bin", job.StatusDownloading)
	lostID, lost := leftBehind("lost.bin", job.StatusDownloading)
	failedID, failed := leftBehind("failed.bin", job.StatusFailed)
	failedLostID, _ := leftBehind("failed-lost.bin", job.StatusFailed)
	if err := os.MkdirAll(filepath.Dir(saved), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{saved, failed} {
		if err := os.WriteFile(file, []byte("first!!"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	e.run(t)
	done := e.waitCompleted(t, savedID)
	content, err := os.ReadFile(saved)
	if err != nil || string(content) != "first!!" || done.FinalPath != saved || done.Progress != 100 || done.CompletedBytes != 7 || requests.Load() != 0 {
		t.Fatalf("%d requests, %q (%v), job %+v", requests.Load(), content, err, done)
	}
	if j, err := e.jobs.GetByID(ctx, failedID); err != nil || j.Status != job.StatusCompleted || j.FinalPath != failed || j.Error != "" {
		t.Fatalf("saved download stays failed: %+v, %v", j, err)
	}
	if j, err := e.jobs.GetByID(ctx, failedLostID); err != nil || j.Status != job.StatusFailed {
		t.Fatalf("failed download without its file: %+v, %v", j, err)
	}
	if j, err := e.jobs.GetByID(ctx, lostID); err != nil || j.Status == job.StatusCompleted && j.CompletedBytes == 7 {
		t.Fatalf("completed without the file %s: %+v, %v", lost, j, err)
	}
}
