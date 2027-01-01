package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"downloader/internal/database"
	"downloader/internal/engine"
	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
)

func TestReplaceJobLink(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	registry := engine.NewRegistry()
	env := newCovEnv(t, registry)
	registry.Register(nativehttp.EngineName, nativehttp.New(database.NewSQLiteExecutionRepository(env.db)))
	registry.SetDirectEngine(nativehttp.EngineName)
	for id, status := range map[string]job.JobStatus{"paused": job.StatusPaused, "failed": job.StatusFailed, "done": job.StatusCompleted} {
		j := &job.Job{ID: id, Source: "https://example.com/old.zip", Status: status, Type: job.TypeDownload, Engine: nativehttp.EngineName,
			Priority: job.JobPriorityNormal, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := env.jobs.Create(context.Background(), j); err != nil {
			t.Fatal(err)
		}
	}

	link := `{"source":"` + server.URL + `/new.zip?token=2"}`
	runRouteCases(t, env, []routeCase{
		{"bad body", "PUT", "/api/v1/jobs/paused/link", `{`, 400, job.ErrInvalidRequest},
		{"unknown field", "PUT", "/api/v1/jobs/paused/link", `{"url":"https://example.com/new.zip"}`, 400, job.ErrInvalidRequest},
		{"no link", "PUT", "/api/v1/jobs/paused/link", `{}`, 400, job.ErrInvalidURL},
		{"missing job", "PUT", "/api/v1/jobs/missing/link", link, 404, job.ErrJobNotFound},
		{"finished job", "PUT", "/api/v1/jobs/done/link", link, 409, job.ErrInvalidJobState},
	})
	for _, id := range []string{"paused", "failed"} {
		rec := env.do(t, "PUT", "/api/v1/jobs/"+id+"/link", link)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d: %s", id, rec.Code, rec.Body.String())
		}
		var answer job.Job
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		stored, err := env.jobs.GetByID(context.Background(), id)
		if err != nil || stored.Source != server.URL+"/new.zip?token=2" || answer.Source != stored.Source || answer.Status == job.JobStatus(id) {
			t.Errorf("%s: stored %+v (%v), answer %+v", id, stored, err, answer)
		}
	}
}
