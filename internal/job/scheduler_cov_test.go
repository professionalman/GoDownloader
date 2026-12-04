package job

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// covRepo wraps fakeJobRepository with injectable GetByID / CountDownloading failures.
type covRepo struct {
	*fakeJobRepository
	getErr   error
	countErr error
}

func (r *covRepo) GetByID(ctx context.Context, id string) (*Job, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.fakeJobRepository.GetByID(ctx, id)
}

func (r *covRepo) CountDownloading(ctx context.Context) (int, error) {
	if r.countErr != nil {
		return 0, r.countErr
	}
	return r.fakeJobRepository.CountDownloading(ctx)
}

// covQueue wraps fakeQueueRepo with injectable failures.
type covQueue struct {
	*fakeQueueRepo
	deleteErr error
	listErr   error
	nextErr   error
	deleted   []string
	jobs      *fakeJobRepository
}

func (q *covQueue) hydrate(list []QueuedJob) []QueuedJob {
	if q.jobs == nil {
		return list
	}
	for i := range list {
		if j, _ := q.jobs.GetByID(context.Background(), list[i].JobID); j != nil {
			list[i].Job = *j
		}
	}
	return list
}

func (q *covQueue) Delete(ctx context.Context, jobID string) error {
	q.deleted = append(q.deleted, jobID)
	if q.deleteErr != nil {
		return q.deleteErr
	}
	return q.fakeQueueRepo.Delete(ctx, jobID)
}

func (q *covQueue) ListRunnable(ctx context.Context, evalTime ...time.Time) ([]QueuedJob, error) {
	if q.listErr != nil {
		return nil, q.listErr
	}
	list, err := q.fakeQueueRepo.ListRunnable(ctx, evalTime...)
	return q.hydrate(list), err
}

func (q *covQueue) NextRunnable(ctx context.Context, evalTime ...time.Time) (*QueuedJob, error) {
	if q.nextErr != nil {
		return nil, q.nextErr
	}
	next, err := q.fakeQueueRepo.NextRunnable(ctx, evalTime...)
	if next != nil {
		next = &q.hydrate([]QueuedJob{*next})[0]
	}
	return next, err
}

type schedEnv struct {
	repo     *covRepo
	queue    *covQueue
	s        *Scheduler
	events   []string
	eng      *fakeEngine
	reg      *fakeEngineRegistry
	added    []string
	dispatch func(ctx context.Context, qj *QueuedJob) error
}

func newSchedEnv(t *testing.T) *schedEnv {
	t.Helper()
	base := newFakeJobRepository()
	e := &schedEnv{
		repo:  &covRepo{fakeJobRepository: base},
		queue: &covQueue{fakeQueueRepo: &fakeQueueRepo{entries: map[string]*QueueEntry{}}, jobs: base},
		eng:   &fakeEngine{},
	}
	e.reg = &fakeEngineRegistry{engines: map[string]IEngine{"aria2": e.eng}}
	e.s = NewScheduler(e.repo, e.queue, func(context.Context) int { return 1 }, func(ctx context.Context, qj *QueuedJob) error {
		if e.dispatch != nil {
			return e.dispatch(ctx, qj)
		}
		return nil
	})
	e.s.ctx, e.s.cancel = context.WithCancel(context.Background())
	t.Cleanup(e.s.signalStop)
	e.s.SetPublishFunc(func(eventType string, j *Job) { e.events = append(e.events, eventType+":"+j.ID) })
	e.s.SetEngineRegistry(e.reg)
	e.s.SetAddActiveFunc(func(j *Job) { e.added = append(e.added, j.ID) })
	return e
}

func (e *schedEnv) put(t *testing.T, j *Job, action QueueAction) {
	t.Helper()
	if j.Engine == "" {
		j.Engine = "aria2"
	}
	if err := e.repo.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if action != "" {
		_ = e.queue.Enqueue(context.Background(), &QueueEntry{JobID: j.ID, Action: action, Position: 1})
	}
}

func (e *schedEnv) status(id string) JobStatus {
	j, _ := e.repo.fakeJobRepository.GetByID(context.Background(), id)
	if j == nil {
		return ""
	}
	return j.Status
}

