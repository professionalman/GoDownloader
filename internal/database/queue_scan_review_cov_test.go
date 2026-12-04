package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
)

// Reviewer-added: scanQueuedJob normalisation (media info decoding, empty priority, zero queue updated_at) and
// scan-error propagation through List / ListRunnable.
func TestCov_QueueScanNormalisesLegacyRows(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	queue := NewSQLiteQueueRepository(db)

	covMustCreate(t, db,
		covJob("m1", job.StatusQueued, "media", job.JobPriorityNormal, covT0),
		covJob("m2", job.StatusQueued, "media", job.JobPriorityNormal, covT0.Add(time.Second)),
	)
	for i, id := range []string{"m1", "m2"} {
		if err := queue.Enqueue(ctx, &job.QueueEntry{JobID: id, Position: int64(i + 1), Action: job.QueueActionStart, EnqueuedAt: covT0, UpdatedAt: covT0}); err != nil {
			t.Fatal(err)
		}
	}
	// m1: valid media info, legacy empty priority, zero queue updated_at. m2: corrupt media info JSON.
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.conn.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`UPDATE jobs SET media_info = ?, priority = '' WHERE id = 'm1'`, `{"title":"Clip","duration":12.5}`)
	mustExec(`UPDATE job_queue SET updated_at = ? WHERE job_id = 'm1'`, time.Time{})
	mustExec(`UPDATE jobs SET media_info = '{not json' WHERE id = 'm2'`)

	check := func(t *testing.T, got []job.QueuedJob) {
		t.Helper()
		byID := map[string]job.QueuedJob{}
		for _, qj := range got {
			byID[qj.JobID] = qj
		}
		m1, ok := byID["m1"]
		if !ok {
			t.Fatalf("m1 missing from %v", got)
		}
		if m1.Job.MediaInfo == nil || m1.Job.MediaInfo.Title != "Clip" || m1.Job.MediaInfo.Duration != 12.5 {
			t.Errorf("m1 media info = %+v", m1.Job.MediaInfo)
		}
		if m1.Job.Priority != job.JobPriorityNormal {
			t.Errorf("empty priority not normalised: %q", m1.Job.Priority)
		}
		if !m1.UpdatedAt.Equal(m1.Job.UpdatedAt) || m1.UpdatedAt.IsZero() {
			t.Errorf("zero queue updated_at not defaulted to job updated_at: %v vs %v", m1.UpdatedAt, m1.Job.UpdatedAt)
		}
		if m1.Job.ID != "m1" || m1.Position != 1 {
			t.Errorf("m1 identity/position = %q/%d", m1.Job.ID, m1.Position)
		}
		m2, ok := byID["m2"]
		if !ok {
			t.Fatalf("m2 missing from %v", got)
		}
		if m2.Job.MediaInfo != nil {
			t.Errorf("corrupt media info decoded: %+v", m2.Job.MediaInfo)
		}
	}

	list, err := queue.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("List len = %d", len(list))
	}
	check(t, list)

	runnable, err := queue.ListRunnable(ctx, covT0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(runnable) != 2 {
		t.Fatalf("ListRunnable len = %d", len(runnable))
	}
	check(t, runnable)

	// A value that cannot be scanned into its Go field surfaces as a wrapped scan error.
	mustExec(`UPDATE jobs SET total_bytes = 'not-a-number' WHERE id = 'm2'`)
	if _, err := queue.List(ctx); err == nil || !strings.Contains(err.Error(), "scan queued job") {
		t.Errorf("List scan err = %v", err)
	}
	if _, err := queue.ListRunnable(ctx, covT0.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "scan runnable job") {
		t.Errorf("ListRunnable scan err = %v", err)
	}
}
