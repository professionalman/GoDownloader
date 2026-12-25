package job

import (
	"context"
	"log"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Monitor periodically polls the engine for active job status updates.
type Monitor struct {
	manager  *Manager
	interval time.Duration

	stopCh chan struct{}
	// stopOnce makes Stop idempotent (a second Stop must not close stopCh again).
	stopOnce sync.Once
	wg       sync.WaitGroup

	// running is true while the monitoring loop goroutine is alive.
	running atomic.Bool

	// Track last DB persist time per job for tiered persistence
	mu                  sync.Mutex
	lastPersisted       map[string]time.Time
	lastPolled          map[string]time.Time
	consecutiveFailures map[string]int
	// outageSince records, per active job, when its engine stopped answering (OBS-9, engine_outage.go).
	outageSince map[string]time.Time
	// saving holds the jobs whose finished file is being saved in the background.
	saving map[string]bool

	lastCleanupSweep     time.Time
	cleanupSweepInterval time.Duration
}

// persistInterval controls how often progress is written to DB (vs SSE which is every tick).
const persistInterval = 3 * time.Second

// maxConsecutiveFailures defines max status query failures before marking a job failed.
const maxConsecutiveFailures = 5

// NewMonitor creates a new progress monitor.
func NewMonitor(manager *Manager, interval time.Duration) *Monitor {
	return &Monitor{
		manager:              manager,
		interval:             interval,
		stopCh:               make(chan struct{}),
		lastPersisted:        make(map[string]time.Time),
		lastPolled:           make(map[string]time.Time),
		consecutiveFailures:  make(map[string]int),
		outageSince:          make(map[string]time.Time),
		saving:               make(map[string]bool),
		cleanupSweepInterval: 15 * time.Second,
	}
}

// SetCleanupSweepInterval allows overriding the default 15s cleanup retry throttle interval.
func (m *Monitor) SetCleanupSweepInterval(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupSweepInterval = d
}

// Start begins the progress monitoring loop.
func (m *Monitor) Start(ctx context.Context) {
	m.wg.Add(1)
	go m.run(ctx)
}

// Stop stops the monitoring loop and waits for it to finish.
func (m *Monitor) Stop() {
	m.signalStop()
	m.wg.Wait()
}

// signalStop closes the stop channel without waiting for the loop. Idempotent.
func (m *Monitor) signalStop() {
	m.stopOnce.Do(func() { close(m.stopCh) })
}

// Running reports whether the monitoring loop goroutine is alive.
func (m *Monitor) Running() bool {
	return m != nil && m.running.Load()
}

func (m *Monitor) run(ctx context.Context) {
	defer m.wg.Done()
	m.running.Store(true)
	defer m.running.Store(false)

	baseInterval := 250 * time.Millisecond
	if m.interval > 0 && m.interval < baseInterval {
		baseInterval = m.interval
	}

	ticker := time.NewTicker(baseInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tick(ctx)
		case <-m.manager.checkNow:
			m.tick(ctx)
		}
	}
}

func (m *Monitor) tick(ctx context.Context) {
	m.mu.Lock()
	interval := m.cleanupSweepInterval
	lastSweep := m.lastCleanupSweep
	now := time.Now()
	shouldSweep := interval > 0 && now.Sub(lastSweep) >= interval
	if shouldSweep {
		m.lastCleanupSweep = now
	}
	m.mu.Unlock()

	if shouldSweep && m.manager != nil {
		m.manager.processPendingEngineCleanups(ctx)
	}

	// Read before the active jobs: a job that is saved in between is then in neither of them. Asking an engine about a job
	// that is already finished could start it again.
	m.mu.Lock()
	saving := maps.Clone(m.saving)
	m.mu.Unlock()
	activeJobs := m.manager.GetActiveJobs()
	if len(activeJobs) == 0 {
		return
	}

	for _, j := range activeJobs {
		if saving[j.ID] {
			continue
		}
		if j.Status == StatusCompleted || j.Status == StatusFailed || j.Status == StatusCancelled {
			m.manager.removeActive(j.ID)
			m.CleanupJob(j.ID)
			continue
		}

		if j.EngineID == "" {
			continue
		}

		ended := m.manager.takeEnded(j.ID)
		m.mu.Lock()
		lastPoll := m.lastPolled[j.ID]
		now := time.Now()
		var due bool
		if j.Type == TypeMedia || j.Engine == "ytdlp" {
			due = lastPoll.IsZero() || now.Sub(lastPoll) >= 250*time.Millisecond
		} else {
			due = lastPoll.IsZero() || now.Sub(lastPoll) >= 1*time.Second
		}
		due = due || ended
		if due {
			m.lastPolled[j.ID] = now
		}
		m.mu.Unlock()

		if !due {
			continue
		}

		eng, ok := m.manager.GetEngine(j.Engine)
		if !ok {
			log.Printf("monitor: engine %q not available for job %s", j.Engine, j.ID)
			m.recordFailure(ctx, j, "Engine unavailable")
			continue
		}

		status, err := eng.Status(ctx, j)
		if m.manager.stopping.Load() {
			return // the download was stopped because GoDownloader ends; it goes on with the next start
		}
		if err != nil {
			if IsEngineUnavailable(err) {
				// OBS-9: the engine itself is unreachable; its task is not known to be gone. Hold the job and reconnect
				// instead of failing it after a few seconds.
				m.recordEngineOutage(ctx, j, err)
				continue
			}
			log.Printf("monitor: failed to get status for job %s: %v", j.ID, err)
			m.recordFailure(ctx, j, err.Error())
			continue
		}

		// Reset failure counter on success
		m.resetFailure(j.ID)

		// Determine if we should persist to DB this tick
		persistNow := m.shouldPersist(j.ID, status)
		if m.endEngineOutage(j) {
			persistNow = true // persist the cleared connection-lost reason
		}

		if status.Status == StatusCompleted && j.Type != TypeTorrent && j.WorkDir != "" {
			m.saveInBackground(ctx, j, status)
			continue
		}
		m.manager.UpdateJobFromEngine(ctx, j, status, persistNow)
	}
}