func TestCov_SchedulerAccessorsAndRetryTimer(t *testing.T) {
	e := newSchedEnv(t)
	s := e.s
	if s.Running() {
		t.Fatal("scheduler loop is not running")
	}
	gov := NewResourceGovernor(DefaultResourceGovernorConfig())
	s.SetResourceGovernor(gov)
	if s.GetResourceGovernor() != gov {
		t.Fatal("governor accessor mismatch")
	}
	fixed := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	s.SetClock(func() time.Time { return fixed })
	if !s.now().Equal(fixed) {
		t.Fatal("custom clock not used")
	}
	s.SetClock(nil)
	if s.now().IsZero() {
		t.Fatal("nil clock must fall back to time.Now")
	}
	if currentStatus(nil) != "<nil>" || currentStatus(&Job{Status: StatusPaused}) != string(StatusPaused) {
		t.Fatal("currentStatus mismatch")
	}

	// No dirty reservations: no timer.
	s.scheduleReconciliationRetry()
	if s.reconciliationRetryTimer != nil {
		t.Fatal("no timer expected without dirty reservations")
	}
	if !s.reserveInFlight("r1", QueueActionStart) || s.reserveInFlight("r1", QueueActionStart) {
		t.Fatal("duplicate reservation must be refused")
	}
	s.markReservationDirtyState("r2", QueueActionResume, StatusPaused, "boom")
	if res := s.inFlight["r2"]; res == nil || !res.Dirty || res.Kind != ReconciliationStatePersistence || res.TargetStatus != StatusPaused || res.TargetError != "boom" {
		t.Fatalf("new dirty state reservation wrong: %+v", res)
	}
	s.markReservationDirtyExternal("r3", QueueActionStart, "")
	if res := s.inFlight["r3"]; res == nil || res.Kind != ReconciliationExternalExecution {
		t.Fatalf("new dirty external reservation wrong: %+v", res)
	}

	s.mu.Lock()
	s.reconciliationRetryCurrent = 0
	s.reconciliationRetryMax = 0
	s.mu.Unlock()
	s.scheduleReconciliationRetry()
	s.mu.Lock()
	timer, cur := s.reconciliationRetryTimer, s.reconciliationRetryCurrent
	s.mu.Unlock()
	if timer == nil || cur != 0 {
		t.Fatalf("expected a scheduled retry timer, cur=%v", cur)
	}
	s.scheduleReconciliationRetry() // timer already pending: no-op
	s.mu.Lock()
	same := s.reconciliationRetryTimer == timer
	s.reconciliationRetryInitial = 0
	s.mu.Unlock()
	if !same {
		t.Fatal("pending timer must be kept")
	}
	s.resetReconciliationRetry()
	if s.reconciliationRetryTimer != nil || s.reconciliationRetryCurrent != defaultReconciliationRetryDelay {
		t.Fatal("reset must clear the timer and use the default delay")
	}

	// Stopped scheduler never schedules retries.
	s.signalStop()
	s.scheduleReconciliationRetry()
	if s.reconciliationRetryTimer != nil {
		t.Fatal("stopped scheduler must not schedule")
	}
	var nilCtx Scheduler
	nilCtx.scheduleReconciliationRetry() // ctx nil: no-op
}

func TestCov_SchedulerLoopRunsAndStops(t *testing.T) {
	e := newSchedEnv(t)
	e.s.Start(context.Background())
	waitForCondition(t, "loop running", e.s.Running)
	e.s.Kick()
	e.s.Stop()
	if e.s.Running() {
		t.Fatal("loop must stop")
	}
}

func TestCov_ScheduleGovernorPathBranches(t *testing.T) {
	e := newSchedEnv(t)
	gov := NewResourceGovernor(ResourceGovernorConfig{GlobalTransferLimit: 5})
	e.s.SetResourceGovernor(gov)

	// ListRunnable error stops the fill loop without dispatching.
	e.queue.listErr = errors.New("db down")
	called := 0
	e.dispatch = func(ctx context.Context, qj *QueuedJob) error {
		called++
		return e.queue.fakeQueueRepo.Delete(ctx, qj.JobID)
	}
	e.s.schedule()
	if called != 0 {
		t.Fatal("no dispatch expected on list error")
	}
	e.queue.listErr = nil

	// In-flight candidates are skipped; a media job with unknown engine needs processing capacity.
	e.put(t, &Job{ID: "media", Type: TypeMedia, Engine: "ghost", Status: StatusQueued}, QueueActionStart)
	e.s.reserveInFlight("media", QueueActionStart)
	e.s.schedule()
	if called != 0 {
		t.Fatal("in-flight candidate must be skipped")
	}
	e.s.releaseInFlight("media")
	e.s.schedule()
	if called != 1 {
		t.Fatalf("expected media job dispatched once, got %d", called)
	}

	// Engine registry absent: media jobs still require processing.
	if l := gov.GetLease("media"); l == nil || !l.FFmpegProcessing {
		t.Fatalf("media job with unknown engine must reserve ffmpeg processing, lease=%+v", l)
	}
	gov.Release("media")
	e.s.engines = nil
	e.queue.entries = map[string]*QueueEntry{}
	e.put(t, &Job{ID: "media2", Type: TypeMedia, Engine: "x", Status: StatusQueued}, QueueActionStart)
	var gotLease *ResourceLease
	e.dispatch = func(ctx context.Context, qj *QueuedJob) error {
		gotLease = gov.GetLease(qj.JobID)
		_ = e.queue.fakeQueueRepo.Delete(ctx, qj.JobID)
		return nil
	}
	e.s.schedule()
	if gotLease == nil || !gotLease.FFmpegProcessing {
		t.Fatalf("media job without registry must reserve ffmpeg processing, lease=%+v", gotLease)
	}
}

