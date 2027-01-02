package job

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// SchedulerDispatchFunc defines the callback for dispatching a queued job to an engine.
type SchedulerDispatchFunc func(ctx context.Context, qj *QueuedJob) error

// SchedulerLimitFunc returns the current effective maximum concurrent downloads.
type SchedulerLimitFunc func(ctx context.Context) int

// AddActiveFunc defines the callback for adding a job to Manager's active set.
type AddActiveFunc func(j *Job)

// ClockFunc returns the current evaluation time.
type ClockFunc func() time.Time

// PrepareActiveJobFunc defines the callback for hydrating/preparing a job before active registration.
type PrepareActiveJobFunc func(ctx context.Context, job *Job) error

// PublishFunc defines a callback for publishing sequenced job events.
type PublishFunc func(eventType string, j *Job)

// ReconciliationKind distinguishes external execution failure from state persistence failure.
type ReconciliationKind string

const (
	ReconciliationExternalExecution ReconciliationKind = "external_execution"
	ReconciliationStatePersistence  ReconciliationKind = "state_persistence"
)

// DispatchReservation tracks in-flight and dirty dispatch state for a job.
type DispatchReservation struct {
	JobID        string
	Action       QueueAction
	EngineID     string
	Dirty        bool
	Kind         ReconciliationKind
	TargetStatus JobStatus
	TargetError  string
}

const (
	defaultReconciliationRetryDelay = 1 * time.Second
	maxReconciliationRetryDelay     = 30 * time.Second
)

// Scheduler manages queued download execution policy and capacity constraints.
type Scheduler struct {
	repo               IJobRepository
	queueRepo          IQueueRepository
	getLimit           SchedulerLimitFunc
	dispatchFn         SchedulerDispatchFunc
	bus                IEventBus
	publishFn          PublishFunc
	engines            IEngineRegistry
	addActiveFn        AddActiveFunc
	prepareActiveJobFn PrepareActiveJobFunc
	saveIfStatusFn     func(ctx context.Context, j *Job, expected JobStatus) (bool, error)
	governor           *ResourceGovernor
	holdFn             func(qj *QueuedJob, now time.Time) bool

	mu                         sync.Mutex
	inFlight                   map[string]*DispatchReservation
	clockFn                    ClockFunc
	reconciliationRetryInitial time.Duration
	reconciliationRetryMax     time.Duration
	reconciliationRetryCurrent time.Duration
	reconciliationRetryTimer   *time.Timer

	// engineHolds tracks engines in an outage hold (OBS-1, engine_hold.go); guarded by mu.
	engineHolds map[string]*engineHold

	kickCh chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// running is true while the dispatch loop goroutine is alive.
	running atomic.Bool
}

// Running reports whether the scheduler dispatch loop goroutine is alive.
func (s *Scheduler) Running() bool {
	return s.running.Load()
}

// NewScheduler creates a new Scheduler instance.
func NewScheduler(
	repo IJobRepository,
	queueRepo IQueueRepository,
	getLimit SchedulerLimitFunc,
	dispatchFn SchedulerDispatchFunc,
) *Scheduler {
	return &Scheduler{
		repo:                       repo,
		queueRepo:                  queueRepo,
		getLimit:                   getLimit,
		dispatchFn:                 dispatchFn,
		clockFn:                    time.Now,
		inFlight:                   make(map[string]*DispatchReservation),
		kickCh:                     make(chan struct{}, 1),
		reconciliationRetryInitial: defaultReconciliationRetryDelay,
		reconciliationRetryMax:     maxReconciliationRetryDelay,
		reconciliationRetryCurrent: defaultReconciliationRetryDelay,
	}
}

// SetEventBus injects an optional event bus for publishing failure/update events.
func (s *Scheduler) SetEventBus(bus IEventBus) {
	s.bus = bus
}

// SetEngineRegistry injects the engine registry for status queries during reconciliation.
func (s *Scheduler) SetEngineRegistry(engines IEngineRegistry) {
	s.engines = engines
}

// SetAddActiveFunc injects the callback to register active jobs upon successful reconciliation.
func (s *Scheduler) SetAddActiveFunc(fn AddActiveFunc) {
	s.addActiveFn = fn
}