// saveInBackground completes a job whose file has to be moved to its folder. To another drive the file is copied, which can
// take minutes, and the other downloads go on meanwhile. Stop waits for the copy; one that is cut off, or was still waiting
// for its turn, is done at the next start.
func (m *Monitor) saveInBackground(ctx context.Context, j *Job, status *EngineStatus) {
	m.mu.Lock()
	m.saving[j.ID] = true
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			delete(m.saving, j.ID)
			m.mu.Unlock()
		}()
		m.manager.saveFinished(ctx, m.stopCh, j, status)
	}()
}

// continueSaving saves the files that were on their way to another drive when GoDownloader ended, one after the other. It
// happens in the background because the window appears only after the start, and an update that shows no window is undone.
func (m *Monitor) continueSaving(ctx context.Context, unfinished map[string]interruptedSaving) {
	if len(unfinished) == 0 {
		return
	}
	m.mu.Lock()
	for id := range unfinished {
		m.saving[id] = true
	}
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for id, saving := range unfinished {
			// The job stays with this loop until its record is closed. An engine does not know it since the restart, and
			// would load the file again.
			for wait := time.Duration(0); ; wait = 2 * time.Second {
				select {
				case <-m.stopCh:
					return
				case <-time.After(wait):
				}
				if m.manager.continueSaving(ctx, id, saving) {
					break
				}
			}
			m.mu.Lock()
			delete(m.saving, id)
			m.mu.Unlock()
		}
	}()
}

func (m *Monitor) recordFailure(ctx context.Context, j *Job, errMsg string) {
	m.manager.forgetGlobalLimit(j.Engine)
	m.mu.Lock()
	m.consecutiveFailures[j.ID]++
	count := m.consecutiveFailures[j.ID]
	m.mu.Unlock()

	if count >= maxConsecutiveFailures {
		if current, err := m.manager.repo.GetByID(ctx, j.ID); err == nil && current != nil && (current.Status == StatusCompleted || current.Status == StatusFailed || current.Status == StatusCancelled) {
			log.Printf("monitor: job %s is already terminal in DB (status=%s), purging stale active tracking", j.ID, current.Status)
			m.manager.removeActive(j.ID)
			m.CleanupJob(j.ID)
			return
		}

		log.Printf("monitor: job %s exceeded max status query failures (%d), marking failed", j.ID, count)
		// The read above and this write are not atomic: commit FAILED only if the job is still in the state this
		// snapshot observed, under the job's state lock, so a cancellation committed meanwhile is never overwritten.
		stateLock := m.manager.jobStateLock(j.ID)
		stateLock.Lock()
		m.manager.refreshFromActive(j)
		observed := j.Status
		j.Status = StatusFailed
		j.Error = "Engine lost connection or task disappeared after repeated status check failures."
		if j.Engine == string(EngineFamilyAria2) && strings.Contains(errMsg, "not found") {
			j.Error = "aria2 no longer knows this download, probably because it was restarted. Retry starts it again."
		}
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		won, err := m.manager.persistObservedState(ctx, j, observed)
		if err != nil || !won {
			stateLock.Unlock()
			if err != nil {
				log.Printf("monitor: failed to persist FAILED status for job %s: %v", j.ID, err)
			} else {
				log.Printf("monitor: job %s left %s concurrently; FAILED not persisted", j.ID, observed)
				m.CleanupJob(j.ID)
			}
			return
		}
		m.manager.removeActive(j.ID)
		m.manager.publish(EventJobFailed, j)
		stateLock.Unlock()
		m.manager.cleanupTerminalEngineState(j)
		m.CleanupJob(j.ID)
		if m.manager.scheduler != nil {
			m.manager.scheduler.Kick()
		}
	}
}

func (m *Monitor) resetFailure(jobID string) {
	m.mu.Lock()
	delete(m.consecutiveFailures, jobID)
	m.mu.Unlock()
}

// shouldPersist determines whether to write to DB this tick.
// State transitions always persist. Progress updates use tiered persistence.
func (m *Monitor) shouldPersist(jobID string, status interface{}) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	last, exists := m.lastPersisted[jobID]
	now := time.Now()

	if !exists || now.Sub(last) >= persistInterval {
		m.lastPersisted[jobID] = now
		return true
	}
	return false
}

// CleanupJob removes tracking data for a completed/failed/cancelled job.
func (m *Monitor) CleanupJob(jobID string) {
	m.mu.Lock()
	delete(m.lastPersisted, jobID)
	delete(m.lastPolled, jobID)
	delete(m.consecutiveFailures, jobID)
	delete(m.outageSince, jobID)
	m.mu.Unlock()
}