func TestCov_ScheduleGovernorPersistenceFailureStopsLoop(t *testing.T) {
	e := newSchedEnv(t)
	gov := NewResourceGovernor(ResourceGovernorConfig{GlobalTransferLimit: 5})
	e.s.SetResourceGovernor(gov)
	e.put(t, &Job{ID: "p1", Status: StatusQueued}, QueueActionStart)
	e.repo.getErr = nil
	calls := 0
	e.dispatch = func(context.Context, *QueuedJob) error {
		calls++
		e.repo.getErr = errors.New("db gone") // reconciliation cannot read the job: stays dirty
		return &DispatchPersistenceError{JobID: "p1", EngineID: "gid-1", Action: QueueActionStart, Kind: DispatchFailureExternalExecutionPersistence, Err: errors.New("write failed")}
	}
	e.s.schedule()
	if calls != 1 {
		t.Fatalf("expected a single dispatch, got %d", calls)
	}
	if !e.s.hasUnresolvedReconciliations() || e.s.reconciliationRetryTimer == nil {
		t.Fatal("persistence failure must leave a dirty reservation and schedule a retry")
	}
	if res := e.s.inFlight["p1"]; res.EngineID != "gid-1" {
		t.Fatalf("engine id must be carried into the reservation, got %+v", res)
	}
	// While dirty and unresolved, schedule returns before dispatching anything else.
	e.s.schedule()
	if calls != 1 {
		t.Fatal("unresolved reconciliation must block further dispatch")
	}
}

func TestCov_ScheduleLegacyPathBranches(t *testing.T) {
	e := newSchedEnv(t)
	calls := 0
	e.dispatch = func(ctx context.Context, qj *QueuedJob) error {
		calls++
		return e.queue.fakeQueueRepo.Delete(ctx, qj.JobID)
	}

	e.repo.countErr = errors.New("count failed")
	e.s.schedule()
	e.repo.countErr = nil
	e.queue.nextErr = errors.New("next failed")
	e.s.schedule()
	e.queue.nextErr = nil
	if calls != 0 {
		t.Fatal("errors must stop the fill loop")
	}

	// Engine maintenance pending holds the head job.
	maint := &maintenanceEngine{pending: true}
	e.reg.engines["maint"] = maint
	e.put(t, &Job{ID: "m", Engine: "maint", Status: StatusQueued}, QueueActionStart)
	e.s.schedule()
	if calls != 0 {
		t.Fatal("maintenance must hold dispatch")
	}
	_ = e.queue.fakeQueueRepo.Delete(context.Background(), "m")

	// Engine outage hold holds the head job.
	e.put(t, &Job{ID: "h", Engine: "aria2", Status: StatusQueued}, QueueActionStart)
	e.s.holdEngine("aria2", errors.New("down"))
	e.s.schedule()
	if calls != 0 {
		t.Fatal("held engine must hold dispatch")
	}
	if !strings.Contains(e.s.EngineHoldReason("aria2"), "down") {
		t.Fatal("hold reason missing")
	}
	e.s.releaseEngineHold("aria2")
	e.s.releaseEngineHold("aria2") // idempotent
	if e.s.EngineHoldReason("aria2") != "" {
		t.Fatal("hold must be cleared")
	}

	// Head job already reserved: return without spinning.
	e.s.reserveInFlight("h", QueueActionStart)
	e.s.schedule()
	if calls != 0 {
		t.Fatal("reserved head job must not dispatch")
	}
	e.s.releaseInFlight("h")

	// Persistence failure on the legacy path stops the loop and schedules a retry.
	e.dispatch = func(context.Context, *QueuedJob) error {
		calls++
		e.repo.getErr = errors.New("db gone")
		return &DispatchPersistenceError{JobID: "h", Action: QueueActionStart, Kind: DispatchFailureExternalExecutionPersistence, EngineID: "g", Err: errors.New("x")}
	}
	e.s.schedule()
	if calls != 1 || !e.s.hasUnresolvedReconciliations() {
		t.Fatal("legacy persistence failure must leave a dirty reservation")
	}
}

