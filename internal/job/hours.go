package job

import (
	"context"
	"log"
	"slices"
	"time"
)

// Download times: outside of them no download begins, and running ones wait in the queue until the next time. A download
// that the user starts outside of them, with "Start now", is not held back any more until it is finished.

// hoursInterval is how often running downloads are compared with the download times. No timer waits for the exact moment,
// because the clock of the PC can jump, for example when the PC was asleep.
const hoursInterval = 15 * time.Second

// ILossyPause is optionally implemented by engines that know when a download could not continue after a pause.
type ILossyPause interface {
	PauseLosesProgress(j *Job) bool
}

func (m *Manager) runHours(ctx context.Context) {
	ticker := time.NewTicker(hoursInterval)
	defer ticker.Stop()
	for {
		m.ApplyHours(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.hoursChanged:
		}
	}
}

// HoursChanged applies new download times soon, without waiting for running downloads to stop.
func (m *Manager) HoursChanged() {
	select {
	case m.hoursChanged <- struct{}{}:
	default:
	}
}

// ApplyHours lets the waiting downloads begin when the download times allow it, and pauses the running ones when not.
func (m *Manager) ApplyHours(ctx context.Context) {
	if m.settings == nil || m.scheduler == nil {
		return
	}
	m.hoursMu.Lock()
	defer m.hoursMu.Unlock()
	closed := !m.settings.DownloadHours(ctx).Open(m.scheduler.now())
	if m.hoursClosed.Swap(closed) != closed {
		log.Printf("download times: downloads may run: %v", !closed)
		m.scheduler.Kick()
	}
	if !closed {
		return
	}
	for id, j := range m.GetActiveJobs() {
		if j.Status != StatusDownloading || m.ignoresHours(id) {
			continue
		}
		if eng, ok := m.engines.Get(j.Engine); ok {
			if lossy, ok := eng.(ILossyPause); ok && lossy.PauseLosesProgress(j) {
				continue // it would begin again every day
			}
		}
		if err := m.waitForHours(ctx, id); err != nil && ctx.Err() == nil {
			log.Printf("download times: job %s goes on for now: %v", id, err)
		}
	}
}

// waitForHours pauses a running download and puts it back into the queue, before those that have not begun yet.
func (m *Manager) waitForHours(ctx context.Context, id string) error {
	j, err := m.Pause(ctx, id)
	if err != nil || j.Status != StatusPaused { // it can finish at the same moment
		return err
	}
	if m.queueRepo != nil {
		// Without this entry, Resume puts the download at the end of the queue.
		now := time.Now()
		entry := &QueueEntry{JobID: id, Position: RunNowPositionSentinel + 1, Action: QueueActionResume, EnqueuedAt: j.CreatedAt, UpdatedAt: now}
		if err := m.queueRepo.Delete(ctx, id); err != nil {
			log.Printf("download times: queue entry of job %s: %v", id, err)
		} else if err := m.queueRepo.Enqueue(ctx, entry); err != nil {
			log.Printf("download times: queue entry of job %s: %v", id, err)
		}
	}
	_, err = m.Resume(ctx, id)
	return err
}

// heldByHours reports whether the download times keep a queued download from beginning.
func (m *Manager) heldByHours(qj *QueuedJob, now time.Time) bool {
	if m.settings == nil || m.ignoresHours(qj.JobID) {
		return false
	}
	return !m.settings.DownloadHours(context.Background()).Open(now)
}

func (m *Manager) ignoresHours(id string) bool {
	_, ok := m.hoursIgnoredBy.Load(id)
	return ok
}

// loadHoursIgnoredBy reads which downloads the user started outside of the download times before the last restart.
func (m *Manager) loadHoursIgnoredBy(ctx context.Context) {
	if m.settings == nil {
		return
	}
	ids, err := m.settings.HoursIgnoredBy(ctx)
	if err != nil {
		log.Printf("download times: the downloads that ignore them: %v", err)
		return
	}
	for _, id := range ids {
		m.hoursIgnoredBy.Store(id, true)
	}
}

// ignoreHours lets a download that is held back run at any time until it is finished. Within the download times the user
// only wants it to be the next one, so it stops with the others when they end.
func (m *Manager) ignoreHours(ctx context.Context, id string) {
	if m.settings == nil || m.scheduler == nil || m.settings.DownloadHours(ctx).Open(m.scheduler.now()) {
		return
	}
	m.hoursIgnoredBy.Store(id, true)
	var ids []string
	m.hoursIgnoredBy.Range(func(key, _ any) bool {
		// Those that are over are forgotten here.
		if j, err := m.repo.GetByID(ctx, key.(string)); err == nil && (j == nil || j.Status == StatusCompleted || j.Status == StatusCancelled) {
			m.hoursIgnoredBy.Delete(key)
			return true
		}
		ids = append(ids, key.(string))
		return true
	})
	slices.Sort(ids)
	if err := m.settings.SetHoursIgnoredBy(ctx, ids); err != nil {
		log.Printf("download times: job %s ignores them only until the next restart: %v", id, err)
	}
}

// Activity is what the downloads do at the moment.
type Activity struct {
	// Running means that something is loaded, checked or put together. Sharing a torrent does not count.
	Running bool
	// Queued is the number of downloads that begin by themselves: as soon as another one is finished, their engine can be
	// reached, or the download times allow it.
	Queued int
	// Held means that the queued downloads wait for the download times.
	Held bool
	// Paused is the number of downloads that wait for the user.
	Paused int
}

// Activity reports what the downloads do at the moment.
func (m *Manager) Activity(ctx context.Context) (Activity, error) {
	a := Activity{Held: m.hoursClosed.Load()}
	if gov := m.GetResourceGovernor(); gov != nil {
		used := gov.Snapshot()
		a.Running = used.ActiveTransfers > 0 || used.ActiveAnalysis > 0
	}
	var err error
	if a.Queued, err = m.repo.CountByStatus(ctx, StatusQueued); err != nil {
		return a, err
	}
	a.Paused, err = m.repo.CountByStatus(ctx, StatusPaused)
	return a, err
}