// SetPrepareActiveJobFunc injects the callback to prepare/hydrate a job before active registration.
func (s *Scheduler) SetPrepareActiveJobFunc(fn PrepareActiveJobFunc) {
	s.prepareActiveJobFn = fn
}

// SetSaveFunc injects the function that writes a job without undoing a limit or priority changed since it was read.
func (s *Scheduler) SetSaveFunc(fn func(ctx context.Context, j *Job, expected JobStatus) (bool, error)) {
	s.saveIfStatusFn = fn
}

func (s *Scheduler) saveIfStatus(ctx context.Context, j *Job, expected JobStatus) (bool, error) {
	if s.saveIfStatusFn != nil {
		return s.saveIfStatusFn(ctx, j, expected)
	}
	return s.repo.UpdateIfStatus(ctx, j, expected)
}

// SetPublishFunc injects the sequenced event publisher from Manager.
func (s *Scheduler) SetPublishFunc(fn PublishFunc) {
	s.publishFn = fn
}

// SetHoldFunc sets what keeps queued downloads from starting for now. They are looked at again after the next Kick.
func (s *Scheduler) SetHoldFunc(fn func(qj *QueuedJob, now time.Time) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdFn = fn
}

func (s *Scheduler) held(qj *QueuedJob, now time.Time) bool {
	s.mu.Lock()
	fn := s.holdFn
	s.mu.Unlock()
	return fn != nil && fn(qj, now)
}

// SetResourceGovernor injects the resource governor for multi-dimensional capacity management.
func (s *Scheduler) SetResourceGovernor(gov *ResourceGovernor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.governor = gov
}

// GetResourceGovernor returns the injected resource governor.
func (s *Scheduler) GetResourceGovernor() *ResourceGovernor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.governor
}

// SetClock configures a custom time source for deterministic evaluation in tests.
func (s *Scheduler) SetClock(fn ClockFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clockFn = fn
}

func (s *Scheduler) now() time.Time {
	s.mu.Lock()
	fn := s.clockFn
	s.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (s *Scheduler) publish(eventType string, j *Job) {
	if s.publishFn != nil {
		s.publishFn(eventType, j)
	} else if s.bus != nil {
		s.bus.Publish(Event{Type: eventType, Job: *j})
	}
}

// SetReconciliationRetryDelay configures initial and max delay for automatic reconciliation retries.
func (s *Scheduler) SetReconciliationRetryDelay(initial, max time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if initial > 0 {
		s.reconciliationRetryInitial = initial
		s.reconciliationRetryCurrent = initial
	}
	if max > 0 {
		s.reconciliationRetryMax = max
	}
}

func (s *Scheduler) scheduleReconciliationRetry() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}

	var hasDirty bool
	for _, res := range s.inFlight {
		if res.Dirty {
			hasDirty = true
			break
		}
	}
	if !hasDirty {
		return
	}

	if s.reconciliationRetryTimer != nil {
		return
	}

	delay := s.reconciliationRetryCurrent
	if delay <= 0 {
		delay = defaultReconciliationRetryDelay
	}

	log.Printf("scheduler: reconciliation remains pending; retrying in %v", delay)

	s.reconciliationRetryTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		s.reconciliationRetryTimer = nil
		stopped := s.ctx != nil && s.ctx.Err() != nil
		s.mu.Unlock()

		if !stopped {
			log.Printf("scheduler: reconciliation retry triggered")
			s.Kick()
		}
	})

	maxDelay := s.reconciliationRetryMax
	if maxDelay <= 0 {
		maxDelay = maxReconciliationRetryDelay
	}
	nextDelay := s.reconciliationRetryCurrent * 2
	if nextDelay > maxDelay {
		nextDelay = maxDelay
	}
	s.reconciliationRetryCurrent = nextDelay
}

func (s *Scheduler) resetReconciliationRetry() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.reconciliationRetryTimer != nil {
		s.reconciliationRetryTimer.Stop()
		s.reconciliationRetryTimer = nil
	}
	if s.reconciliationRetryInitial > 0 {
		s.reconciliationRetryCurrent = s.reconciliationRetryInitial
	} else {
		s.reconciliationRetryCurrent = defaultReconciliationRetryDelay
	}
}