func TestCov_EngineHoldBackoffAndMessages(t *testing.T) {
	e := newSchedEnv(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.s.SetClock(func() time.Time { return now })
	d1 := e.s.holdEngine("qbittorrent", errors.New("a"))
	d2 := e.s.holdEngine("qbittorrent", errors.New("b"))
	if d1 != engineHoldInitial || d2 != 2*engineHoldInitial {
		t.Fatalf("backoff wrong: %v %v", d1, d2)
	}
	for i := 0; i < 6; i++ {
		e.s.holdEngine("qbittorrent", errors.New("c"))
	}
	if got := e.s.holdEngine("qbittorrent", errors.New("d")); got != engineHoldMax {
		t.Fatalf("delay must cap at max, got %v", got)
	}
	if !e.s.engineHeld("qbittorrent") || e.s.engineHeld("aria2") {
		t.Fatal("engineHeld mismatch")
	}
	for in, want := range map[string]string{"aria2": "aria2", "qbittorrent": "qBittorrent", "ytdlp": "yt-dlp", "custom": "custom"} {
		if got := engineDisplayName(in); got != want {
			t.Errorf("engineDisplayName(%q)=%q want %q", in, got, want)
		}
	}
	if msg := engineWaitingMessage("ytdlp", errors.New("gone")); !strings.Contains(msg, "Waiting for yt-dlp: gone") {
		t.Fatalf("message %q", msg)
	}
}

func TestCov_KeepQueuedForEngineOutage(t *testing.T) {
	e := newSchedEnv(t)
	cause := errors.New("refused")
	j := &Job{ID: "k", Engine: "aria2", Status: StatusQueued}
	e.put(t, j, QueueActionStart)

	// Already queued with the same message: no write, no event.
	same := &Job{ID: "k", Engine: "aria2", Status: StatusQueued, Error: engineWaitingMessage("aria2", cause)}
	e.s.keepQueuedForEngineOutage(same, StatusQueued, cause)
	if len(e.events) != 0 {
		t.Fatal("no event expected for unchanged waiting state")
	}

	// Repository failure: no event, state untouched.
	e.repo.updateErr = errors.New("locked")
	cp := *j
	e.s.keepQueuedForEngineOutage(&cp, StatusQueued, cause)
	if len(e.events) != 0 {
		t.Fatal("no event expected on persist failure")
	}
	e.repo.updateErr = nil

	cp2 := *j
	e.s.keepQueuedForEngineOutage(&cp2, StatusQueued, cause)
	stored, _ := e.repo.fakeJobRepository.GetByID(context.Background(), "k")
	if len(e.events) != 1 || e.events[0] != EventJobUpdated+":k" || !strings.Contains(stored.Error, "refused") {
		t.Fatalf("expected update event and waiting reason, events=%v err=%q", e.events, stored.Error)
	}
}

func TestCov_ReconcileJobAndStatePersistence(t *testing.T) {
	e := newSchedEnv(t)
	ctx := context.Background()
	// Missing / clean reservation: nothing happens.
	e.s.reconcileJob(ctx, "none")
	e.s.reserveInFlight("clean", QueueActionStart)
	e.s.reconcileJob(ctx, "clean")
	if !e.s.isInFlight("clean") {
		t.Fatal("clean reservation must be untouched")
	}
	// Unknown kind keeps the reservation.
	e.s.inFlight["weird"] = &DispatchReservation{JobID: "weird", Dirty: true, Kind: "other"}
	e.s.reconcileJob(ctx, "weird")
	if !e.s.isInFlight("weird") {
		t.Fatal("unknown kind must keep the reservation")
	}

	// GetByID failure keeps the reservation dirty.
	e.repo.getErr = errors.New("read failed")
	e.s.markReservationDirtyState("sp", QueueActionStart, StatusFailed, "x")
	e.s.reconcileJob(ctx, "sp")
	if !e.s.hasUnresolvedReconciliations() {
		t.Fatal("fetch failure must keep reservation dirty")
	}
	e.repo.getErr = nil

	// Target FAILED with a failing queue delete still publishes and releases.
	e.put(t, &Job{ID: "sp", Status: StatusQueued}, QueueActionStart)
	e.queue.deleteErr = errors.New("queue locked")
	e.s.reconcileJob(ctx, "sp")
	if e.status("sp") != StatusFailed || e.s.isInFlight("sp") {
		t.Fatalf("expected FAILED and released, got %s", e.status("sp"))
	}
	if len(e.events) == 0 || e.events[len(e.events)-1] != EventJobFailed+":sp" {
		t.Fatalf("expected failed event, got %v", e.events)
	}
}

func TestCov_ReconcileExternalExecutionBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("fetch error and nil job", func(t *testing.T) {
		e := newSchedEnv(t)
		e.repo.getErr = errors.New("x")
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a"})
		e.repo.getErr = nil
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "missing"})
		if len(e.added) != 0 {
			t.Fatal("nothing may be activated")
		}
	})

	t.Run("start without engine id", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued}, QueueActionStart)
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
		if len(e.added) != 0 || e.status("a") != StatusQueued {
			t.Fatal("must not reconcile without engine id")
		}
	})

	t.Run("no registry or engine", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued, Engine: "ghost", EngineID: "g"}, QueueActionStart)
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
		e.s.engines = nil
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
		if len(e.added) != 0 || e.status("a") != StatusQueued {
			t.Fatal("must not reconcile without an engine")
		}
	})

	t.Run("terminal cancel failure keeps reservation", func(t *testing.T) {
		e := newSchedEnv(t)
		e.eng.cancelFunc = func(context.Context, *Job) error { return errors.New("rpc down") }
		e.put(t, &Job{ID: "a", Status: StatusCancelled}, "")
		e.s.markReservationDirtyExternal("a", QueueActionStart, "gid")
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart, EngineID: "gid"})
		if !e.s.isInFlight("a") {
			t.Fatal("failed engine stop must keep the reservation")
		}
	})

	t.Run("status error and nil status", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued, EngineID: "g"}, QueueActionStart)
		e.eng.statusFunc = func(context.Context, *Job) (*EngineStatus, error) { return nil, errors.New("x") }
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
		e.eng.statusFunc = func(context.Context, *Job) (*EngineStatus, error) { return nil, nil }
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
		e.eng.statusFunc = func(context.Context, *Job) (*EngineStatus, error) { return &EngineStatus{Status: StatusPaused}, nil }
		e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
		if len(e.added) != 0 || e.status("a") != StatusQueued {
			t.Fatal("no reconciliation expected")
		}
	})

	engineStates := []struct {
		engine JobStatus
		want   JobStatus
	}{
		{StatusDownloading, StatusDownloading},
		{StatusProcessing, StatusProcessing},
		{StatusSeeding, StatusSeeding},
		{StatusCompleted, StatusDownloading},
	}
	for _, st := range engineStates {
		st := st
		t.Run(string(st.engine), func(t *testing.T) {
			// Persist failure: reservation kept, nothing activated.
			e := newSchedEnv(t)
			e.eng.statusFunc = func(context.Context, *Job) (*EngineStatus, error) { return &EngineStatus{Status: st.engine}, nil }
			e.put(t, &Job{ID: "a", Status: StatusQueued, EngineID: "g"}, QueueActionStart)
			e.s.markReservationDirtyExternal("a", QueueActionStart, "g")
			e.repo.updateErr = errors.New("write failed")
			e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
			if len(e.added) != 0 || !e.s.isInFlight("a") {
				t.Fatal("persist failure must keep reservation")
			}
			e.repo.updateErr = nil

			// Prepare failure: state persisted but not activated.
			e.s.SetPrepareActiveJobFunc(func(context.Context, *Job) error { return errors.New("prep") })
			e.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "a", Action: QueueActionStart})
			if len(e.added) != 0 || e.status("a") != st.want {
				t.Fatalf("prepare failure: added=%v status=%s", e.added, e.status("a"))
			}

			// Success with failing queue delete still activates and releases.
			e2 := newSchedEnv(t)
			e2.eng.statusFunc = e.eng.statusFunc
			e2.put(t, &Job{ID: "b", Status: StatusQueued, Engine: "aria2"}, QueueActionStart)
			e2.s.markReservationDirtyExternal("b", QueueActionResume, "")
			e2.queue.deleteErr = errors.New("locked")
			prepared := 0
			e2.s.SetPrepareActiveJobFunc(func(context.Context, *Job) error { prepared++; return nil })
			e2.s.reconcileExternalExecution(ctx, DispatchReservation{JobID: "b", Action: QueueActionResume})
			if e2.status("b") != st.want || len(e2.added) != 1 || prepared != 1 || e2.s.isInFlight("b") {
				t.Fatalf("success path: status=%s added=%v prepared=%d", e2.status("b"), e2.added, prepared)
			}
		})
	}
}

