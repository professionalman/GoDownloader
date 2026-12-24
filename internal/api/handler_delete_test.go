package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/api"
	"downloader/internal/config"
	"downloader/internal/database"
	"downloader/internal/engine"
	"downloader/internal/job"
	"downloader/internal/settings"
	"downloader/internal/storage"
)

func setupDeleteAPITestRouter(t *testing.T) (http.Handler, job.IJobRepository, *job.Manager) {
	t.Helper()
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("failed to create db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	jobRepo := database.NewSQLiteJobRepository(db)
	queueRepo := database.NewSQLiteQueueRepository(db)
	settingsRepo := database.NewSQLiteSettingsRepository(db)
	catRepo := storage.NewSQLiteCategoryRepository(db.Conn())

	downloadDir := filepath.Join(tempDir, "downloads")
	dataDir := filepath.Join(tempDir, "data")

	settingsSvc := settings.NewSettingsService(settingsRepo, downloadDir, dataDir)
	storageSvc := storage.NewStorageService(catRepo, settingsSvc, storage.NewOSFreeSpaceProvider(), downloadDir, dataDir)
	registry := engine.NewRegistry()
	mgr := job.NewManager(jobRepo, registry, nil, downloadDir, nil, dataDir)
	mgr.SetQueueRepository(queueRepo)
	mgr.SetSettingsService(settingsSvc)
	mgr.SetStorageService(storageSvc)

	cfg := &config.Config{
		DownloadDir: downloadDir,
		DataDir:     dataDir,
		DisableAuth: true,
	}

	router := api.NewRouter(cfg, mgr, nil, settingsSvc, catRepo)
	return router, jobRepo, mgr
}

func TestDeleteJob_Completed_Returns204(t *testing.T) {
	router, jobRepo, _ := setupDeleteAPITestRouter(t)
	ctx := context.Background()

	j := &job.Job{
		ID:        "job-delete-api-1",
		Source:    "https://example.com/test.iso",
		Name:      "test.iso",
		Status:    job.StatusCompleted,
		Type:      job.TypeDownload,
		Engine:    "aria2",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if err := jobRepo.Create(ctx, j); err != nil {
		t.Fatalf("jobRepo.Create failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/job-delete-api-1", bytes.NewBufferString(`{"deleteFiles":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify job is removed from repository
	saved, err := jobRepo.GetByID(ctx, "job-delete-api-1")
	if err != nil || saved != nil {
		t.Fatalf("expected job to be deleted, got err=%v, job=%+v", err, saved)
	}
}

func TestDeleteJob_Active_Returns409(t *testing.T) {
	router, jobRepo, _ := setupDeleteAPITestRouter(t)
	ctx := context.Background()

	j := &job.Job{
		ID:        "job-delete-api-active",
		Source:    "https://example.com/test.iso",
		Name:      "test.iso",
		Status:    job.StatusDownloading,
		Type:      job.TypeDownload,
		Engine:    "aria2",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if err := jobRepo.Create(ctx, j); err != nil {
		t.Fatalf("jobRepo.Create failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/job-delete-api-active", bytes.NewBufferString(`{"deleteFiles":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected status 409 Conflict for downloading job, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Cancel the download before deleting it") {
		t.Fatalf("expected understandable error message, got: %s", rec.Body.String())
	}
}

func TestDeleteJob_NotFound_Returns404(t *testing.T) {
	router, _, _ := setupDeleteAPITestRouter(t)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/nonexistent-id", bytes.NewBufferString(`{"deleteFiles":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteJob_UnknownField_Returns400(t *testing.T) {
	router, jobRepo, _ := setupDeleteAPITestRouter(t)
	ctx := context.Background()

	j := &job.Job{
		ID:        "job-delete-api-bad",
		Source:    "https://example.com/test.iso",
		Name:      "test.iso",
		Status:    job.StatusCompleted,
		Type:      job.TypeDownload,
		Engine:    "aria2",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	_ = jobRepo.Create(ctx, j)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/job-delete-api-bad", bytes.NewBufferString(`{"deleteFiles":false,"unknown":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400 Bad Request on unknown field, got %d: %s", rec.Code, rec.Body.String())
	}
}

// "Clear finished" removes many downloads from the list in one request. Their files stay, unfinished ones are refused.
func TestBulkDeleteRemovesFinishedDownloadsAndKeepsFiles(t *testing.T) {
	router, jobRepo, mgr := setupDeleteAPITestRouter(t)
	ctx := context.Background()
	file := filepath.Join(mgr.GetDefaultDownloadDir(), "done.iso")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]job.JobStatus{"done": job.StatusCompleted, "failed": job.StatusFailed, "cancelled": job.StatusCancelled, "paused": job.StatusPaused} {
		j := &job.Job{ID: id, Type: job.TypeDownload, Engine: "native_http", Status: status, DestinationDir: filepath.Dir(file)}
		if id == "done" {
			j.FinalPath = file
		}
		if err := jobRepo.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/jobs/bulk",
		strings.NewReader(`{"action":"delete","jobIds":["done","failed","cancelled","paused","unknown"]}`)))
	var resp job.BulkActionResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d, %v", rec.Code, err)
	}
	if resp.Succeeded != 3 || resp.Failed != 2 || len(resp.Results) != 5 {
		t.Fatalf("response = %+v", resp)
	}
	for _, result := range resp.Results {
		if result.Job != nil {
			t.Errorf("%s: a removed job is returned", result.JobID)
		}
		if result.JobID == "paused" && (result.Error == nil || result.Error.Message != "Only finished, failed or cancelled downloads can be removed.") {
			t.Errorf("paused: %+v", result.Error)
		}
	}
	left, err := jobRepo.List(ctx)
	if err != nil || len(left) != 1 || left[0].ID != "paused" {
		t.Fatalf("left in the list: %+v, %v", left, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the downloaded file: %v", err)
	}
}