// Start launches the single scheduler background loop.
func (s *Scheduler) Start(parentCtx context.Context) {
	s.ctx, s.cancel = context.WithCancel(parentCtx)
	s.wg.Add(1)
	go s.loop()
}

// Stop terminates the scheduler background loop cleanly.
func (s *Scheduler) Stop() {
	s.signalStop()
	s.wg.Wait()
}

// signalStop cancels the scheduler loop and its reconciliation retries without waiting. Idempotent.
func (s *Scheduler) signalStop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Lock()
	if s.reconciliationRetryTimer != nil {
		s.reconciliationRetryTimer.Stop()
		s.reconciliationRetryTimer = nil
	}
	s.mu.Unlock()
}

// Kick signals the scheduler to check for available capacity and process queued jobs.
// It is non-blocking and safe to call from any goroutine.
func (s *Scheduler) Kick() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

func (s *Scheduler) loop() {
	defer s.wg.Done()
	s.running.Store(true)
	defer s.running.Store(false)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.kickCh:
			s.schedule()
		}
	}
}

func (s *Scheduler) isInFlight(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.inFlight[id]
	return ok
}

func (s *Scheduler) reserveInFlight(id string, action QueueAction) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.inFlight[id]; ok {
		return false
	}
	s.inFlight[id] = &DispatchReservation{
		JobID:  id,
		Action: action,
	}
	return true
}

// isTerminalStatus reports whether a persisted lifecycle state is final.
func isTerminalStatus(st JobStatus) bool {
	return st == StatusCancelled || st == StatusCompleted || st == StatusFailed
}

func (s *Scheduler) releaseInFlight(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, id)
}

func (s *Scheduler) markReservationDirtyExternal(id string, action QueueAction, engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if res, ok := s.inFlight[id]; ok {
		res.Dirty = true
		res.Action = action
		res.Kind = ReconciliationExternalExecution
		if engineID != "" {
			res.EngineID = engineID
		}
	} else {
		s.inFlight[id] = &DispatchReservation{
			JobID:    id,
			Action:   action,
			EngineID: engineID,
			Dirty:    true,
			Kind:     ReconciliationExternalExecution,
		}
	}
}

func (s *Scheduler) markReservationDirtyState(id string, action QueueAction, targetStatus JobStatus, targetError string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if res, ok := s.inFlight[id]; ok {
		res.Dirty = true
		res.Action = action
		res.Kind = ReconciliationStatePersistence
		res.TargetStatus = targetStatus
		res.TargetError = targetError
	} else {
		s.inFlight[id] = &DispatchReservation{
			JobID:        id,
			Action:       action,
			Dirty:        true,
			Kind:         ReconciliationStatePersistence,
			TargetStatus: targetStatus,
			TargetError:  targetError,
		}
	}
}

func (s *Scheduler) hasUnresolvedReconciliations() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, res := range s.inFlight {
		if res.Dirty {
			return true
		}
	}
	return false
}

func (s *Scheduler) getDirtyReservations() []*DispatchReservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []*DispatchReservation
	for _, res := range s.inFlight {
		if res.Dirty {
			cp := *res
			list = append(list, &cp)
		}
	}
	return list
}

func (s *Scheduler) inFlightCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inFlight)
}

// engineMaintenancePending reports whether the named engine is held for managed-tool maintenance (an activated
// yt-dlp update awaiting backend restart). Its queued jobs must stay queued rather than fail on dispatch.
func (s *Scheduler) engineMaintenancePending(name string) bool {
	if s.engines == nil {
		return false
	}
	eng, ok := s.engines.Get(name)
	if !ok {
		return false
	}
	mp, ok := eng.(interface{ MaintenancePending() bool })
	return ok && mp.MaintenancePending()
}

// mustWait reports whether a queued job cannot begin now, even when a place is free.
func (s *Scheduler) mustWait(candidate *QueuedJob, now time.Time) bool {
	// A managed tool update awaiting restart holds the engine's usage gate: leave its jobs queued.
	if s.engineMaintenancePending(candidate.Job.Engine) {
		return true
	}
	// OBS-1: the engine is in an outage hold; its jobs stay queued until the hold expires.
	return s.engineHeld(candidate.Job.Engine) || s.held(candidate, now)
}