func TestCov_DispatchSingleBranches(t *testing.T) {
	t.Run("fetch error deletes queue entry", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued}, QueueActionStart)
		e.repo.getErr = errors.New("x")
		e.s.reserveInFlight("a", QueueActionStart)
		if err := e.s.dispatchSingle(&QueuedJob{JobID: "a", Action: QueueActionStart}); err == nil {
			t.Fatal("expected error")
		}
		if len(e.queue.deleted) != 1 || e.s.isInFlight("a") {
			t.Fatal("queue entry must be deleted and reservation released")
		}
	})

	for _, st := range []JobStatus{StatusCompleted, StatusProcessing, "mystery"} {
		st := st
		t.Run("no longer queued "+string(st), func(t *testing.T) {
			e := newSchedEnv(t)
			e.put(t, &Job{ID: "a", Status: st}, QueueActionStart)
			if err := e.s.dispatchSingle(&QueuedJob{JobID: "a", Action: QueueActionStart}); err != nil {
				t.Fatal(err)
			}
			wantDelete := st != "mystery"
			if (len(e.queue.deleted) == 1) != wantDelete {
				t.Fatalf("delete mismatch for %s: %v", st, e.queue.deleted)
			}
		})
	}

	t.Run("resume failure persistence error", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued}, QueueActionResume)
		e.dispatch = func(context.Context, *QueuedJob) error {
			e.repo.updateErr = errors.New("db locked")
			return errors.New("engine said no")
		}
		err := e.s.dispatchSingle(&QueuedJob{JobID: "a", Action: QueueActionResume})
		var pErr *DispatchPersistenceError
		if !errors.As(err, &pErr) || pErr.TargetStatus != StatusPaused || pErr.Kind != DispatchFailureStatePersistence {
			t.Fatalf("expected paused persistence error, got %v", err)
		}
		if res := e.s.inFlight["a"]; res == nil || !res.Dirty || res.TargetStatus != StatusPaused {
			t.Fatalf("expected dirty paused reservation, got %+v", res)
		}
	})

	t.Run("resume failure lost race", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued}, QueueActionResume)
		e.dispatch = func(context.Context, *QueuedJob) error {
			e.repo.mu.Lock()
			e.repo.jobs["a"].Status = StatusCancelled
			e.repo.mu.Unlock()
			return errors.New("engine said no")
		}
		if err := e.s.dispatchSingle(&QueuedJob{JobID: "a", Action: QueueActionResume}); err != nil {
			t.Fatal(err)
		}
		if e.status("a") != StatusCancelled || len(e.events) != 0 {
			t.Fatal("concurrent cancel must win")
		}
	})

	t.Run("state persistence error is reconciled", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued}, QueueActionStart)
		e.dispatch = func(context.Context, *QueuedJob) error {
			return &DispatchPersistenceError{JobID: "a", Kind: DispatchFailureStatePersistence, TargetStatus: StatusFailed, TargetError: "bad", Err: errors.New("x")}
		}
		if err := e.s.dispatchSingle(&QueuedJob{JobID: "a", Action: QueueActionStart}); !errors.Is(err, ErrDispatchPersistenceFailed) {
			t.Fatalf("expected persistence error, got %v", err)
		}
		if e.status("a") != StatusFailed || e.s.isInFlight("a") {
			t.Fatalf("immediate reconciliation must persist FAILED, got %s", e.status("a"))
		}
	})

	t.Run("queue entry changed", func(t *testing.T) {
		e := newSchedEnv(t)
		e.put(t, &Job{ID: "a", Status: StatusQueued}, QueueActionResume)
		called := false
		e.dispatch = func(context.Context, *QueuedJob) error { called = true; return nil }
		if err := e.s.dispatchSingle(&QueuedJob{JobID: "a", Action: QueueActionStart}); err != nil || called {
			t.Fatal("changed entry must skip dispatch")
		}
	})
}
