package job

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// OBS-1: an engine outage must not drain the queue. Jobs stay QUEUED with a visible reason, the engine is held with
// exponential backoff, and dispatch resumes automatically once the engine answers again.

type testUnavailableErr struct{ msg string }

func (e *testUnavailableErr) Error() string           { return e.msg }
func (e *testUnavailableErr) EngineUnavailable() bool { return true }

// outageEngine fails Start with an engine-unavailable error while down, like the aria2 client when the daemon is
// unreachable, and otherwise starts normally.
type outageEngine struct {
	dummyEngine
	down    atomic.Bool
	starts  atomic.Int32
	failErr error // when set, Start fails with this ordinary (job-level) error instead
}

// wrappedOutage builds the error chain the real aria2 engine returns: "aria2 addUri failed: %w" over the client's
// UnavailableError.
type outageEngineWrapped struct{ *outageEngine }

func (e outageEngineWrapped) Start(ctx context.Context, j *Job, dir string) (string, error) {
	e.starts.Add(1)
	if e.failErr != nil {
		return "", e.failErr
	}
	if e.down.Load() {
		return "", wrapErr("aria2 addUri failed", &testUnavailableErr{msg: "aria2 is not reachable at http://127.0.0.1:6800/jsonrpc (is the aria2 daemon running?)"})
	}
	return "gid-" + j.ID, nil
}

type wrappedError struct {
	prefix string
	err    error
}

func (w *wrappedError) Error() string { return w.prefix + ": " + w.err.Error() }
func (w *wrappedError) Unwrap() error { return w.err }
func wrapErr(prefix string, err error) error {
	return &wrappedError{prefix: prefix, err: err}
}

type obs1Env struct {
	repo  *fakeJobRepository
	fq    *fakeQueueRepo
	eng   *outageEngine
	mgr   *Manager
	s     *Scheduler
	gov   *ResourceGovernor
	clock time.Time
	mu    sync.Mutex
}

func newOBS1Env(t *testing.T) *obs1Env {
	t.Helper()
	env := &obs1Env{
		repo:  newFakeJobRepository(),
		fq:    &fakeQueueRepo{entries: map[string]*QueueEntry{}},
		eng:   &outageEngine{dummyEngine: dummyEngine{available: true}},
		clock: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
	}
	reg := &dummyRegistry{engines: map[string]IEngine{"aria2": outageEngineWrapped{env.eng}}}
	env.mgr = NewManager(env.repo, reg, &fakeEventBus{}, t.TempDir(), nil, t.TempDir())
	env.mgr.SetQueueRepository(env.fq)
	q := &jobQueue{fakeQueueRepo: env.fq, repo: env.repo}
	env.s = NewScheduler(env.repo, q, func(context.Context) int { return 3 }, env.mgr.DispatchQueuedJob)
	env.s.SetEngineRegistry(reg)
	env.gov = NewResourceGovernor(DefaultResourceGovernorConfig())
	env.s.SetResourceGovernor(env.gov)
	env.s.SetClock(func() time.Time { env.mu.Lock(); defer env.mu.Unlock(); return env.clock })
	env.s.ctx = context.Background()
	env.mgr.SetScheduler(env.s)
	return env
}

func (e *obs1Env) advance(d time.Duration) {
	e.mu.Lock()
	e.clock = e.clock.Add(d)
	e.mu.Unlock()
}