// requirementsOf returns the places that j needs to run.
func (s *Scheduler) requirementsOf(j *Job) ResourceRequirements {
	req := ResourceRequirements{Engine: j.Engine, FFmpegProcessing: j.Type == TypeMedia}
	if s.engines != nil {
		if eng, ok := s.engines.Get(j.Engine); ok {
			if advisor, ok := eng.(IProcessingResourceAdvisor); ok {
				req.FFmpegProcessing = advisor.RequiresProcessing(j)
			}
		}
	}
	return req
}

func (s *Scheduler) releaseGovernorLease(jobID string) {
	if s.governor != nil {
		if s.governor.Release(jobID) {
			s.Kick()
		}
	}
}

func (s *Scheduler) schedule() {
	for {
		if s.ctx != nil && s.ctx.Err() != nil {
			return
		}

		if s.hasUnresolvedReconciliations() {
			s.reconcileAll(s.ctx)
			if s.hasUnresolvedReconciliations() {
				s.scheduleReconciliationRetry()
				return
			}
			s.resetReconciliationRetry()
		}

		now := s.now()

		if s.governor != nil {
			var candidates []QueuedJob
			if s.queueRepo != nil {
				var listErr error
				candidates, listErr = s.queueRepo.ListRunnable(s.ctx, now)
				if listErr != nil {
					log.Printf("scheduler: failed to list runnable jobs: %v", listErr)
					return
				}
			}
			if len(candidates) == 0 {
				return
			}

			var selected *QueuedJob
			for i := range candidates {
				candidate := &candidates[i]
				if s.isInFlight(candidate.JobID) {
					continue
				}
				if s.mustWait(candidate, now) {
					continue
				}

				_, acquireErr := s.governor.TryAcquire(candidate.JobID, s.requirementsOf(&candidate.Job))
				if acquireErr != nil {
					// Capacity unavailable for this candidate (e.g. engine limit full or global transfer limit full).
					// Continue scanning candidates in deterministic FND-5A order to prevent head-of-line blocking.
					continue
				}

				if !s.reserveInFlight(candidate.JobID, candidate.Action) {
					// Could not reserve in flight: release acquired lease and continue
					s.governor.Release(candidate.JobID)
					continue
				}

				selected = candidate
				break
			}

			if selected == nil {
				// No candidate could be admitted with available resources
				return
			}

			if err := s.dispatchSingle(selected); err != nil {
				if errors.Is(err, ErrDispatchPersistenceFailed) {
					log.Printf("scheduler: stopping fill loop due to persistence failure for job %s", selected.JobID)
					if s.hasUnresolvedReconciliations() {
						s.scheduleReconciliationRetry()
					}
					return
				}
			}
			continue
		}

		max := s.getLimit(s.ctx)
		running, err := s.repo.CountDownloading(s.ctx)
		if err != nil {
			log.Printf("scheduler: failed to count downloading jobs: %v", err)
			return
		}

		effectiveRunning := running + s.inFlightCount()
		if effectiveRunning >= max {
			return
		}

		next, err := s.queueRepo.NextRunnable(s.ctx, now)
		if err != nil {
			log.Printf("scheduler: failed to query next runnable job: %v", err)
			return
		}
		if next == nil {
			return
		}
		if s.engineMaintenancePending(next.Job.Engine) {
			// Head job's engine awaits restart after a tool update; stop filling rather than spin on it.
			return
		}
		if s.held(next, now) {
			return
		}
		if s.engineHeld(next.Job.Engine) {
			// OBS-1: head job's engine is in an outage hold; the hold timer kicks the scheduler when it expires.
			return
		}

		if !s.reserveInFlight(next.JobID, next.Action) {
			// Highest-priority runnable job is already reserved/in-flight.
			// Return immediately to prevent tight CPU spin or skip-ahead.
			return
		}

		if err := s.dispatchSingle(next); err != nil {
			if errors.Is(err, ErrDispatchPersistenceFailed) {
				log.Printf("scheduler: stopping fill loop due to persistence failure for job %s", next.JobID)
				if s.hasUnresolvedReconciliations() {
					s.scheduleReconciliationRetry()
				}
				return
			}
		}
	}
}

