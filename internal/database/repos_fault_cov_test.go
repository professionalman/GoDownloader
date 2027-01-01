package database

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// covRepoFaultCase describes one repository operation to run under fault injection.
type covRepoFaultCase struct {
	name string
	seed func(t *testing.T, db *DB)
	run  func(ctx context.Context, db *DB) error
	// atomic: after any injected fault the database must be exactly as before the call.
	atomic bool
	// survives: a statement after the work is done, whose failure does not make the operation fail.
	survives string
}

func covSurfaced(err error) bool {
	return err != nil && (errors.Is(err, errCovInjected) || strings.Contains(err.Error(), errCovInjected.Error()))
}

func runRepoFaultCase(t *testing.T, c covRepoFaultCase) int {
	t.Helper()
	ctx := context.Background()
	for k := 1; k <= 100; k++ {
		db := newCovMemDB(t, nil)
		if err := db.migrate(); err != nil {
			t.Fatal(err)
		}
		if c.seed != nil {
			c.seed(t, db)
		}
		var before map[string][]string
		if c.atomic {
			before = covDump(t, db)
		}
		covFaults.arm(k)
		err := c.run(ctx, db)
		fired, q := covFaults.disarm()
		if !fired {
			db.conn.Close()
			if err != nil {
				t.Fatalf("unfaulted run failed: %v", err)
			}
			if k == 1 {
				t.Fatal("operation performed no driver calls")
			}
			return k - 1
		}
		if c.survives != "" && strings.Contains(q, c.survives) {
			if err != nil {
				t.Errorf("fault at op %d (%s) made the operation fail: %v", k, shortSQL(q), err)
			}
			db.conn.Close()
			continue
		}
		if !covSurfaced(err) {
			t.Errorf("fault at op %d (%s) not surfaced: err=%v", k, shortSQL(q), err)
		}
		if c.atomic && !reflect.DeepEqual(covDump(t, db), before) {
			t.Errorf("fault at op %d (%s) left a partial write", k, shortSQL(q))
		}
		db.conn.Close()
	}
	t.Fatal("fault sweep did not terminate")
	return 0
}

// --- seeds ---------------------------------------------------------------------------------------------------

