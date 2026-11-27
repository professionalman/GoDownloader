package job_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/storage"

	"github.com/google/uuid"
)

// D-6: staged direct (aria2) downloads complete through the same FinalizationJournal as media. These cover an
// interruption during publication (D6-T08) and after publication but before the durable completion acknowledgement
// (D6-T09), against the real SQLite job and execution repositories.

func stagedDirectJob(t *testing.T, ctx context.Context, repo interface {
	Create(context.Context, *job.Job) error
}, id, downloadDir, workDir string) *job.Job {
	t.Helper()
	j := &job.Job{
		ID: id, Source: "http://127.0.0.1/b/file.bin", Name: "file.bin",
		Type: job.TypeDownload, Status: job.StatusDownloading, Engine: "aria2", EngineID: "gid-1",
		DestinationDir: downloadDir, WorkDir: workDir,
		ConflictPolicy: job.FilenameConflictPolicy(storage.ConflictPolicyRename),
		CreatedAt:      time.Now(), UpdatedAt: time.Now(),
	}
	if err := repo.Create(ctx, j); err != nil {
		t.Fatalf("create job: %v", err)
	}
	return j
}

func TestD6_T08_InterruptedPublicationRecovers(t *testing.T) {
	ctx := context.Background()
	mgr, jobRepo, execRepo, _, downloadDir, tempDir := setupFinalizationTest(t)
	payload := bytes.Repeat([]byte("direct-download-payload-B-"), 4096)
	id := "d6-t08"
	workDir, src := setupWorkDirWithFile(t, tempDir, id, "file.bin", payload)
	stagedDirectJob(t, ctx, jobRepo, id, downloadDir, workDir)
	dest := filepath.Join(downloadDir, "file.bin")
	rec := &job.FinalizationRecord{
		ID: uuid.New().String(), JobID: id, StagingPath: src, DestinationPath: dest,
		ExpectedSize: int64(len(payload)), ConflictPolicy: string(storage.ConflictPolicyRename),
		Phase: job.FinalizationPhaseInProgress, CleanupPath: workDir, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := execRepo.SaveFinalizationRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}

	mgr.Recover(ctx)

	got, _ := jobRepo.GetByID(ctx, id)
	if got.Status != job.StatusCompleted || got.FinalPath != dest {
		t.Fatalf("status=%s final=%s err=%s", got.Status, got.FinalPath, got.Error)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, payload) {
		t.Fatal("published content differs from the staged artifact")
	}
	if _, err := os.Stat(workDir); !os.IsNotExist(err) {
		t.Fatal("staging not cleaned after recovered publication")
	}
	if fin, _ := execRepo.GetFinalizationByJobID(ctx, id); fin == nil || fin.Phase != job.FinalizationPhaseComplete {
		t.Fatalf("journal not completed: %+v", fin)
	}
}

func TestD6_T09_PublishedButNotAcknowledgedIsIdempotent(t *testing.T) {
	ctx := context.Background()
	mgr, jobRepo, execRepo, _, downloadDir, tempDir := setupFinalizationTest(t)
	payload := bytes.Repeat([]byte("published-before-crash-"), 4096)
	id := "d6-t09"
	// Publication already happened (staging file moved), then the process died before the DB commit.
	workDir := filepath.Join(tempDir, "workdirs", id)
	_ = os.MkdirAll(workDir, 0755)
	_ = os.WriteFile(filepath.Join(workDir, storage.WorkDirMarkerFilename), []byte(id+"\n"), 0644)
	dest := filepath.Join(downloadDir, "file.bin")
	if err := os.WriteFile(dest, payload, 0644); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(downloadDir, "file (1).bin")
	unrelatedBytes := []byte("unrelated user file")
	_ = os.WriteFile(unrelated, unrelatedBytes, 0644)
	stagedDirectJob(t, ctx, jobRepo, id, downloadDir, workDir)
	rec := &job.FinalizationRecord{
		ID: uuid.New().String(), JobID: id, StagingPath: filepath.Join(workDir, "file.bin"), DestinationPath: dest,
		ExpectedSize: int64(len(payload)), ConflictPolicy: string(storage.ConflictPolicyRename),
		Phase: job.FinalizationPhaseValidated, CleanupPath: workDir, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := execRepo.SaveFinalizationRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}

	mgr.Recover(ctx)
	mgr.Recover(ctx) // recovery is idempotent

	got, _ := jobRepo.GetByID(ctx, id)
	if got.Status != job.StatusCompleted || got.FinalPath != dest {
		t.Fatalf("status=%s final=%s", got.Status, got.FinalPath)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, payload) {
		t.Fatal("published artifact changed during recovery")
	}
	if b, _ := os.ReadFile(unrelated); !bytes.Equal(b, unrelatedBytes) {
		t.Fatal("unrelated file was overwritten")
	}
	if _, err := os.Stat(filepath.Join(downloadDir, "file (2).bin")); !os.IsNotExist(err) {
		t.Fatal("recovery published a duplicate copy")
	}
	if fin, _ := execRepo.GetFinalizationByJobID(ctx, id); fin == nil || fin.Phase != job.FinalizationPhaseComplete {
		t.Fatalf("journal not completed: %+v", fin)
	}
}