func (s *Scheduler) reconcileAll(ctx context.Context) {
	dirtyList := s.getDirtyReservations()
	for _, res := range dirtyList {
		s.reconcileJob(ctx, res.JobID)
	}
}

func (s *Scheduler) reconcileJob(ctx context.Context, jobID string) {
	s.mu.Lock()
	res, ok := s.inFlight[jobID]
	if !ok || !res.Dirty {
		s.mu.Unlock()
		return
	}
	resCopy := *res
	s.mu.Unlock()

	switch resCopy.Kind {
	case ReconciliationExternalExecution:
		s.reconcileExternalExecution(ctx, resCopy)
	case ReconciliationStatePersistence:
		s.reconcileStatePersistence(ctx, resCopy)
	default:
		log.Printf("scheduler: unknown reconciliation kind %q for job %s", resCopy.Kind, jobID)
	}
}

// ReconcileStatePersistenceForTest exposes state persistence reconciliation for testing.
func (s *Scheduler) ReconcileStatePersistenceForTest(ctx context.Context, res DispatchReservation) {
	s.reconcileStatePersistence(ctx, res)
}

func (s *Scheduler) reconcileStatePersistence(ctx context.Context, res DispatchReservation) {
	current, err := s.repo.GetByID(ctx, res.JobID)
	if err != nil || current == nil {
		log.Printf("scheduler: state reconciliation failed to fetch job %s: %v", res.JobID, err)
		return
	}
	observed := current.Status
	if isTerminalStatus(observed) {
		// A cancellation (or other terminal transition) committed meanwhile and is authoritative.
		log.Printf("scheduler: state reconciliation for job %s superseded by %s", current.ID, observed)
		s.releaseInFlight(current.ID)
		s.releaseGovernorLease(current.ID)
		return
	}

	current.Status = res.TargetStatus
	current.Error = res.TargetError
	current.SpeedBytesPerSecond = 0
	current.ETASeconds = 0
	current.UpdatedAt = time.Now()

	if won, updateErr := s.saveIfStatus(ctx, current, observed); updateErr != nil || !won {
		// On a lost conditional write the next reconciliation round re-reads the authoritative state.
		log.Printf("scheduler: state reconciliation did not persist %s state for job %s (won=%v): %v", res.TargetStatus, res.JobID, won, updateErr)
		return
	}

	if res.TargetStatus == StatusFailed {
		if delErr := s.queueRepo.Delete(ctx, current.ID); delErr != nil {
			log.Printf("scheduler: state reconciliation failed to delete queue entry for %s: %v", current.ID, delErr)
		}
		s.publish(EventJobFailed, current)
	} else if res.TargetStatus == StatusPaused {
		s.publish(EventJobUpdated, current)
	}

	s.releaseInFlight(current.ID)
	s.releaseGovernorLease(current.ID)
	log.Printf("scheduler: state reconciliation succeeded for job %s (%s)", current.ID, res.TargetStatus)
	s.Kick()
}