func covSeedJobs(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	a := covJob("a", job.StatusQueued, "download", job.JobPriorityNormal, covT0)
	b := covJob("b", job.StatusAnalyzing, "media", job.JobPriorityNormal, covT0.Add(time.Second))
	c := covJob("c", job.StatusAwaitingSelection, "media", job.JobPriorityHigh, covT0.Add(2*time.Second))
	d := covJob("d", job.StatusCompleted, "torrent", job.JobPriorityLow, covT0.Add(3*time.Second))
	d.EngineCleanupPending = true
	d.MediaInfo = &job.MediaInfo{Title: "x"}
	covMustCreate(t, db, a, b, c, d)
	q := NewSQLiteQueueRepository(db)
	for i, id := range []string{"a", "c"} {
		if err := q.Enqueue(ctx, &job.QueueEntry{JobID: id, Position: int64(i + 1), Action: job.QueueActionStart, EnqueuedAt: covT0, UpdatedAt: covT0}); err != nil {
			t.Fatal(err)
		}
	}
	tr := NewSQLiteTorrentRepository(db)
	if err := tr.CreateTorrentJob(ctx, &job.TorrentJobRecord{JobID: "d", InfoHash: "hash-d", Name: "d"}); err != nil {
		t.Fatal(err)
	}
	if err := tr.SaveTorrentFiles(ctx, "d", []job.TorrentFileRecord{{FileIndex: 0, Path: "f0", Size: 1, Selected: true, Priority: "normal"},
		{FileIndex: 1, Path: "f1", Size: 2, Selected: true, Priority: "normal"}}); err != nil {
		t.Fatal(err)
	}
	ex := NewSQLiteExecutionRepository(db)
	if err := ex.CreateExecution(ctx, &job.JobExecution{ID: "x1", JobID: "a", EngineFamily: job.EngineFamilyAria2}); err != nil {
		t.Fatal(err)
	}
	if err := ex.SaveHTTPCheckpoint(ctx, &job.HTTPCheckpoint{JobID: "a", ExecutionID: "x1", EffectiveURL: "u"},
		[]job.HTTPCheckpointSegment{{SegmentIndex: 0, EndOffset: 10}, {SegmentIndex: 1, StartOffset: 10, EndOffset: 20}}); err != nil {
		t.Fatal(err)
	}
	if err := ex.SaveFinalizationRecord(ctx, &job.FinalizationRecord{ID: "f1", JobID: "a", ExecutionID: "x1", StagingPath: "s", DestinationPath: "d"}); err != nil {
		t.Fatal(err)
	}
	if err := ex.SaveToolRecord(ctx, &job.ToolRecord{Name: "aria2", Version: "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.AdvanceEventCursor(ctx, "jobs"); err != nil {
		t.Fatal(err)
	}
	sec := NewSQLiteSecretRepository(db)
	if err := sec.SetSecret(ctx, "job", "a", "proxy_password", []byte("c")); err != nil {
		t.Fatal(err)
	}
	if err := NewSQLiteSettingsRepository(db).Set(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	trk := NewSQLiteTrackerRepository(db)
	src := &networkpolicy.TrackerSource{ID: "s1", Name: "S", URL: "https://s/list", Enabled: true, RefreshIntervalSeconds: 60, CreatedAt: covT0, UpdatedAt: covT0}
	if err := trk.Create(ctx, src); err != nil {
		t.Fatal(err)
	}
	if err := trk.ReplaceEntries(ctx, src, []string{"udp://1", "udp://2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.conn.Exec(`INSERT INTO categories (id, name, directory, created_at, updated_at) VALUES ('cat','Cat','d',?,?)`, covT0, covT0); err != nil {
		t.Fatal(err)
	}
}

func covSeedLedger(t *testing.T, db *DB) {
	t.Helper()
	covSeedJobs(t, db)
	ex := NewSQLiteExecutionRepository(db)
	first := &job.ManagedToolRecord{Name: "yt-dlp", SHA256: strings.Repeat("1", 64), Version: "1", FileName: strings.Repeat("1", 64) + ".exe",
		SignerFingerprint: "fp", AuthenticatedAt: covT0}
	second := &job.ManagedToolRecord{Name: "yt-dlp", SHA256: strings.Repeat("2", 64), Version: "2", FileName: strings.Repeat("2", 64) + ".exe",
		SignerFingerprint: "fp", AuthenticatedAt: covT0}
	if err := ex.CommitToolActivation(context.Background(), first, nil); err != nil {
		t.Fatal(err)
	}
	if err := ex.CommitToolActivation(context.Background(), second, first); err != nil {
		t.Fatal(err)
	}
}

func covManaged(c string) *job.ManagedToolRecord {
	return &job.ManagedToolRecord{Name: "yt-dlp", SHA256: strings.Repeat(c, 64), Version: c, FileName: strings.Repeat(c, 64) + ".exe",
		SignerFingerprint: "fp", AuthenticatedAt: covT0}
}

func TestCov_RepositoryFaultInjection(t *testing.T) {
	info := &job.MediaInfo{Title: "picked"}
	qe := func(id string) *job.QueueEntry {
		return &job.QueueEntry{JobID: id, Position: 5, Action: job.QueueActionStart, EnqueuedAt: covT0, UpdatedAt: covT0}
	}
	jobs := func(db *DB) *SQLiteJobRepository { return NewSQLiteJobRepository(db) }
	queue := func(db *DB) *SQLiteQueueRepository { return NewSQLiteQueueRepository(db) }
	tor := func(db *DB) *SQLiteTorrentRepository { return NewSQLiteTorrentRepository(db) }
	exe := func(db *DB) *SQLiteExecutionRepository { return NewSQLiteExecutionRepository(db) }
	trk := func(db *DB) *SQLiteTrackerRepository { return NewSQLiteTrackerRepository(db) }
	sec := func(db *DB) *SQLiteSecretRepository { return NewSQLiteSecretRepository(db) }
	src := func() *networkpolicy.TrackerSource {
		return &networkpolicy.TrackerSource{ID: "s1", Name: "S2", URL: "https://s/list", Enabled: true, RefreshIntervalSeconds: 60, CreatedAt: covT0, UpdatedAt: covT0}
	}
	discard := func(_ any, err error) error { return err }
	discard3 := func(_, _ any, err error) error { return err }

	cases := []covRepoFaultCase{
		// jobs
		{name: "job Create", run: func(ctx context.Context, db *DB) error {
			return jobs(db).Create(ctx, covJob("n", job.StatusQueued, "download", "", covT0))
		}},
		{name: "job Update", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return jobs(db).Update(ctx, covJob("a", job.StatusPaused, "download", "", covT0))
		}},
		{name: "job UpdateIfStatus", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).UpdateIfStatus(ctx, covJob("a", job.StatusPaused, "download", "", covT0), job.StatusQueued))
		}},
		{name: "job UpdateJobPriorityAndQueuePosition", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return jobs(db).UpdateJobPriorityAndQueuePosition(ctx, "a", job.JobPriorityHigh, 7)
		}},
		{name: "job CompleteMediaAnalysis title", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).CompleteMediaAnalysis(ctx, "b", "T", info))
		}},
		{name: "job CompleteMediaAnalysis", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).CompleteMediaAnalysis(ctx, "b", "", info))
		}},
		{name: "job SelectMediaFormat", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).SelectMediaFormat(ctx, "c", info, qe("c")))
		}},
		{name: "job CancelAwaitingSelection", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).CancelAwaitingSelection(ctx, "c"))
		}},
		{name: "job FailMediaAnalysis", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).FailMediaAnalysis(ctx, "b", "why"))
		}},
		{name: "job GetByID", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(jobs(db).GetByID(ctx, "d")) }},
		{name: "job List", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(jobs(db).List(ctx)) }},
		{name: "job ListRecoverable", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(jobs(db).ListRecoverable(ctx)) }},
		{name: "job CountDownloading", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(jobs(db).CountDownloading(ctx)) }},
		{name: "job CountByStatus", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).CountByStatus(ctx, job.StatusQueued))
		}},
		{name: "job ListPendingEngineCleanups", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(jobs(db).ListPendingEngineCleanups(ctx))
		}},
		{name: "job DeleteJobCascade", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return jobs(db).DeleteJobCascade(ctx, "a")
		}},
		// queue
		{name: "queue Enqueue", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return queue(db).Enqueue(ctx, qe("b")) }},
		{name: "queue Get", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(queue(db).Get(ctx, "a")) }},
		{name: "queue Delete", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return queue(db).Delete(ctx, "a") }},
		{name: "queue NextPosition", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(queue(db).NextPosition(ctx, job.JobPriorityNormal))
		}},
		{name: "queue NextRunnable", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(queue(db).NextRunnable(ctx, covT0.Add(time.Hour)))
		}},
		{name: "queue List", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(queue(db).List(ctx)) }},
		{name: "queue Reorder", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return queue(db).Reorder(ctx, job.JobPriorityNormal, []string{"c", "a"})
		}},
		// torrents
		{name: "torrent CreateTorrentJob", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return tor(db).CreateTorrentJob(ctx, &job.TorrentJobRecord{JobID: "a", InfoHash: "h"})
		}},
		{name: "torrent CreateTorrentJobAtomic", atomic: true, run: func(ctx context.Context, db *DB) error {
			return tor(db).CreateTorrentJobAtomic(ctx, covJob("t", job.StatusQueued, "torrent", "", covT0), &job.TorrentJobRecord{JobID: "t", InfoHash: "h"})
		}},
		{name: "torrent GetTorrentJob", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(tor(db).GetTorrentJob(ctx, "d")) }},
		{name: "torrent UpdateTorrentJob", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return tor(db).UpdateTorrentJob(ctx, &job.TorrentJobRecord{JobID: "d", InfoHash: "h2"})
		}},
		{name: "torrent DeleteTorrentJob", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return tor(db).DeleteTorrentJob(ctx, "d") }},
		{name: "torrent GetTorrentJobByInfoHash", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(tor(db).GetTorrentJobByInfoHash(ctx, "hash-d"))
		}},
		{name: "torrent GetActiveTorrentJobByInfoHash", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(tor(db).GetActiveTorrentJobByInfoHash(ctx, "hash-d"))
		}},
		{name: "torrent FinalizeTorrent", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return tor(db).FinalizeTorrent(ctx, covJob("d", job.StatusCompleted, "torrent", "", covT0), "done")
		}},
		{name: "torrent SaveTorrentFiles", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return tor(db).SaveTorrentFiles(ctx, "d", []job.TorrentFileRecord{{FileIndex: 0, Path: "x"}, {FileIndex: 1, Path: "y"}})
		}},
		{name: "torrent GetTorrentFiles", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(tor(db).GetTorrentFiles(ctx, "d")) }},
		{name: "torrent UpdateTorrentFileSelections", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return tor(db).UpdateTorrentFileSelections(ctx, "d", []job.TorrentFileRecord{{FileIndex: 0}, {FileIndex: 1}})
		}},
		{name: "torrent PersistTorrentSelectionAndEnqueue", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return tor(db).PersistTorrentSelectionAndEnqueue(ctx, covJob("d", job.StatusQueued, "torrent", "", covT0),
				[]job.TorrentFileRecord{{FileIndex: 0, Selected: false, Priority: "skip"}},
				&job.TorrentJobRecord{JobID: "d", InfoHash: "hash-d"}, qe("d"))
		}},
		// trackers
		{name: "tracker List", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(trk(db).List(ctx)) }},
		{name: "tracker Get", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(trk(db).Get(ctx, "s1")) }},
		{name: "tracker Create", run: func(ctx context.Context, db *DB) error { return trk(db).Create(ctx, src()) }},
		{name: "tracker Update", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return trk(db).Update(ctx, src()) }},
		{name: "tracker Delete", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error { return trk(db).Delete(ctx, "s1") }},
		{name: "tracker Entries", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(trk(db).Entries(ctx, "s1")) }},
		{name: "tracker EnabledEntries", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(trk(db).EnabledEntries(ctx)) }},
		{name: "tracker ReplaceEntries", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return trk(db).ReplaceEntries(ctx, src(), []string{"udp://3", "udp://4"})
		}},
		{name: "tracker RecordFailure", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return trk(db).RecordFailure(ctx, "s1", "x", covT0)
		}},
		// settings / secrets
		{name: "settings Get", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(NewSQLiteSettingsRepository(db).Get(ctx, "k")) }},
		{name: "settings Set", run: func(ctx context.Context, db *DB) error { return NewSQLiteSettingsRepository(db).Set(ctx, "k", "v") }},
		{name: "secret Get", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(sec(db).GetSecret(ctx, "job", "a", "proxy_password"))
		}},
		{name: "secret Set", run: func(ctx context.Context, db *DB) error { return sec(db).SetSecret(ctx, "s", "o", "f", []byte("x")) }},
		{name: "secret Delete", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return sec(db).DeleteSecret(ctx, "job", "a", "proxy_password")
		}},
		{name: "secret Has", run: func(ctx context.Context, db *DB) error { return discard(sec(db).HasSecret(ctx, "s", "o", "f")) }},
		{name: "secret Count", run: func(ctx context.Context, db *DB) error { return discard(sec(db).CountSecrets(ctx)) }},
		{name: "secret GetAll", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(sec(db).GetAllSecrets(ctx)) }},
		// executions
		{name: "exec CreateExecution", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return exe(db).CreateExecution(ctx, &job.JobExecution{JobID: "a", EngineFamily: job.EngineFamilyAria2})
		}},
		{name: "exec UpdateExecution", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return exe(db).UpdateExecution(ctx, &job.JobExecution{ID: "x1", Status: job.ExecutionStatusCompleted})
		}},
		{name: "exec GetLatestExecution", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).GetLatestExecution(ctx, "a")) }},
		{name: "exec GetExecutionByID", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).GetExecutionByID(ctx, "x1")) }},
		{name: "exec ListExecutions", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).ListExecutions(ctx, "a")) }},
		{name: "exec SaveHTTPCheckpoint", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return exe(db).SaveHTTPCheckpoint(ctx, &job.HTTPCheckpoint{JobID: "a", EffectiveURL: "u2"},
				[]job.HTTPCheckpointSegment{{SegmentIndex: 0, EndOffset: 5}, {SegmentIndex: 1, StartOffset: 5, EndOffset: 9}})
		}},
		{name: "exec GetHTTPCheckpoint", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard3(exe(db).GetHTTPCheckpoint(ctx, "a")) }},
		{name: "exec UpdateHTTPSegmentProgress", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return exe(db).UpdateHTTPSegmentProgress(ctx, "a", 1, 15, 5, false)
		}},
		{name: "exec SaveFinalizationRecord", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return exe(db).SaveFinalizationRecord(ctx, &job.FinalizationRecord{JobID: "a", StagingPath: "s", DestinationPath: "d"})
		}},
		{name: "exec UpdateFinalizationPhase", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return exe(db).UpdateFinalizationPhase(ctx, "f1", job.FinalizationPhaseComplete, "")
		}},
		{name: "exec GetPendingFinalizations", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).GetPendingFinalizations(ctx)) }},
		{name: "exec GetFinalizationByJobID", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error {
			return discard(exe(db).GetFinalizationByJobID(ctx, "a"))
		}},
		{name: "exec SaveToolRecord", seed: covSeedJobs, atomic: true, run: func(ctx context.Context, db *DB) error {
			return exe(db).SaveToolRecord(ctx, &job.ToolRecord{Name: "aria2", Version: "2"})
		}},
		{name: "exec GetActiveTool", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).GetActiveTool(ctx, "aria2")) }},
		{name: "exec ListToolRecords", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).ListToolRecords(ctx, "aria2")) }},
		{name: "exec GetEventCursor", seed: covSeedJobs, run: func(ctx context.Context, db *DB) error { return discard(exe(db).GetEventCursor(ctx, "jobs")) }},
		{name: "exec AdvanceEventCursor existing", seed: covSeedJobs, atomic: true, survives: "PRAGMA busy_timeout = 20000", run: func(ctx context.Context, db *DB) error {
			return discard(exe(db).AdvanceEventCursor(ctx, "jobs"))
		}},
		{name: "exec AdvanceEventCursor new", atomic: true, survives: "PRAGMA busy_timeout = 20000", run: func(ctx context.Context, db *DB) error {
			return discard(exe(db).AdvanceEventCursor(ctx, "fresh"))
		}},
		// managed ledger
		{name: "ledger GetManagedTool", seed: covSeedLedger, run: func(ctx context.Context, db *DB) error {
			return discard(exe(db).GetManagedTool(ctx, "yt-dlp", job.ManagedToolStatusActive))
		}},
		{name: "ledger ListManagedTools", seed: covSeedLedger, run: func(ctx context.Context, db *DB) error {
			return discard(exe(db).ListManagedTools(ctx, "yt-dlp"))
		}},
		{name: "ledger CommitToolActivation", seed: covSeedLedger, atomic: true, run: func(ctx context.Context, db *DB) error {
			return exe(db).CommitToolActivation(ctx, covManaged("3"), covManaged("2"))
		}},
		{name: "ledger RestoreLastKnownGood", seed: covSeedLedger, atomic: true, run: func(ctx context.Context, db *DB) error {
			return exe(db).RestoreLastKnownGood(ctx, "yt-dlp", strings.Repeat("2", 64), strings.Repeat("1", 64))
		}},
		// DB helpers
		{name: "db Transaction", atomic: true, run: func(ctx context.Context, db *DB) error {
			return db.Transaction(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO app_settings (key, value, updated_at) VALUES ('t', 'v', ?)`, covT0)
				return err
			})
		}},
		{name: "db legacy CreateJob", run: func(_ context.Context, db *DB) error {
			return db.CreateJob(covJob("l", job.StatusQueued, "download", "", covT0))
		}},
		{name: "db legacy GetAllJobs", seed: covSeedJobs, run: func(_ context.Context, db *DB) error { return discard(db.GetAllJobs()) }},
	}

	total := 0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			total += runRepoFaultCase(t, c)
		})
	}
	t.Logf("%d fault points across %d operations", total, len(cases))
}
