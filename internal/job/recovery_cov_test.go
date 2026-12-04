package job

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
)

func lastEventFor(bus *fakeEventBus, id string) string {
	bus.mu.Lock()
	defer bus.mu.Unlock()
	for i := len(bus.events) - 1; i >= 0; i-- {
		if bus.events[i].Job.ID == id {
			return bus.events[i].Type
		}
	}
	return ""
}

func TestCov_RecoverJobScenarios(t *testing.T) {
	ctx := context.Background()
	statusOf := func(st JobStatus, extra ...func(*EngineStatus)) func(context.Context, *Job) (*EngineStatus, error) {
		return func(context.Context, *Job) (*EngineStatus, error) {
			s := &EngineStatus{Status: st, FileName: "named.bin", TotalBytes: 10, CompletedBytes: 10}
			for _, f := range extra {
				f(s)
			}
			return s, nil
		}
	}
	statusErr := func(context.Context, *Job) (*EngineStatus, error) { return nil, errors.New("aria2 unreachable") }

	cases := []struct {
		name       string
		job        Job
		record     *TorrentJobRecord
		status     func(context.Context, *Job) (*EngineStatus, error)
		wantStatus JobStatus
		wantEvent  string
		wantErrSub string
		wantIssue  RecoveryIssueKind
	}{
		{name: "torrent analyzing without record", job: Job{Type: TypeTorrent, Engine: "qbittorrent", Status: StatusAnalyzing, Source: "torrent://abc"},
			wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "record missing", wantIssue: RecoveryIssueTorrentMetadataUnrecoverable},
		{name: "torrent analyzing file missing", job: Job{Type: TypeTorrent, Engine: "qbittorrent", Status: StatusAnalyzing, Source: "x.torrent"},
			record:     &TorrentJobRecord{TorrentFilePath: filepath.Join("Z:\\definitely", "missing.torrent")},
			wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "file missing", wantIssue: RecoveryIssueTorrentMetadataUnrecoverable},
		{name: "media analyzed normalises", job: Job{Type: TypeMedia, Engine: "ytdlp", Status: StatusAnalyzing, MediaInfo: &MediaInfo{Formats: []MediaFormat{{FormatID: "1"}}}},
			wantStatus: StatusAwaitingSelection, wantEvent: EventJobUpdated},
		{name: "media awaiting without info", job: Job{Type: TypeMedia, Engine: "ytdlp", Status: StatusAwaitingSelection},
			wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "metadata was lost", wantIssue: RecoveryIssueExternalStateUnrecoverable},
		{name: "media downloading interrupted", job: Job{Type: TypeMedia, Engine: "ytdlp", Status: StatusDownloading},
			wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "interrupted", wantIssue: RecoveryIssueInterruptedMedia},
		{name: "torrent awaiting without engine id", job: Job{Type: TypeTorrent, Engine: "qbittorrent", Status: StatusAwaitingSelection},
			record: &TorrentJobRecord{}, wantStatus: StatusFailed, wantEvent: EventJobFailed, wantIssue: RecoveryIssueTorrentMetadataUnrecoverable},
		{name: "torrent awaiting engine missing", job: Job{Type: TypeTorrent, Engine: "ghost", EngineID: "h", Status: StatusAwaitingSelection},
			record: &TorrentJobRecord{}, wantStatus: StatusFailed, wantEvent: EventJobFailed, wantIssue: RecoveryIssueEngineUnavailable},
		{name: "torrent awaiting removed", job: Job{Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusAwaitingSelection},
			record: &TorrentJobRecord{}, status: statusErr, wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "removed", wantIssue: RecoveryIssueExternalStateUnrecoverable},
		{name: "active without engine id", job: Job{Type: TypeDownload, Engine: "aria2", Status: StatusDownloading},
			wantStatus: StatusFailed, wantEvent: EventJobFailed, wantIssue: RecoveryIssueExternalStateUnrecoverable},
		{name: "active engine missing", job: Job{Type: TypeDownload, Engine: "ghost", EngineID: "g", Status: StatusDownloading},
			wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "not available", wantIssue: RecoveryIssueEngineUnavailable},
		{name: "aria2 status error shows reason", job: Job{Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading},
			status: statusErr, wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "aria2 unreachable", wantIssue: RecoveryIssueExternalStateUnrecoverable},
		{name: "reattach downloading", job: Job{Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading},
			status: statusOf(StatusDownloading), wantStatus: StatusDownloading, wantEvent: EventJobUpdated},
		{name: "completed in engine", job: Job{Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading, DestinationDir: "D"},
			status: statusOf(StatusCompleted), wantStatus: StatusCompleted, wantEvent: EventJobCompleted},
		{name: "failed in engine default message", job: Job{Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading},
			status: statusOf(StatusFailed), wantStatus: StatusFailed, wantEvent: EventJobFailed, wantErrSub: "failed during recovery"},
		{name: "cancelled in engine", job: Job{Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading},
			status: statusOf(StatusCancelled), wantStatus: StatusCancelled, wantEvent: EventJobCancelled},
		{name: "unknown engine status", job: Job{Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading},
			status: statusOf("bogus"), wantStatus: StatusFailed, wantEvent: EventJobFailed, wantIssue: RecoveryIssueExternalStateUnrecoverable},
	}

	for _, c := range cases {
		for _, failUpdate := range []bool{true, false} {
			c, failUpdate := c, failUpdate
			name := c.name
			if failUpdate {
				name += "/update fails"
			}
			t.Run(name, func(t *testing.T) {
				m, eng, bus, cleanup, _ := setupManagerTest(t)
				defer cleanup()
				repo := m.repo.(*fakeJobRepository)
				tr := m.torrentRepo.(*fakeTorrentRepository)
				eng.statusFunc = c.status
				j := c.job
				j.ID = "r"
				_ = repo.Create(ctx, &j)
				if c.record != nil {
					rec := *c.record
					rec.JobID = "r"
					tr.torrentJobs["r"] = &rec
				}
				if failUpdate {
					repo.updateErr = errors.New("db locked")
				}
				var summary RecoverySummary
				work := j
				m.recoverJob(ctx, &work, &summary)
				if failUpdate {
					if ev := lastEventFor(bus, "r"); ev != "" {
						t.Fatalf("no event expected when persistence fails, got %s", ev)
					}
					stored, _ := repo.GetByID(ctx, "r")
					if stored.Status != c.job.Status {
						t.Fatalf("stored status must be unchanged, got %s", stored.Status)
					}
					return
				}
				stored, _ := repo.GetByID(ctx, "r")
				if stored.Status != c.wantStatus {
					t.Fatalf("status = %s, want %s (err=%q)", stored.Status, c.wantStatus, stored.Error)
				}
				if ev := lastEventFor(bus, "r"); ev != c.wantEvent {
					t.Fatalf("event = %s, want %s", ev, c.wantEvent)
				}
				if c.wantErrSub != "" && !strings.Contains(stored.Error, c.wantErrSub) {
					t.Fatalf("error %q lacks %q", stored.Error, c.wantErrSub)
				}
				if c.wantIssue != "" && (len(summary.Issues) != 1 || summary.Issues[0].Kind != c.wantIssue) {
					t.Fatalf("issues = %+v, want %s", summary.Issues, c.wantIssue)
				}
				if c.name == "completed in engine" && stored.FinalPath != filepath.Join("D", "named.bin") {
					t.Fatalf("final path = %q", stored.FinalPath)
				}
				if c.name == "reattach downloading" {
					if _, ok := m.GetActiveJobs()["r"]; !ok || summary.ReattachedTransfers != 1 || stored.Name != "named.bin" {
						t.Fatal("reattached job must be active and counted")
					}
				}
			})
		}
	}
}

