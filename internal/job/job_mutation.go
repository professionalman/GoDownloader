package job

import (
	"context"
	"sync"
	"time"
)

// Several parts of the program change the same stored job: the progress monitor, the scheduler, the network reconciler
// and the user. A whole row is only ever written from a copy that was read, or refreshed, while the job's state lock is
// held, and only while the stored status is still the expected one. So no writer brings back what another one changed.

var (
	errJobBusy    = &AppError{Code: ErrInvalidJobState, Message: "The file is being saved. Try again in a moment."}
	errJobChanged = &AppError{Code: ErrInvalidJobState, Message: "The download changed in the meantime. Try again."}
)

const (
	// userActionWait is how long a user's change waits for a job whose state is being written. Only publishing the
	// finished file (a copy to another drive) holds the lock longer.
	userActionWait = 2 * time.Second
	// maxMutationAttempts bounds how often a change is repeated on a row whose status changed in between.
	maxMutationAttempts = 3
)

// lockJobState takes the job's state lock, trying for up to wait (0 = one try). It returns errJobBusy when the lock
// stays taken. The caller unlocks the returned lock and must not call an engine while holding it.
func (m *Manager) lockJobState(ctx context.Context, id string, wait time.Duration) (*sync.Mutex, error) {
	lock := m.jobStateLock(id)
	for deadline := time.Now().Add(wait); !lock.TryLock(); {
		if !time.Now().Before(deadline) {
			return nil, errJobBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return lock, nil
}

// mutateJob changes single fields of a stored job. change gets the current row, sets only the fields it is about and
// reports whether there is something to write; it can run more than once.
func (m *Manager) mutateJob(ctx context.Context, id string, wait time.Duration, change func(*Job) (bool, error)) (*Job, error) {
	lock, err := m.lockJobState(ctx, id, wait)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	return m.mutateJobLocked(ctx, id, change)
}

// mutateJobLocked is mutateJob for a caller that holds the job's state lock.
func (m *Manager) mutateJobLocked(ctx context.Context, id string, change func(*Job) (bool, error)) (*Job, error) {
	for attempt := 0; attempt < maxMutationAttempts; attempt++ {
		j, err := m.getJobOrError(ctx, id)
		if err != nil {
			return nil, err
		}
		status := j.Status
		write, err := change(j)
		if err != nil {
			return nil, err
		}
		if !write {
			return j, nil
		}
		won, err := m.repo.UpdateIfStatus(ctx, j, status)
		if err != nil {
			return nil, err
		}
		if won {
			m.copyUserSettingsToActive(j)
			return j, nil
		}
	}
	return nil, errJobChanged
}

// transitionJob moves a job from the state the caller decided on to another one and announces it. A job that left that
// state meanwhile stays as it is.
func (m *Manager) transitionJob(ctx context.Context, id string, from JobStatus, change func(*Job)) (*Job, error) {
	lock, err := m.lockJobState(ctx, id, userActionWait)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	j, err := m.mutateJobLocked(ctx, id, func(j *Job) (bool, error) {
		if j.Status != from {
			return false, errJobChanged
		}
		change(j)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	m.publish(EventJobUpdated, j)
	return j, nil
}

// copyUserSettings copies what the user can change while a job runs.
func copyUserSettings(dst, src *Job) {
	dst.Priority = src.Priority
	dst.NetworkPolicy = src.NetworkPolicy
	dst.EffectiveDownloadLimitBytesPerSecond = src.EffectiveDownloadLimitBytesPerSecond
	dst.EffectiveUploadLimitBytesPerSecond = src.EffectiveUploadLimitBytesPerSecond
}

func (m *Manager) copyUserSettingsToActive(j *Job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if active := m.activeJobs[j.ID]; active != nil {
		updated := *active
		copyUserSettings(&updated, j)
		updated.NetworkReconcilePending = j.NetworkReconcilePending
		m.activeJobs[j.ID] = &updated
	}
}

// refreshFromActive brings a snapshot of a running job up to date with the changes the user made since it was taken.
// The caller holds the job's state lock.
func (m *Manager) refreshFromActive(j *Job) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	active := m.activeJobs[j.ID]
	if active == nil {
		return
	}
	current := cloneJobSeedingState(active)
	copyUserSettings(j, &current)
	j.NetworkReconcilePending = current.NetworkReconcilePending
	j.SeedingPolicy = current.SeedingPolicy
	j.SeedAfterComplete = current.SeedAfterComplete
	j.SeedingStartedAt = current.SeedingStartedAt
	j.SeedingStopReason = current.SeedingStopReason
	j.CustomTrackers = current.CustomTrackers
}

// saveIfStatus writes a job that was read some time ago while its stored status is still expected. Limits and priority
// changed since then are kept.
func (m *Manager) saveIfStatus(ctx context.Context, j *Job, expected JobStatus) (bool, error) {
	lock := m.jobStateLock(j.ID)
	lock.Lock()
	defer lock.Unlock()
	return saveKeepingUserSettings(ctx, m.repo, j, expected)
}

// saveKeepingUserSettings is saveIfStatus for a caller that holds the job's state lock.
func saveKeepingUserSettings(ctx context.Context, repo IJobRepository, j *Job, expected JobStatus) (bool, error) {
	stored, err := repo.GetByID(ctx, j.ID)
	if err != nil {
		return false, err
	}
	if stored == nil || stored.Status != expected {
		return false, nil
	}
	copyUserSettings(j, stored)
	return repo.UpdateIfStatus(ctx, j, expected)
}
