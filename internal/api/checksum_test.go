package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/engine"
	"downloader/internal/job"
)

func TestCompareJobChecksum(t *testing.T) {
	env := newCovEnv(t, engine.NewRegistry())
	dir := t.TempDir()
	file := filepath.Join(dir, "abc.txt")
	if err := os.WriteFile(file, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]job.JobStatus{"done": job.StatusCompleted, "paused": job.StatusPaused} {
		j := &job.Job{ID: id, Source: "https://example.com/abc.txt", Status: status, Type: job.TypeDownload, Priority: job.JobPriorityNormal,
			DestinationDir: dir, FinalPath: file, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := env.jobs.Create(context.Background(), j); err != nil {
			t.Fatal(err)
		}
	}

	const checksum = `{"checksum":"900150983CD24FB0D6963F7D28E17F72"}`
	runRouteCases(t, env, []routeCase{
		{"bad body", "POST", "/api/v1/jobs/done/checksum", `{`, 400, job.ErrInvalidRequest},
		{"unknown field", "POST", "/api/v1/jobs/done/checksum", `{"md5":"900150983cd24fb0d6963f7d28e17f72"}`, 400, job.ErrInvalidRequest},
		{"no checksum", "POST", "/api/v1/jobs/done/checksum", `{"checksum":"abc"}`, 400, job.ErrInvalidRequest},
		{"missing job", "POST", "/api/v1/jobs/missing/checksum", checksum, 404, job.ErrJobNotFound},
		{"unfinished job", "POST", "/api/v1/jobs/paused/checksum", checksum, 409, job.ErrInvalidJobState},
	})
	rec := env.do(t, "POST", "/api/v1/jobs/done/checksum", checksum)
	const want = `{"algorithm":"MD5","checksum":"900150983cd24fb0d6963f7d28e17f72","matches":true}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != 200 || got != want {
		t.Errorf("the answer is %d %s, want %s", rec.Code, got, want)
	}
}