func (e *obs1Env) queueDirect(t *testing.T, id string, pos int64) {
	t.Helper()
	ctx := context.Background()
	if err := e.repo.Create(ctx, &Job{ID: id, Type: TypeDownload, Engine: "aria2", Status: StatusQueued, Source: "http://127.0.0.1/" + id}); err != nil {
		t.Fatal(err)
	}
	if err := e.fq.Enqueue(ctx, &QueueEntry{JobID: id, Action: QueueActionStart, Position: pos, EnqueuedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func (e *obs1Env) job(t *testing.T, id string) *Job {
	t.Helper()
	j, err := e.repo.GetByID(context.Background(), id)
	if err != nil || j == nil {
		t.Fatalf("job %s: %v", id, err)
	}
	return j
}

func TestOBS1_EngineOutageKeepsQueueAndResumesAutomatically(t *testing.T) {
	env := newOBS1Env(t)
	env.queueDirect(t, "j1", 1)
	env.queueDirect(t, "j2", 2)
	env.queueDirect(t, "j3", 3)
	env.eng.down.Store(true)

	env.s.schedule()

	if n := env.eng.starts.Load(); n != 1 {
		t.Fatalf("one probe dispatch expected while the engine is down, got %d starts", n)
	}
	for _, id := range []string{"j1", "j2", "j3"} {
		j := env.job(t, id)
		if j.Status != StatusQueued {
			t.Fatalf("%s: status %s, want queued (an outage must not drain the queue)", id, j.Status)
		}
		if e, _ := env.fq.Get(context.Background(), id); e == nil {
			t.Fatalf("%s: queue entry removed", id)
		}
		if env.gov.GetLease(id) != nil {
			t.Fatalf("%s: capacity held during the outage", id)
		}
	}
	// Exactly one job was tried (the fake queue's order is unspecified); it carries the waiting reason.
	probed := 0
	for _, id := range []string{"j1", "j2", "j3"} {
		msg := env.job(t, id).Error
		if msg == "" {
			continue
		}
		probed++
		if !strings.HasPrefix(msg, "Waiting for aria2: ") || !strings.Contains(msg, "not reachable") || !strings.Contains(msg, "retries automatically") {
			t.Fatalf("waiting reason on %s: %q", id, msg)
		}
	}
	if probed != 1 {
		t.Fatalf("expected the waiting reason on the one probed job, found it on %d", probed)
	}
	if env.s.EngineHoldReason("aria2") == "" {
		t.Fatal("engine hold not recorded")
	}
	snap, err := env.mgr.GetQueueSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range snap.Items {
		if item.WaitingReason != "waiting_for_engine" {
			t.Fatalf("queue item %s waiting reason %q, want waiting_for_engine", item.JobID, item.WaitingReason)
		}
	}

	// Within the hold nothing is re-tried.
	env.advance(engineHoldInitial - time.Second)
	env.s.schedule()
	if n := env.eng.starts.Load(); n != 1 {
		t.Fatalf("engine re-tried inside its hold: %d starts", n)
	}

	// The engine comes back; after the hold expires the queue drains normally and the reason is cleared.
	env.eng.down.Store(false)
	env.advance(2 * time.Second)
	env.s.schedule()
	for _, id := range []string{"j1", "j2", "j3"} {
		j := env.job(t, id)
		if j.Status != StatusDownloading || j.Error != "" {
			t.Fatalf("%s after recovery: status=%s error=%q", id, j.Status, j.Error)
		}
	}
	if env.s.EngineHoldReason("aria2") != "" {
		t.Fatal("hold not released after a successful dispatch")
	}
}

func TestOBS1_HoldBackoffDoublesToCap(t *testing.T) {
	env := newOBS1Env(t)
	cause := &testUnavailableErr{msg: "down"}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := env.s.holdEngine("aria2", cause); got != w {
			t.Fatalf("hold %d: %s, want %s", i+1, got, w)
		}
	}
	env.s.releaseEngineHold("aria2")
	if got := env.s.holdEngine("aria2", cause); got != engineHoldInitial {
		t.Fatalf("backoff not reset after release: %s", got)
	}
}

// Job-level errors keep failing the job: only "the engine itself is unavailable" is held.
func TestOBS1_JobLevelStartErrorStillFails(t *testing.T) {
	env := newOBS1Env(t)
	env.queueDirect(t, "bad", 1)
	env.eng.failErr = errors.New("aria2 addUri failed: aria2 error 1: invalid URI")

	env.s.schedule()

	j := env.job(t, "bad")
	if j.Status != StatusFailed || !strings.Contains(j.Error, "invalid URI") {
		t.Fatalf("job-level failure must still fail the job: status=%s error=%q", j.Status, j.Error)
	}
	if env.s.EngineHoldReason("aria2") != "" {
		t.Fatal("a job-level error must not hold the engine")
	}
}

// A cancel that commits while the outage is being recorded wins: the job is not resurrected to QUEUED.
func TestOBS1_CancelDuringOutageWins(t *testing.T) {
	env := newOBS1Env(t)
	env.queueDirect(t, "c1", 1)
	j := env.job(t, "c1")
	observed := j.Status
	cancelled := *j
	cancelled.Status = StatusCancelled
	if err := env.repo.Update(context.Background(), &cancelled); err != nil {
		t.Fatal(err)
	}
	env.s.keepQueuedForEngineOutage(j, observed, &testUnavailableErr{msg: "down"})
	if got := env.job(t, "c1"); got.Status != StatusCancelled {
		t.Fatalf("cancel overwritten: %s", got.Status)
	}
}

func TestOBS1_IsEngineUnavailableFollowsWrapping(t *testing.T) {
	if !IsEngineUnavailable(wrapErr("failed to start", &testUnavailableErr{msg: "x"})) {
		t.Fatal("wrapped unavailable error not recognised")
	}
	if IsEngineUnavailable(errors.New("plain")) || IsEngineUnavailable(nil) {
		t.Fatal("plain error recognised as engine outage")
	}
	if IsEngineUnavailable(&AppError{Code: ErrNetworkSettingApplicationFailed, Message: "x"}) {
		t.Fatal("AppError recognised as engine outage")
	}
}

// OBS-1 for torrents: an unreachable qBittorrent at start leaves the job QUEUED (not FAILED) and returns the outage
// to the scheduler unhandled, so the scheduler holds the engine; a job-level start error still fails the job.
func TestOBS1_TorrentStartOutageReturnsToScheduler(t *testing.T) {
	manager, repo, _, _, engine, j := setupSeedingPolicyJob(t, StatusQueued)
	queueRepo := &fakeQueueRepo{entries: make(map[string]*QueueEntry)}
	manager.SetQueueRepository(queueRepo)
	_ = queueRepo.Enqueue(context.Background(), &QueueEntry{JobID: j.ID, Action: QueueActionStart, Position: 1})
	engine.startDownloadFunc = func(string) error {
		return wrapErr("start torrents", &testUnavailableErr{msg: "qBittorrent is not reachable at http://127.0.0.1:8081"})
	}

	err := manager.DispatchQueuedJob(context.Background(), &QueuedJob{JobID: j.ID, Action: QueueActionStart})
	var handled *DispatchHandledError
	if err == nil || errors.As(err, &handled) || !IsEngineUnavailable(err) {
		t.Fatalf("expected an unhandled engine-unavailable error for the scheduler, got %v", err)
	}
	got, _ := repo.GetByID(context.Background(), j.ID)
	if got.Status != StatusQueued {
		t.Fatalf("torrent job status %s, want queued", got.Status)
	}
	if e, _ := queueRepo.Get(context.Background(), j.ID); e == nil {
		t.Fatal("queue entry removed")
	}

	engine.startDownloadFunc = func(string) error { return errors.New("torrents/start failed with status 409") }
	err = manager.DispatchQueuedJob(context.Background(), &QueuedJob{JobID: j.ID, Action: QueueActionStart})
	if !errors.As(err, &handled) {
		t.Fatalf("job-level start error must be handled (failed) by the manager, got %v", err)
	}
	if got, _ := repo.GetByID(context.Background(), j.ID); got.Status != StatusFailed {
		t.Fatalf("job-level start error: status %s, want failed", got.Status)
	}
}
