package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

var covT0 = time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)

// newCovRepoDB returns a migrated in-memory DB on the fault driver.
func newCovRepoDB(t *testing.T) *DB {
	t.Helper()
	db := newCovMemDB(t, nil)
	t.Cleanup(func() { db.conn.Close() })
	if err := db.migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func covJob(id string, status job.JobStatus, typ string, prio job.JobPriority, created time.Time) *job.Job {
	return &job.Job{
		ID: id, Source: "src-" + id, Name: "name-" + id, Status: status, Type: typ, Engine: "aria2",
		Priority: prio, CreatedAt: created, UpdatedAt: created,
	}
}

func covMustCreate(t *testing.T, db *DB, jobs ...*job.Job) {
	t.Helper()
	for _, j := range jobs {
		if err := NewSQLiteJobRepository(db).Create(context.Background(), j); err != nil {
			t.Fatalf("create %s: %v", j.ID, err)
		}
	}
}

// covDump returns every row of every table, formatted, for whole-database equality checks.
func covDump(t *testing.T, db *DB) map[string][]string {
	t.Helper()
	rows, err := db.conn.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	out := map[string][]string{}
	for _, tbl := range tables {
		r, err := db.conn.Query(`SELECT * FROM ` + tbl + ` ORDER BY 1, 2`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					vals[i] = string(b)
				}
			}
			out[tbl] = append(out[tbl], fmt.Sprint(vals...))
		}
		r.Close()
	}
	return out
}

// ---------------------------------------------------------------------------
// DB-level helpers
// ---------------------------------------------------------------------------

