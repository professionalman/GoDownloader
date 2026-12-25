package job

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
)

type uje struct {
	m     *Manager
	repo  *fakeJobRepository
	bus   *fakeEventBus
	sched *Scheduler
	st    *covStorage
}

func newUJE(t *testing.T) *uje {
	t.Helper()
	m, _, bus, cleanup, _ := setupManagerTest(t)
	t.Cleanup(cleanup)
	repo := m.repo.(*fakeJobRepository)
	sched := NewScheduler(repo, &fakeQueueRepo{}, func(context.Context) int { return 1 }, nil)
	m.SetScheduler(sched)
	st := &covStorage{cleanupErr: errors.New("locked")}
	m.SetStorageService(st)
	return &uje{m: m, repo: repo, bus: bus, sched: sched, st: st}
}

func (u *uje) put(j *Job) *Job {
	_ = u.repo.Create(context.Background(), j)
	u.m.addActive(j)
	cp := *j
	return &cp
}

func (u *uje) stored(id string) *Job {
	j, _ := u.repo.GetByID(context.Background(), id)
	return j
}

func (u *uje) active(id string) bool {
	_, ok := u.m.GetActiveJobs()[id]
	return ok
}

func TestCov_UpdateJobFromEngineTerminalBranches(t *testing.T) {
	ctx := context.Background()
	u := newUJE(t)
	u.m.UpdateJobFromEngine(ctx, nil, &EngineStatus{}, true)
	u.m.UpdateJobFromEngine(ctx, &Job{ID: "x"}, nil, true) // no-ops

	work := t.TempDir()
	outside := filepath.Join(t.TempDir(), "o.mp4")
	cases := []struct {
		name      string
		job       Job
		status    EngineStatus
		want      JobStatus
		wantEvent string
		errSub    string
	}{
		{"media output outside workdir", Job{Type: TypeMedia, WorkDir: work}, EngineStatus{Status: StatusCompleted, OutputPath: outside}, StatusFailed, EventJobFailed, "outside work directory"},
		{"media output missing", Job{Type: TypeMedia, WorkDir: work}, EngineStatus{Status: StatusCompleted, OutputPath: filepath.Join(work, "missing.mp4")}, StatusFailed, EventJobFailed, "does not exist"},
		{"staged direct bad output", Job{Type: TypeDownload, WorkDir: work}, EngineStatus{Status: StatusCompleted}, StatusFailed, EventJobFailed, "cannot be finalized"},
		{"media failed", Job{Type: TypeMedia, WorkDir: work}, EngineStatus{Status: StatusFailed, Error: "boom"}, StatusFailed, EventJobFailed, "boom"},
		{"media cancelled", Job{Type: TypeMedia, WorkDir: work}, EngineStatus{Status: StatusCancelled}, StatusCancelled, EventJobCancelled, ""},
		{"paused", Job{Type: TypeDownload}, EngineStatus{Status: StatusPaused}, StatusPaused, EventJobUpdated, ""},
	}
	for _, c := range cases {
		for _, fail := range []bool{true, false} {
			c, fail := c, fail
			t.Run(c.name, func(t *testing.T) {
				u := newUJE(t)
				j := c.job
				j.ID, j.Engine, j.EngineID, j.Status = "j", "aria2", "g", StatusDownloading
				snap := u.put(&j)
				if fail {
					u.repo.updateErr = errors.New("db")
				}
				st := c.status
				u.m.UpdateJobFromEngine(ctx, snap, &st, true)
				if fail {
					if countEvents(u.bus, c.wantEvent, "j") != 0 || !u.active("j") {
						t.Fatal("persist failure must not publish or deactivate")
					}
					return
				}
				got := u.stored("j")
				if got.Status != c.want || countEvents(u.bus, c.wantEvent, "j") != 1 || u.active("j") {
					t.Fatalf("status=%s events=%d active=%v", got.Status, countEvents(u.bus, c.wantEvent, "j"), u.active("j"))
				}
				if c.errSub != "" && !strings.Contains(got.Error, c.errSub) {
					t.Fatalf("error %q lacks %q", got.Error, c.errSub)
				}
				if len(u.sched.kickCh) != 1 {
					t.Fatal("terminal transitions must kick the scheduler")
				}
				if c.job.Type == TypeMedia && (c.status.Status == StatusFailed || c.status.Status == StatusCancelled) && len(u.st.cleaned) == 0 {
					t.Fatal("media work dir cleanup must be attempted")
				}
			})
		}
	}
}