func TestCov_RecoverJobPausedInEngineAndSummaryNil(t *testing.T) {
	ctx := context.Background()
	m, eng, bus, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	eng.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
		return &EngineStatus{Status: StatusPaused, FileName: "p.bin", CompletedBytes: 5}, nil
	}
	j := &Job{ID: "p", Engine: "aria2", EngineID: "g", Status: StatusDownloading}
	_ = repo.Create(ctx, j)
	m.recoverJob(ctx, j, nil)
	stored, _ := repo.GetByID(ctx, "p")
	if stored.Status != StatusPaused || stored.Name != "p.bin" || stored.CompletedBytes != 5 || lastEventFor(bus, "p") != EventJobUpdated {
		t.Fatalf("paused-in-engine not recovered: %+v", stored)
	}
	// A media job in analyzing without metadata is queued for bounded re-analysis.
	mj := &Job{ID: "ma", Type: TypeMedia, Engine: "ytdlp", Status: StatusAnalyzing}
	_ = repo.Create(ctx, mj)
	var summary RecoverySummary
	m.recoverJob(ctx, mj, &summary)
	if summary.RestartedMetadataAcquisitions != 1 || lastEventFor(bus, "ma") != EventJobUpdated {
		t.Fatalf("analysis resumption not recorded: %+v", summary)
	}
}

func TestCov_RecoverTorrentSeedingPolicyApplyFailureMarksPending(t *testing.T) {
	ctx := context.Background()
	m, _, torrentRepo, _, engine, j := setupSeedingPolicyJob(t, StatusDownloading)
	engine.applyFailure = 1
	m.recoverJob(ctx, j, &RecoverySummary{})
	rec, _ := torrentRepo.GetTorrentJob(ctx, j.ID)
	if rec == nil || !rec.SeedingReconcilePending {
		t.Fatalf("failed policy application must mark reconcile pending: %+v", rec)
	}
	if len(engine.applied) != 1 || engine.applied[0].Mode != networkpolicy.SeedingModeUnlimited {
		t.Fatalf("policy must be applied once: %+v", engine.applied)
	}
}

func TestCov_RecoverListAndHydrateFailures(t *testing.T) {
	ctx := context.Background()
	m, _, bus, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	repo.listRecoverableErr = errors.New("db")
	m.Recover(ctx)
	if s := m.GetRecoverySummary(); len(s.Issues) != 0 {
		t.Fatalf("no issues expected on list error: %+v", s)
	}
	repo.listRecoverableErr = nil

	// A torrent job whose record is missing fails hydration.
	_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusDownloading})
	m.Recover(ctx)
	stored, _ := repo.GetByID(ctx, "t")
	if stored.Status != StatusFailed || lastEventFor(bus, "t") != EventJobFailed {
		t.Fatalf("hydration failure must fail the job, got %s", stored.Status)
	}
	if s := m.GetRecoverySummary(); len(s.Issues) != 1 || s.Issues[0].Kind != RecoveryIssueTorrentMetadataUnrecoverable {
		t.Fatalf("summary issue missing: %+v", s)
	}

	// Same with persistence failure: no event.
	_ = repo.Create(ctx, &Job{ID: "t2", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h2", Status: StatusDownloading})
	repo.updateErr = errors.New("db")
	m.Recover(ctx)
	if lastEventFor(bus, "t2") != "" {
		t.Fatal("no event expected when failure cannot be persisted")
	}
}