func TestCov_DBPathTransactionAndLegacyHelpers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.Path() != path || db.Conn() == nil {
		t.Fatalf("Path = %q", db.Path())
	}

	j := covJob("legacy-1", job.StatusQueued, "download", "", covT0)
	if err := db.CreateJob(j); err != nil {
		t.Fatal(err)
	}
	j.Name = "renamed"
	if err := db.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	if !j.UpdatedAt.After(covT0) {
		t.Error("UpdateJob did not refresh UpdatedAt")
	}
	got, err := db.GetJob("legacy-1")
	if err != nil || got == nil || got.Name != "renamed" || got.Priority != job.JobPriorityNormal {
		t.Fatalf("GetJob = %+v, %v", got, err)
	}
	all, err := db.GetAllJobs()
	if err != nil || len(all) != 1 || all[0].ID != "legacy-1" {
		t.Fatalf("GetAllJobs = %v, %v", all, err)
	}

	sentinel := errors.New("rollback me")
	err = db.Transaction(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM jobs`); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Transaction err = %v", err)
	}
	if all, _ := db.GetAllJobs(); len(all) != 1 {
		t.Fatal("failed transaction was not rolled back")
	}

	db.Close()
	if _, err := db.GetAllJobs(); err == nil {
		t.Error("GetAllJobs on closed DB should fail")
	}
	if err := db.Transaction(context.Background(), func(*sql.Tx) error { return nil }); err == nil || !strings.Contains(err.Error(), "begin transaction") {
		t.Errorf("Transaction on closed DB err = %v", err)
	}
}

func TestCov_NewFailsOnUnopenablePath(t *testing.T) {
	// A directory cannot be opened as a database file.
	if _, err := New(t.TempDir()); err == nil {
		t.Fatal("expected error opening a directory as a database")
	}
}

func TestCov_NewMigrationFailureClosesAndReports(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	// A "jobs" view makes the very first migration step (PRAGMA/ALTER on jobs) fail.
	if _, err := raw.Exec(`CREATE VIEW jobs AS SELECT 1 AS id`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := New(path); err == nil || !strings.Contains(err.Error(), "failed to run migrations") {
		t.Fatalf("err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// settings / secrets
// ---------------------------------------------------------------------------

func TestCov_SettingsRepository(t *testing.T) {
	ctx := context.Background()
	repo := NewSQLiteSettingsRepository(newCovRepoDB(t))
	if v, err := repo.Get(ctx, "missing"); err != nil || v != "" {
		t.Fatalf("missing = %q, %v", v, err)
	}
	for _, v := range []string{"one", "two"} {
		if err := repo.Set(ctx, "k", v); err != nil {
			t.Fatal(err)
		}
		if got, err := repo.Get(ctx, "k"); err != nil || got != v {
			t.Fatalf("Get after Set(%q) = %q, %v", v, got, err)
		}
	}
}

// ---------------------------------------------------------------------------
// jobs
// ---------------------------------------------------------------------------

func TestCov_JobPriorityQueuePositionAndCounts(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	jobs := NewSQLiteJobRepository(db)
	queue := NewSQLiteQueueRepository(db)
	covMustCreate(t, db,
		covJob("a", job.StatusQueued, "download", job.JobPriorityNormal, covT0),
		covJob("b", job.StatusDownloading, "download", job.JobPriorityNormal, covT0.Add(time.Second)),
		covJob("c", job.StatusDownloading, "media", job.JobPriorityHigh, covT0.Add(2*time.Second)),
	)
	if n, err := jobs.CountDownloading(ctx); err != nil || n != 2 {
		t.Fatalf("CountDownloading = %d, %v", n, err)
	}
	for status, want := range map[job.JobStatus]int{job.StatusQueued: 1, job.StatusDownloading: 2, job.StatusPaused: 0} {
		if n, err := jobs.CountByStatus(ctx, status); err != nil || n != want {
			t.Fatalf("CountByStatus %s = %d, %v; want %d", status, n, err, want)
		}
	}

	if pos, err := queue.NextPosition(ctx, job.JobPriorityNormal); err != nil || pos != 1 {
		t.Fatalf("NextPosition empty = %d, %v", pos, err)
	}
	if err := queue.Enqueue(ctx, &job.QueueEntry{JobID: "a", Position: 4, Action: job.QueueActionStart, EnqueuedAt: covT0, UpdatedAt: covT0}); err != nil {
		t.Fatal(err)
	}
	if pos, err := queue.NextPosition(ctx, job.JobPriorityNormal); err != nil || pos != 5 {
		t.Fatalf("NextPosition = %d, %v", pos, err)
	}
	if pos, _ := queue.NextPosition(ctx, job.JobPriorityHigh); pos != 1 {
		t.Fatalf("NextPosition other lane = %d", pos)
	}

	if err := jobs.UpdateJobPriorityAndQueuePosition(ctx, "a", job.JobPriorityHigh, 9); err != nil {
		t.Fatal(err)
	}
	got, _ := jobs.GetByID(ctx, "a")
	entry, _ := queue.Get(ctx, "a")
	if got.Priority != job.JobPriorityHigh || entry.Position != 9 {
		t.Fatalf("priority=%s position=%d", got.Priority, entry.Position)
	}
	if err := jobs.UpdateJobPriorityAndQueuePosition(ctx, "missing", job.JobPriorityLow, 1); err == nil || !strings.Contains(err.Error(), "not found for priority update") {
		t.Errorf("missing job err = %v", err)
	}
	before := covDump(t, db)
	if err := jobs.UpdateJobPriorityAndQueuePosition(ctx, "b", job.JobPriorityLow, 1); err == nil || !strings.Contains(err.Error(), "queue entry for job b not found") {
		t.Errorf("missing queue entry err = %v", err)
	}
	if !reflect.DeepEqual(covDump(t, db), before) {
		t.Error("priority change was not rolled back when the queue entry is missing")
	}
}

// The queue shows the downloads that the user put first in the order in which they begin.
func TestQueueListsTheFirstOnesInTheirOrder(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	queue := NewSQLiteQueueRepository(db)
	for i, id := range []string{"a", "b", "c"} {
		covMustCreate(t, db, covJob(id, job.StatusQueued, "download", job.JobPriorityNormal, covT0))
		entry := &job.QueueEntry{JobID: id, Position: job.RunNowPositionSentinel, Action: job.QueueActionStart,
			EnqueuedAt: covT0.Add(time.Duration(i) * time.Minute), UpdatedAt: covT0.Add(time.Duration(10-i) * time.Minute)}
		if id == "c" {
			entry.Position, entry.UpdatedAt = 1, covT0 // not put first
		}
		if err := queue.Enqueue(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(items []job.QueuedJob, err error) (ids []string) {
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			ids = append(ids, item.JobID)
		}
		return ids
	}
	want := []string{"b", "a", "c"}
	if got := ids(queue.List(ctx)); !reflect.DeepEqual(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if got := ids(queue.ListRunnable(ctx, covT0.Add(time.Hour))); !reflect.DeepEqual(got, want) {
		t.Errorf("they begin in the order %v, want %v", got, want)
	}
}

func TestCov_JobMediaTransitionsAndCleanups(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	jobs := NewSQLiteJobRepository(db)
	info := &job.MediaInfo{Title: "T", Duration: 3}

	if _, err := jobs.CompleteMediaAnalysis(ctx, "x", "", nil); err == nil {
		t.Error("nil media info should fail")
	}
	if _, err := jobs.SelectMediaFormat(ctx, "x", nil, nil); err == nil {
		t.Error("nil media info should fail")
	}

	covMustCreate(t, db, covJob("m", job.StatusAnalyzing, "media", "", covT0))
	ok, err := jobs.CompleteMediaAnalysis(ctx, "m", "", info)
	if err != nil || !ok {
		t.Fatalf("CompleteMediaAnalysis without title = %v, %v", ok, err)
	}
	got, _ := jobs.GetByID(ctx, "m")
	if got.Name != "name-m" || got.Status != job.StatusAwaitingSelection || got.MediaInfo == nil || got.MediaInfo.Title != "T" {
		t.Fatalf("job = %+v", got)
	}
	if ok, _ := jobs.SelectMediaFormat(ctx, "nope", info, nil); ok {
		t.Error("SelectMediaFormat on missing job reported success")
	}
	ok, err = jobs.SelectMediaFormat(ctx, "m", info, nil)
	if err != nil || !ok {
		t.Fatalf("SelectMediaFormat without entry = %v, %v", ok, err)
	}
	if e, _ := NewSQLiteQueueRepository(db).Get(ctx, "m"); e != nil {
		t.Error("queue entry created without an entry argument")
	}

	// Pending engine cleanups: only completed torrent jobs with the flag.
	done := covJob("t-done", job.StatusCompleted, "torrent", "", covT0)
	done.EngineCleanupPending = true
	other := covJob("t-other", job.StatusCompleted, "download", "", covT0)
	other.EngineCleanupPending = true
	covMustCreate(t, db, done, other, covJob("t-active", job.StatusDownloading, "torrent", "", covT0))
	pending, err := jobs.ListPendingEngineCleanups(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != "t-done" {
		t.Fatalf("ListPendingEngineCleanups = %v, %v", pending, err)
	}
	if err := jobs.DeleteJobCascade(ctx, "nope"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("DeleteJobCascade missing err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// torrents
// ---------------------------------------------------------------------------

func TestCov_TorrentRepositoryLifecycle(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	repo := NewSQLiteTorrentRepository(db)
	jobs := NewSQLiteJobRepository(db)

	ratio := 2.5
	dur := int64(600)
	started := covT0.Add(time.Hour)
	j1 := covJob("tj1", job.StatusDownloading, "torrent", "", covT0)
	rec1 := &job.TorrentJobRecord{JobID: "tj1", InfoHash: "hash-a", Name: "n1", TotalSize: 10, SeedAfterComplete: true,
		CustomTrackers: []string{"udp://t1"}}
	if err := repo.CreateTorrentJobAtomic(ctx, j1, rec1); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetTorrentJob(ctx, "tj1")
	if err != nil || got.SeedingPolicy.Mode != networkpolicy.SeedingModeUnlimited || !reflect.DeepEqual(got.CustomTrackers, []string{"udp://t1"}) {
		t.Fatalf("GetTorrentJob = %+v, %v", got, err)
	}

	// Update with full policy values and no explicit mode (derived from SeedAfterComplete=false).
	upd := &job.TorrentJobRecord{JobID: "tj1", InfoHash: "hash-a", Name: "n1b", TotalSize: 20, SeedingStartedAt: &started,
		SeedingStopReason: "ratio", SeedingReconcilePending: true}
	if err := repo.UpdateTorrentJob(ctx, upd); err != nil {
		t.Fatal(err)
	}
	if upd.SeedingPolicy.Mode != networkpolicy.SeedingModeNone {
		t.Errorf("UpdateTorrentJob derived mode = %q", upd.SeedingPolicy.Mode)
	}
	upd2 := &job.TorrentJobRecord{JobID: "tj1", InfoHash: "hash-a", Name: "n1c", SeedAfterComplete: true,
		SeedingPolicy: networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeRatioOrDuration, RatioLimit: &ratio, TimeLimitSeconds: &dur}}
	if err := repo.UpdateTorrentJob(ctx, upd2); err != nil {
		t.Fatal(err)
	}
	got, _ = repo.GetTorrentJob(ctx, "tj1")
	if got.Name != "n1c" || got.SeedingPolicy.RatioLimit == nil || *got.SeedingPolicy.RatioLimit != 2.5 ||
		got.SeedingPolicy.TimeLimitSeconds == nil || *got.SeedingPolicy.TimeLimitSeconds != 600 || got.SeedingStartedAt != nil {
		t.Fatalf("after update = %+v", got)
	}
	upd3 := &job.TorrentJobRecord{JobID: "tj1", InfoHash: "hash-a", SeedAfterComplete: true}
	if err := repo.UpdateTorrentJob(ctx, upd3); err != nil || upd3.SeedingPolicy.Mode != networkpolicy.SeedingModeUnlimited {
		t.Fatalf("derived unlimited: %v %q", err, upd3.SeedingPolicy.Mode)
	}

	// A second job with the same hash: GetTorrentJobByInfoHash returns the newest row.
	j2 := covJob("tj2", job.StatusCompleted, "torrent", "", covT0)
	if err := repo.CreateTorrentJobAtomic(ctx, j2, &job.TorrentJobRecord{JobID: "tj2", InfoHash: "hash-a",
		SeedingPolicy: networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}}); err != nil {
		t.Fatal(err)
	}
	if byHash, err := repo.GetTorrentJobByInfoHash(ctx, "hash-a"); err != nil || byHash == nil || byHash.JobID != "tj2" {
		t.Fatalf("GetTorrentJobByInfoHash = %+v, %v", byHash, err)
	}
	if byHash, err := repo.GetTorrentJobByInfoHash(ctx, "missing"); err != nil || byHash != nil {
		t.Fatalf("GetTorrentJobByInfoHash missing = %+v, %v", byHash, err)
	}

	// Files and selections.
	files := []job.TorrentFileRecord{{FileIndex: 0, Path: "a", Size: 1, Selected: true, Priority: "normal"},
		{FileIndex: 1, Path: "b", Size: 2, Selected: false, Priority: "low"}}
	if err := repo.SaveTorrentFiles(ctx, "tj1", files); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateTorrentFileSelections(ctx, "tj1", []job.TorrentFileRecord{{FileIndex: 0, Selected: false, Priority: "skip"},
		{FileIndex: 1, Selected: true, Priority: "high"}}); err != nil {
		t.Fatal(err)
	}
	gotFiles, err := repo.GetTorrentFiles(ctx, "tj1")
	if err != nil || len(gotFiles) != 2 || gotFiles[0].Selected || gotFiles[0].Priority != "skip" || !gotFiles[1].Selected || gotFiles[1].Priority != "high" {
		t.Fatalf("files = %+v, %v", gotFiles, err)
	}

	// FinalizeTorrent writes both the job row and torrent stop metadata.
	j1.Status = job.StatusCompleted
	j1.Progress = 100
	j1.FinalPath = "/final/tj1"
	j1.UpdatedAt = covT0.Add(2 * time.Hour)
	j1.SeedAfterComplete = false
	if err := repo.FinalizeTorrent(ctx, j1, "user"); err != nil {
		t.Fatal(err)
	}
	fj, _ := jobs.GetByID(ctx, "tj1")
	ft, _ := repo.GetTorrentJob(ctx, "tj1")
	if fj.Status != job.StatusCompleted || fj.FinalPath != "/final/tj1" || !fj.EngineCleanupPending ||
		ft.SeedingStopReason != "user" || ft.SeedingPolicy.Mode != networkpolicy.SeedingModeNone || ft.SeedingReconcilePending {
		t.Fatalf("finalized job=%+v torrent=%+v", fj, ft)
	}
	j1.SeedAfterComplete = true
	if err := repo.FinalizeTorrent(ctx, j1, "ratio"); err != nil {
		t.Fatal(err)
	}
	if ft, _ = repo.GetTorrentJob(ctx, "tj1"); ft.SeedingPolicy.Mode != networkpolicy.SeedingModeUnlimited {
		t.Fatalf("mode = %q", ft.SeedingPolicy.Mode)
	}

	if err := repo.DeleteTorrentJob(ctx, "tj1"); err != nil {
		t.Fatal(err)
	}
	if rec, _ := repo.GetTorrentJob(ctx, "tj1"); rec != nil {
		t.Error("torrent job not deleted")
	}
	if f, _ := repo.GetTorrentFiles(ctx, "tj1"); len(f) != 0 {
		t.Error("torrent files not deleted")
	}
}

func TestCov_PersistTorrentSelectionValidation(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	repo := NewSQLiteTorrentRepository(db)
	j := covJob("p1", job.StatusAwaitingSelection, "torrent", "", covT0)
	if err := repo.CreateTorrentJobAtomic(ctx, j, &job.TorrentJobRecord{JobID: "p1", InfoHash: "h"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveTorrentFiles(ctx, "p1", []job.TorrentFileRecord{{FileIndex: 0, Path: "a", Size: 5, Selected: true, Priority: "normal"}}); err != nil {
		t.Fatal(err)
	}
	before := covDump(t, db)
	ghost := covJob("ghost", job.StatusQueued, "torrent", "", covT0)
	cases := []struct {
		name string
		j    *job.Job
		sel  []job.TorrentFileRecord
		rec  *job.TorrentJobRecord
		want string
	}{
		{"missing file row", j, []job.TorrentFileRecord{{FileIndex: 7, Selected: true}}, nil, "torrent_files row missing"},
		{"missing torrent row", ghost, nil, &job.TorrentJobRecord{JobID: "ghost"}, "torrent_jobs row missing"},
		{"missing job row", ghost, nil, nil, "jobs row missing"},
	}
	for _, c := range cases {
		err := repo.PersistTorrentSelectionAndEnqueue(ctx, c.j, c.sel, c.rec, &job.QueueEntry{JobID: c.j.ID, Position: 1, Action: job.QueueActionStart, EnqueuedAt: covT0, UpdatedAt: covT0})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
	if !reflect.DeepEqual(covDump(t, db), before) {
		t.Fatal("failed selections modified the database")
	}

	ratio := 1.5
	dur := int64(60)
	started := covT0
	j.Status = job.StatusQueued
	j.TotalBytes = 5
	err := repo.PersistTorrentSelectionAndEnqueue(ctx, j, []job.TorrentFileRecord{{FileIndex: 0, Selected: false, Priority: "skip"}},
		&job.TorrentJobRecord{JobID: "p1", InfoHash: "h", SeedAfterComplete: true, SeedingStartedAt: &started,
			SeedingPolicy: networkpolicy.SeedingPolicy{RatioLimit: &ratio, TimeLimitSeconds: &dur}},
		&job.QueueEntry{JobID: "p1", Position: 3, Action: job.QueueActionStart, EnqueuedAt: covT0, UpdatedAt: covT0})
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := repo.GetTorrentJob(ctx, "p1")
	if rec.SeedingPolicy.Mode != networkpolicy.SeedingModeUnlimited || rec.SeedingStartedAt == nil {
		t.Errorf("rec = %+v", rec)
	}
	if e, _ := NewSQLiteQueueRepository(db).Get(ctx, "p1"); e == nil || e.Position != 3 {
		t.Errorf("queue entry = %+v", e)
	}
	// Without a torrent record and with SeedAfterComplete=false defaults.
	if err := repo.PersistTorrentSelectionAndEnqueue(ctx, j, nil, &job.TorrentJobRecord{JobID: "p1", InfoHash: "h"}, nil); err != nil {
		t.Fatal(err)
	}
	if rec, _ = repo.GetTorrentJob(ctx, "p1"); rec.SeedingPolicy.Mode != networkpolicy.SeedingModeNone {
		t.Errorf("mode = %q", rec.SeedingPolicy.Mode)
	}
}

func TestCov_TorrentScanHandlesLegacyTrackerJSON(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	repo := NewSQLiteTorrentRepository(db)
	if err := repo.CreateTorrentJobAtomic(ctx, covJob("lj", job.StatusQueued, "torrent", "", covT0), &job.TorrentJobRecord{JobID: "lj", InfoHash: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.conn.Exec(`UPDATE torrent_jobs SET custom_trackers_json='not json', seeding_mode='', seeding_started_at=? WHERE job_id='lj'`, covT0); err != nil {
		t.Fatal(err)
	}
	rec, err := repo.GetTorrentJob(ctx, "lj")
	if err != nil || rec.CustomTrackers != nil || rec.SeedingPolicy.Mode != networkpolicy.SeedingModeNone || rec.SeedingStartedAt == nil {
		t.Fatalf("rec = %+v, %v", rec, err)
	}
}

// ---------------------------------------------------------------------------
// trackers
// ---------------------------------------------------------------------------

func TestCov_TrackerRepository(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	repo := NewSQLiteTrackerRepository(db)

	if list, err := repo.List(ctx); err != nil || len(list) != 0 {
		t.Fatalf("empty List = %v, %v", list, err)
	}
	if s, err := repo.Get(ctx, "missing"); err != nil || s != nil {
		t.Fatalf("Get missing = %v, %v", s, err)
	}
	a := &networkpolicy.TrackerSource{ID: "a", Name: "Alpha", URL: "https://a/list", Enabled: true, RefreshIntervalSeconds: 3600, CreatedAt: covT0, UpdatedAt: covT0}
	b := &networkpolicy.TrackerSource{ID: "b", Name: "Beta", URL: "https://b/list", Enabled: false, RefreshIntervalSeconds: 60, CreatedAt: covT0, UpdatedAt: covT0}
	for _, s := range []*networkpolicy.TrackerSource{b, a} {
		if err := repo.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Create(ctx, &networkpolicy.TrackerSource{ID: "dup", Name: "Dup", URL: "https://a/list", CreatedAt: covT0, UpdatedAt: covT0}); err == nil {
		t.Error("duplicate URL should fail")
	}
	list, err := repo.List(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "a" || list[1].ID != "b" || list[0].LastCheckedAt != nil {
		t.Fatalf("List = %+v, %v", list, err)
	}

	checked := covT0.Add(time.Minute)
	a.LastCheckedAt, a.LastSuccessAt, a.ETag, a.LastModified, a.UpdatedAt = &checked, &checked, "etag", "lm", checked
	if err := repo.ReplaceEntries(ctx, a, []string{"udp://z", "udp://y"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceEntries(ctx, b, []string{"udp://y", "udp://x"}); err != nil {
		t.Fatal(err)
	}
	if e, err := repo.Entries(ctx, "a"); err != nil || !reflect.DeepEqual(e, []string{"udp://y", "udp://z"}) {
		t.Fatalf("Entries = %v, %v", e, err)
	}
	if e, err := repo.EnabledEntries(ctx); err != nil || !reflect.DeepEqual(e, []string{"udp://y", "udp://z"}) {
		t.Fatalf("EnabledEntries = %v, %v", e, err)
	}
	got, err := repo.Get(ctx, "a")
	if err != nil || got.TrackerCount != 2 || got.ETag != "etag" || got.LastSuccessAt == nil || !got.LastSuccessAt.Equal(checked) || got.LastError != "" {
		t.Fatalf("Get after replace = %+v, %v", got, err)
	}

	failedAt := covT0.Add(2 * time.Minute)
	if err := repo.RecordFailure(ctx, "a", "boom", failedAt); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.Get(ctx, "a"); got.LastError != "boom" || !got.LastCheckedAt.Equal(failedAt) || got.TrackerCount != 2 {
		t.Fatalf("after failure = %+v", got)
	}

	b.Enabled = true
	b.Name = "Beta2"
	if err := repo.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	if e, _ := repo.EnabledEntries(ctx); !reflect.DeepEqual(e, []string{"udp://x", "udp://y", "udp://z"}) {
		t.Fatalf("EnabledEntries after enabling b = %v", e)
	}
	if err := repo.Update(ctx, &networkpolicy.TrackerSource{ID: "missing", Name: "x", URL: "https://m"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Update missing err = %v", err)
	}

	if err := repo.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if e, _ := repo.Entries(ctx, "a"); len(e) != 0 {
		t.Errorf("entries remain after delete: %v", e)
	}
	if err := repo.Delete(ctx, "a"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Delete missing err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// execution repository odds and ends
// ---------------------------------------------------------------------------

func TestCov_ExecutionRepositoryEdgeCases(t *testing.T) {
	ctx := context.Background()
	db := newCovRepoDB(t)
	repo := NewSQLiteExecutionRepository(db)
	covMustCreate(t, db, covJob("e1", job.StatusDownloading, "download", "", covT0))

	if err := repo.UpdateExecution(ctx, &job.JobExecution{ID: "missing"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("UpdateExecution missing err = %v", err)
	}
	if err := repo.UpdateHTTPSegmentProgress(ctx, "e1", 9, 1, 1, false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("UpdateHTTPSegmentProgress missing err = %v", err)
	}
	if err := repo.UpdateFinalizationPhase(ctx, "missing", job.FinalizationPhaseFailed, "x"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("UpdateFinalizationPhase missing err = %v", err)
	}
	if err := repo.SaveToolRecord(ctx, &job.ToolRecord{Name: "t", Version: "1", VerificationStatus: "authenticated_release"}); err == nil {
		t.Error("authenticated_release must be refused outside the managed ledger")
	}
	// A deprecated observation does not supersede the active one.
	if err := repo.SaveToolRecord(ctx, &job.ToolRecord{Name: "t", Version: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveToolRecord(ctx, &job.ToolRecord{Name: "t", Version: "0", Status: "deprecated"}); err != nil {
		t.Fatal(err)
	}
	if active, err := repo.GetActiveTool(ctx, "t"); err != nil || active == nil || active.Version != "1" {
		t.Fatalf("GetActiveTool = %+v, %v", active, err)
	}

	// Finalization lookup by job and segment-less checkpoint.
	rec := &job.FinalizationRecord{JobID: "e1", StagingPath: "s", DestinationPath: "d", ConflictPolicy: "rename"}
	if err := repo.SaveFinalizationRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.GetFinalizationByJobID(ctx, "e1"); err != nil || got == nil || got.ID != rec.ID || got.ExecutionID != "" {
		t.Fatalf("GetFinalizationByJobID = %+v, %v", got, err)
	}
	if got, err := repo.GetFinalizationByJobID(ctx, "none"); err != nil || got != nil {
		t.Fatalf("GetFinalizationByJobID missing = %+v, %v", got, err)
	}
	if err := repo.SaveHTTPCheckpoint(ctx, &job.HTTPCheckpoint{JobID: "e1", EffectiveURL: "u"}, nil); err != nil {
		t.Fatal(err)
	}
	cp, segs, err := repo.GetHTTPCheckpoint(ctx, "e1")
	if err != nil || cp == nil || cp.CheckpointVersion != 1 || cp.ExecutionID != "" || len(segs) != 0 {
		t.Fatalf("checkpoint = %+v %v %v", cp, segs, err)
	}
	if got, err := repo.GetExecutionByID(ctx, "none"); err != nil || got != nil {
		t.Fatalf("GetExecutionByID missing = %+v, %v", got, err)
	}
}

func TestCov_ManagedLedgerValidation(t *testing.T) {
	ctx := context.Background()
	repo := NewSQLiteExecutionRepository(newCovRepoDB(t))
	good := func() *job.ManagedToolRecord {
		return &job.ManagedToolRecord{Name: "yt-dlp", SHA256: strings.Repeat("a", 64), Version: "1", FileName: strings.Repeat("a", 64) + ".exe",
			SignerFingerprint: "fp", AuthenticatedAt: covT0}
	}
	bad := []func(r *job.ManagedToolRecord){
		func(r *job.ManagedToolRecord) { r.Name = "" },
		func(r *job.ManagedToolRecord) { r.SHA256 = "short" },
		func(r *job.ManagedToolRecord) { r.AuthenticatedAt = time.Time{} },
		func(r *job.ManagedToolRecord) { r.FileName = `..\evil.exe` },
		func(r *job.ManagedToolRecord) { r.FileName = "a/b.exe" },
	}
	for i, mut := range bad {
		r := good()
		mut(r)
		if err := repo.CommitToolActivation(ctx, r, nil); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
	if err := repo.CommitToolActivation(ctx, nil, nil); err == nil {
		t.Error("nil record should fail")
	}
	same := good()
	if err := repo.CommitToolActivation(ctx, good(), same); err == nil || !strings.Contains(err.Error(), "invalid previous active") {
		t.Errorf("same-sha previous err = %v", err)
	}
	if err := repo.RestoreLastKnownGood(ctx, "", "", strings.Repeat("a", 64)); err == nil {
		t.Error("empty name should fail")
	}
	if err := repo.RestoreLastKnownGood(ctx, "yt-dlp", "", "short"); err == nil {
		t.Error("short LKG sha should fail")
	}
	if err := repo.RestoreLastKnownGood(ctx, "yt-dlp", "", strings.Repeat("b", 64)); !errors.Is(err, job.ErrManagedLedgerConflict) {
		t.Errorf("missing LKG err = %v", err)
	}
	if recs, err := repo.ListManagedTools(ctx, "none"); err != nil || len(recs) != 0 {
		t.Errorf("ListManagedTools empty = %v, %v", recs, err)
	}
	if rec, err := repo.GetManagedTool(ctx, "none", job.ManagedToolStatusActive); err != nil || rec != nil {
		t.Errorf("GetManagedTool missing = %v, %v", rec, err)
	}
}

// ---------------------------------------------------------------------------
// secrets
// ---------------------------------------------------------------------------

func TestCov_SecretRepositoryRoundTrip(t *testing.T) {
	ctx := context.Background()
	repo := NewSQLiteSecretRepository(newCovRepoDB(t))
	if v, err := repo.GetSecret(ctx, "s", "o", "f"); err != nil || v != nil {
		t.Fatalf("missing = %v, %v", v, err)
	}
	if err := repo.SetSecret(ctx, "s", "o", "f", []byte("c1")); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetSecret(ctx, "s", "o", "f", []byte("c2")); err != nil {
		t.Fatal(err)
	}
	if v, _ := repo.GetSecret(ctx, "s", "o", "f"); string(v) != "c2" {
		t.Fatalf("upsert value = %q", v)
	}
	if ok, err := repo.HasSecret(ctx, "s", "o", "f"); err != nil || !ok {
		t.Fatalf("Has = %v, %v", ok, err)
	}
	all, err := repo.GetAllSecrets(ctx)
	if err != nil || len(all) != 1 || all[0].Field != "f" || string(all[0].Ciphertext) != "c2" {
		t.Fatalf("GetAll = %+v, %v", all, err)
	}
	if err := repo.DeleteSecret(ctx, "s", "o", "f"); err != nil {
		t.Fatal(err)
	}
	if n, err := repo.CountSecrets(ctx); err != nil || n != 0 {
		t.Fatalf("Count = %d, %v", n, err)
	}
}