func TestCov_UpdateJobFromEngineCompletionAndProgress(t *testing.T) {
	ctx := context.Background()

	t.Run("download completion derives final path and size", func(t *testing.T) {
		u := newUJE(t)
		dest := t.TempDir()
		writeFile(t, filepath.Join(dest, "f.bin"), "12345")
		snap := u.put(&Job{ID: "j", Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading, DestinationDir: dest})
		u.m.UpdateJobFromEngine(ctx, snap, &EngineStatus{Status: StatusCompleted, FileName: "f.bin"}, true)
		got := u.stored("j")
		if got.Status != StatusCompleted || got.FinalPath != filepath.Join(dest, "f.bin") || got.TotalBytes != 5 || got.Progress != 100 {
			t.Fatalf("unexpected completion %+v", got)
		}
	})

	t.Run("media completion success cleans work dir", func(t *testing.T) {
		u := newUJE(t)
		u.st.cleanupErr = errors.New("locked")
		work, dest := t.TempDir(), t.TempDir()
		out := writeFile(t, filepath.Join(work, "v.mp4"), "video")
		snap := u.put(&Job{ID: "j", Type: TypeMedia, Engine: "ytdlp", EngineID: "g", Status: StatusProcessing, WorkDir: work, DestinationDir: dest})
		u.m.UpdateJobFromEngine(ctx, snap, &EngineStatus{Status: StatusCompleted, OutputPath: out}, true)
		got := u.stored("j")
		if got.Status != StatusCompleted || got.FinalPath != filepath.Join(dest, "v.mp4") {
			t.Fatalf("media completion: %+v", got)
		}
	})

	t.Run("non-staged progress records output path", func(t *testing.T) {
		u := newUJE(t)
		snap := u.put(&Job{ID: "j", Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading})
		u.m.UpdateJobFromEngine(ctx, snap, &EngineStatus{Status: StatusDownloading, OutputPath: filepath.Join("D", "x.iso"), Progress: 10}, false)
		active := u.m.GetActiveJobs()["j"]
		if active == nil || active.Name != "x.iso" || active.FinalPath != filepath.Join("D", "x.iso") || active.Progress != 10 {
			t.Fatalf("progress not applied to the active entry: %+v", active)
		}
		u.bus.mu.Lock()
		n := len(u.bus.events)
		u.bus.mu.Unlock()
		if n != 1 {
			t.Fatalf("unpersisted progress publishes one ephemeral tick, got %d", n)
		}
	})

	t.Run("processing persist failure", func(t *testing.T) {
		u := newUJE(t)
		snap := u.put(&Job{ID: "j", Type: TypeMedia, Engine: "ytdlp", EngineID: "g", Status: StatusDownloading})
		u.repo.updateErr = errors.New("db")
		u.m.UpdateJobFromEngine(ctx, snap, &EngineStatus{Status: StatusProcessing}, true)
		if countEvents(u.bus, EventJobUpdated, "j") != 0 {
			t.Fatal("no event on persist failure")
		}
	})

	t.Run("seeding persist failure", func(t *testing.T) {
		m, repo, _, bus, _, j := setupSeedingPolicyJob(t, StatusSeeding)
		m.addActive(j)
		snap := *j
		repo.updateErr = errors.New("db")
		m.UpdateJobFromEngine(ctx, &snap, &EngineStatus{Status: StatusSeeding}, true)
		if countEvents(bus, EventJobUpdated, j.ID) != 0 {
			t.Fatal("no event on persist failure")
		}
		repo.updateErr = nil
		m.UpdateJobFromEngine(ctx, &snap, &EngineStatus{Status: StatusSeeding}, false)
		if countEvents(bus, EventJobUpdated, j.ID) != 1 {
			t.Fatal("unpersisted seeding tick publishes a progress update")
		}
	})
}