func (s *Scheduler) reconcileExternalExecution(ctx context.Context, res DispatchReservation) {
	current, err := s.repo.GetByID(ctx, res.JobID)
	if err != nil || current == nil {
		log.Printf("scheduler: external reconciliation failed to fetch job %s: %v", res.JobID, err)
		return
	}

	if current.EngineID == "" && res.EngineID != "" {
		current.EngineID = res.EngineID
	}

	if res.Action == QueueActionStart && current.EngineID == "" {
		log.Printf("scheduler: cannot reconcile external execution for job %s: missing engine ID", res.JobID)
		return
	}

	if s.engines == nil {
		log.Printf("scheduler: cannot reconcile job %s: engine registry not set", res.JobID)
		return
	}

	eng, ok := s.engines.Get(current.Engine)
	if !ok || eng == nil {
		log.Printf("scheduler: cannot reconcile job %s: engine %s unavailable", res.JobID, current.Engine)
		return
	}

	observed := current.Status
	if isTerminalStatus(observed) {
		// The job was cancelled (or otherwise finished) while its dispatch's DOWNLOADING write was unpersisted, so
		// the cancellation never knew the engine ID. Stop the engine this reservation started, then release the
		// lease that the cancellation left to this reservation.
		if current.EngineID != "" {
			if cancelErr := eng.Cancel(ctx, current); cancelErr != nil {
				log.Printf("scheduler: external reconciliation failed to stop engine for %s job %s: %v", observed, current.ID, cancelErr)
				return
			}
		}
		log.Printf("scheduler: external reconciliation for job %s superseded by %s; engine execution stopped", current.ID, observed)
		s.releaseInFlight(current.ID)
		s.releaseGovernorLease(current.ID)
		return
	}

	status, err := eng.Status(ctx, current)
	if err != nil {
		log.Printf("scheduler: external reconciliation engine Status query failed for job %s: %v", res.JobID, err)
		return
	}

	if status == nil {
		log.Printf("scheduler: external reconciliation engine returned nil status for job %s", res.JobID)
		return
	}

	now := time.Now()
	switch status.Status {
	case StatusDownloading:
		current.Status = StatusDownloading
		current.UpdatedAt = now
		if won, updateErr := s.saveIfStatus(ctx, current, observed); updateErr != nil || !won {
			log.Printf("scheduler: external reconciliation failed to persist DOWNLOADING for job %s: %v", res.JobID, updateErr)
			return // a lost conditional write is retried next round against the authoritative state
		}
		if s.prepareActiveJobFn != nil {
			if prepErr := s.prepareActiveJobFn(ctx, current); prepErr != nil {
				log.Printf("scheduler: external reconciliation failed to prepare job %s for activation: %v", current.ID, prepErr)
				return
			}
		}
		if delErr := s.queueRepo.Delete(ctx, current.ID); delErr != nil {
			log.Printf("scheduler: external reconciliation failed to delete queue entry for %s: %v", current.ID, delErr)
		}
		if s.addActiveFn != nil {
			s.addActiveFn(current)
		}
		s.releaseInFlight(current.ID)
		log.Printf("scheduler: external reconciliation succeeded for job %s, status=DOWNLOADING", current.ID)
		s.Kick()

	case StatusProcessing:
		current.Status = StatusProcessing
		current.UpdatedAt = now
		if won, updateErr := s.saveIfStatus(ctx, current, observed); updateErr != nil || !won {
			log.Printf("scheduler: external reconciliation failed to persist PROCESSING for job %s: %v", res.JobID, updateErr)
			return // a lost conditional write is retried next round against the authoritative state
		}
		if s.prepareActiveJobFn != nil {
			if prepErr := s.prepareActiveJobFn(ctx, current); prepErr != nil {
				log.Printf("scheduler: external reconciliation failed to prepare job %s for activation: %v", current.ID, prepErr)
				return
			}
		}
		if delErr := s.queueRepo.Delete(ctx, current.ID); delErr != nil {
			log.Printf("scheduler: external reconciliation failed to delete queue entry for %s: %v", current.ID, delErr)
		}
		if s.addActiveFn != nil {
			s.addActiveFn(current)
		}
		s.releaseInFlight(current.ID)
		log.Printf("scheduler: external reconciliation succeeded for job %s, status=PROCESSING", current.ID)
		s.Kick()

	case StatusSeeding:
		current.Status = StatusSeeding
		current.UpdatedAt = now
		if won, updateErr := s.saveIfStatus(ctx, current, observed); updateErr != nil || !won {
			log.Printf("scheduler: external reconciliation failed to persist SEEDING for job %s: %v", res.JobID, updateErr)
			return // a lost conditional write is retried next round against the authoritative state
		}
		if s.prepareActiveJobFn != nil {
			if prepErr := s.prepareActiveJobFn(ctx, current); prepErr != nil {
				log.Printf("scheduler: external reconciliation failed to prepare job %s for activation: %v", current.ID, prepErr)
				return
			}
		}
		if delErr := s.queueRepo.Delete(ctx, current.ID); delErr != nil {
			log.Printf("scheduler: external reconciliation failed to delete queue entry for %s: %v", current.ID, delErr)
		}
		if s.addActiveFn != nil {
			s.addActiveFn(current)
		}
		s.releaseInFlight(current.ID)
		log.Printf("scheduler: external reconciliation succeeded for job %s, status=SEEDING", current.ID)
		s.Kick()

	case StatusCompleted:
		current.Status = StatusDownloading
		current.UpdatedAt = now
		if won, updateErr := s.saveIfStatus(ctx, current, observed); updateErr != nil || !won {
			log.Printf("scheduler: external reconciliation failed to restore DOWNLOADING for completed job %s: %v", res.JobID, updateErr)
			return // a lost conditional write is retried next round against the authoritative state
		}
		if s.prepareActiveJobFn != nil {
			if prepErr := s.prepareActiveJobFn(ctx, current); prepErr != nil {
				log.Printf("scheduler: external reconciliation failed to prepare job %s for activation: %v", current.ID, prepErr)
				return
			}
		}
		if delErr := s.queueRepo.Delete(ctx, current.ID); delErr != nil {
			log.Printf("scheduler: external reconciliation failed to delete queue entry for %s: %v", current.ID, delErr)
		}
		if s.addActiveFn != nil {
			s.addActiveFn(current)
		}
		s.releaseInFlight(current.ID)
		log.Printf("scheduler: external reconciliation restored DOWNLOADING for job %s (engine completed), delegating to monitor/manager", current.ID)
		s.Kick()

	default:
		log.Printf("scheduler: external reconciliation engine status for job %s is non-active (%v), keeping reservation", res.JobID, status.Status)
	}
}