func TestCov_DispatchQueuedJobEarlyFailures(t *testing.T) {
	ctx := context.Background()
	m, eng, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	q := newListQueue()
	m.SetQueueRepository(q)

	if err := m.dispatchQueuedJob(ctx, nil); err == nil {
		t.Fatal("nil queued job must fail")
	}
	q.entries["gone"] = &QueueEntry{JobID: "gone"}
	if err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: "gone"}); err == nil || len(q.entries) != 0 {
		t.Fatalf("missing job must fail and drop its queue entry: %v", err)
	}

	// A resume dispatch whose engine resume fails returns the engine error.
	_ = repo.Create(ctx, &Job{ID: "r", Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusQueued})
	eng.resumeFunc = func(context.Context, *Job) error { return errors.New("rpc gone") }
	if err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: "r", Action: QueueActionResume}); err == nil || !strings.Contains(err.Error(), "rpc gone") {
		t.Fatalf("resume error must surface, got %v", err)
	}

	// Network preparation failure (Settings changed to a proxy the engine cannot use) aborts a start before the engine
	// starts.
	m.SetSettingsService(newSettingsSvc(t, 0))
	started := 0
	eng.startFunc = func(context.Context, *Job, string) (string, error) { started++; return "g", nil }
	_ = repo.Create(ctx, &Job{ID: "s", Type: TypeDownload, Engine: "aria2", Status: StatusQueued,
		NetworkPolicy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: "p", Port: 1}}})
	m.engines.(*fakeEngineRegistry).engines["aria2"] = &limitEngine{fakeEngine: eng, caps: networkpolicy.EngineCapabilities{ProxyProtocols: []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP}}}
	err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: "s", Action: QueueActionStart})
	requireAppCode(t, err, ErrInvalidProxyConfiguration)
	if started != 0 {
		t.Fatal("engine must not start when network preparation fails")
	}

	// Per-job limit application failure after start is returned.
	limits := &limitEngine{fakeEngine: eng, caps: networkpolicy.EngineCapabilities{PerJobDownloadLimit: true}, downErr: errors.New("rpc")}
	m.engines.(*fakeEngineRegistry).engines["aria2"] = limits
	_ = repo.Create(ctx, &Job{ID: "l", Type: TypeDownload, Engine: "aria2", Status: StatusQueued})
	if err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: "l", Action: QueueActionStart}); err == nil || !strings.Contains(err.Error(), "rpc") {
		t.Fatalf("limit failure must surface, got %v", err)
	}
}

func TestCov_DispatchQueuedTorrentBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("repair total bytes persist failure", func(t *testing.T) {
		m, repo, _, _, _, j := setupSeedingPolicyJob(t, StatusQueued)
		_ = repo.Update(ctx, &Job{ID: j.ID, Type: TypeTorrent, Engine: "qbittorrent", EngineID: "hash", Status: StatusQueued, TotalBytes: 5})
		repo.updateErr = errors.New("db")
		err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: j.ID, Action: QueueActionResume})
		var pErr *DispatchPersistenceError
		if !errors.As(err, &pErr) || pErr.TargetStatus != StatusPaused || !strings.Contains(pErr.TargetError, "repaired selected total bytes") {
			t.Fatalf("expected paused persistence failure for the repair, got %#v", err)
		}
	})

	t.Run("repair total bytes lost race", func(t *testing.T) {
		m, repo, _, _, _, j := setupSeedingPolicyJob(t, StatusQueued)
		_ = repo.Update(ctx, &Job{ID: j.ID, Type: TypeTorrent, Engine: "qbittorrent", EngineID: "hash", Status: StatusQueued, TotalBytes: 5})
		repo.beforeUpdateIfStatus = func(x *Job, _ JobStatus) {
			repo.mu.Lock()
			repo.jobs[x.ID].Status = StatusCancelled
			repo.mu.Unlock()
		}
		err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: j.ID, Action: QueueActionStart})
		if !errors.Is(err, ErrDispatchFailureHandled) {
			t.Fatalf("lost race must be handled, got %v", err)
		}
	})

	t.Run("resume confirm failure pauses", func(t *testing.T) {
		m, repo, _, _, engine, j := setupSeedingPolicyJob(t, StatusQueued)
		engine.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
			return &EngineStatus{Status: StatusFailed, Error: "tracker error"}, nil
		}
		err := m.dispatchQueuedJob(ctx, &QueuedJob{JobID: j.ID, Action: QueueActionResume})
		if err == nil {
			t.Fatal("expected dispatch failure")
		}
		if got, _ := repo.GetByID(ctx, j.ID); got.Status != StatusPaused || !strings.Contains(got.Error, "tracker error") {
			t.Fatalf("resume confirm failure must pause the job: %+v", got)
		}
	})
}