func (s *Scheduler) dispatchSingle(next *QueuedJob) error {
	releaseReservation := true
	defer func() {
		if releaseReservation {
			s.releaseInFlight(next.JobID)
		}
	}()

	current, err := s.repo.GetByID(s.ctx, next.JobID)
	if err != nil || current == nil {
		log.Printf("scheduler: failed to fetch job %s for dispatch: %v", next.JobID, err)
		if s.queueRepo != nil {
			s.queueRepo.Delete(s.ctx, next.JobID)
		}
		s.releaseGovernorLease(next.JobID)
		return err
	}

	if !IsRecoverable(current.Status) && current.Status != StatusQueued {
		log.Printf("scheduler: job %s is no longer queued (status=%v), skipping", next.JobID, currentStatus(current))
		if current != nil && (current.Status == StatusCompleted || current.Status == StatusFailed || current.Status == StatusCancelled || current.Status == StatusDownloading || current.Status == StatusProcessing || current.Status == StatusSeeding) {
			s.queueRepo.Delete(s.ctx, next.JobID)
		}
		s.releaseGovernorLease(next.JobID)
		return nil
	}

	entry, err := s.queueRepo.Get(s.ctx, next.JobID)
	if err != nil || entry == nil || entry.Action != next.Action {
		log.Printf("scheduler: queue entry for job %s missing or changed, skipping", next.JobID)
		s.releaseGovernorLease(next.JobID)
		return nil
	}

	dispatchErr := s.dispatchFn(s.ctx, next)
	if dispatchErr == nil {
		s.releaseEngineHold(current.Engine)
	}
	if dispatchErr != nil && IsEngineUnavailable(dispatchErr) {
		// OBS-1: the engine could not serve the dispatch at all. Nothing was started for this job: keep it QUEUED
		// (queue entry untouched) with a visible reason, and hold the engine with backoff instead of failing it.
		var pErr *DispatchPersistenceError
		var handledErr *DispatchHandledError
		if !errors.As(dispatchErr, &pErr) && !errors.As(dispatchErr, &handledErr) {
			s.keepQueuedForEngineOutage(current, current.Status, dispatchErr)
			s.releaseGovernorLease(next.JobID)
			return nil
		}
	}
	if dispatchErr != nil {
		var handledErr *DispatchHandledError
		if errors.As(dispatchErr, &handledErr) {
			log.Printf("scheduler: local dispatch failure for job %s already handled by manager: %v", next.JobID, handledErr.Err)
			s.releaseGovernorLease(next.JobID)
			// Manager already durably persisted FAILED/PAUSED, updated queue, and published event.
			// Release reservation and return nil so scheduler continues normally without duplicate processing.
			return nil
		}

		var pErr *DispatchPersistenceError
		if errors.As(dispatchErr, &pErr) || errors.Is(dispatchErr, ErrDispatchPersistenceFailed) {
			if pErr != nil && pErr.Kind == DispatchFailureStatePersistence {
				log.Printf("scheduler: state persistence reconciliation required for job %s (%s): %v", next.JobID, pErr.TargetStatus, dispatchErr)
				releaseReservation = false
				s.markReservationDirtyState(next.JobID, next.Action, pErr.TargetStatus, pErr.TargetError)
				s.reconcileJob(s.ctx, next.JobID)
				return dispatchErr
			}

			engineID := getEngineIDFromErr(dispatchErr)
			log.Printf("scheduler: external execution reconciliation required for job %s (engineID=%s): %v", next.JobID, engineID, dispatchErr)

			releaseReservation = false
			s.markReservationDirtyExternal(next.JobID, next.Action, engineID)
			s.reconcileJob(s.ctx, next.JobID)

			return dispatchErr
		}

		log.Printf("scheduler: engine failed for job %s (action=%s): %v", next.JobID, next.Action, dispatchErr)
		now := time.Now()
		// current was read before dispatch; persist the failure only if no other transition (e.g. a cancel)
		// committed during the dispatch.
		observed := current.Status

		if next.Action == QueueActionStart {
			targetErr := fmt.Sprintf("failed to start queued download: %v", dispatchErr)
			current.Status = StatusFailed
			current.Error = targetErr
			current.SpeedBytesPerSecond = 0
			current.ETASeconds = 0
			current.UpdatedAt = now
			won, updateErr := s.saveIfStatus(s.ctx, current, observed)
			if updateErr == nil && !won {
				log.Printf("scheduler: job %s changed state during dispatch; FAILED not persisted", next.JobID)
				s.releaseGovernorLease(next.JobID)
				return nil
			}
			if updateErr != nil {
				log.Printf("scheduler: failed to persist FAILED state for job %s: %v", next.JobID, updateErr)
				releaseReservation = false
				s.markReservationDirtyState(next.JobID, next.Action, StatusFailed, targetErr)
				return &DispatchPersistenceError{
					JobID:        next.JobID,
					Action:       next.Action,
					Kind:         DispatchFailureStatePersistence,
					TargetStatus: StatusFailed,
					TargetError:  targetErr,
					Err:          updateErr,
				}
			} else {
				if delErr := s.queueRepo.Delete(s.ctx, next.JobID); delErr != nil {
					log.Printf("scheduler: failed to delete queue entry for failed job %s: %v", next.JobID, delErr)
				}
				s.publish(EventJobFailed, current)
				s.releaseGovernorLease(next.JobID)
			}
		} else {
			targetErr := fmt.Sprintf("failed to resume queued download: %v", dispatchErr)
			current.Status = StatusPaused
			current.Error = targetErr
			current.SpeedBytesPerSecond = 0
			current.ETASeconds = 0
			current.UpdatedAt = now
			won, updateErr := s.saveIfStatus(s.ctx, current, observed)
			if updateErr == nil && !won {
				log.Printf("scheduler: job %s changed state during dispatch; PAUSED not persisted", next.JobID)
				s.releaseGovernorLease(next.JobID)
				return nil
			}
			if updateErr != nil {
				log.Printf("scheduler: failed to persist PAUSED state for job %s: %v", next.JobID, updateErr)
				releaseReservation = false
				s.markReservationDirtyState(next.JobID, next.Action, StatusPaused, targetErr)
				return &DispatchPersistenceError{
					JobID:        next.JobID,
					Action:       next.Action,
					Kind:         DispatchFailureStatePersistence,
					TargetStatus: StatusPaused,
					TargetError:  targetErr,
					Err:          updateErr,
				}
			} else {
				s.publish(EventJobUpdated, current)
				s.releaseGovernorLease(next.JobID)
			}
		}
	}
	return nil
}

func getEngineIDFromErr(err error) string {
	var pErr *DispatchPersistenceError
	if errors.As(err, &pErr) {
		return pErr.EngineID
	}
	return ""
}

func currentStatus(j *Job) string {
	if j == nil {
		return "<nil>"
	}
	return string(j.Status)
}
