package job

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"time"
)

// interruptedSaving is a finished file that was not in its folder yet, or not stored as completed, when GoDownloader ended.
type interruptedSaving struct {
	rec    *FinalizationRecord
	status JobStatus // of the job at the start
}

// deferSaving leaves the saving of j to the time after the start.
func (m *Manager) deferSaving(j *Job, rec *FinalizationRecord) {
	m.saveLater[j.ID] = interruptedSaving{rec: rec, status: j.Status}
	if engineObservable(j.Status) {
		m.addActive(j)
	}
}

// continueSaving finishes the interrupted saving of one job. It returns false when that has to be tried again.
func (m *Manager) continueSaving(ctx context.Context, jobID string, saving interruptedSaving) bool {
	stateLock := m.jobStateLock(jobID)
	stateLock.Lock()
	defer stateLock.Unlock()
	j, err := m.repo.GetByID(ctx, jobID)
	if err != nil {
		log.Printf("recovery: the saving of job %s does not go on yet: %v", jobID, err)
		return false
	}
	if j == nil {
		return true // deleted, and its record with it
	}
	if j.Status != saving.status && j.Status != StatusCompleted { // the user was faster
		return m.execRepo.UpdateFinalizationPhase(ctx, saving.rec.ID, FinalizationPhaseFailed, "job state changed before the file was saved") == nil
	}
	if fileExists(saving.rec.StagingPath) {
		m.announceSaving(j, saving.rec.StagingPath)
	}
	m.reconcileFinalizationRecord(ctx, saving.rec, nil)
	rec, err := m.execRepo.GetFinalizationByJobID(ctx, jobID)
	if err != nil {
		return false
	}
	return rec == nil || rec.ID != saving.rec.ID || rec.Phase == FinalizationPhaseComplete || rec.Phase == FinalizationPhaseFailed
}

// completeSavedDownloads completes downloads whose file was already saved but which are stored as unfinished. Up to
// 0.9.2 the network reconciler could put a finished job back to "downloading" for good, and the next start of that
// version made it "failed". The record of the saved file is only closed after the job was completed, so it proves that
// nothing has to be downloaded again. If the file is gone, the job is left as it is, to the normal recovery or a retry.
func (m *Manager) completeSavedDownloads(ctx context.Context) {
	if m.execRepo == nil {
		return
	}
	jobs, err := m.repo.List(ctx)
	if err != nil {
		log.Printf("recovery: the downloads could not be checked for saved files: %v", err)
		return
	}
	for i := range jobs {
		j := &jobs[i]
		if j.Type == TypeTorrent || j.Status == StatusCompleted || j.Status == StatusCancelled {
			continue
		}
		rec, err := m.execRepo.GetFinalizationByJobID(ctx, j.ID)
		if err != nil || rec == nil || rec.Phase != FinalizationPhaseComplete {
			continue
		}
		file, err := os.Stat(rec.DestinationPath)
		if err != nil || !file.Mode().IsRegular() || (rec.ExpectedSize > 0 && file.Size() != rec.ExpectedSize) {
			continue
		}
		was := j.Status
		j.Status = StatusCompleted
		j.Error = ""
		j.FinalPath = rec.DestinationPath
		j.Name = filepath.Base(rec.DestinationPath)
		j.TotalBytes = file.Size()
		j.CompletedBytes = file.Size()
		j.Progress = 100
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if won, err := m.saveIfStatus(ctx, j, was); err != nil || !won {
			log.Printf("recovery: finished job %s could not be completed: %v", j.ID, err)
			continue
		}
		log.Printf("recovery: job %s was stored as %s although its file is saved; completed", j.ID, was)
		m.publish(EventJobCompleted, j)
		m.cleanupTerminalEngineState(j)
		if m.storageService != nil && j.WorkDir != "" {
			if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
				log.Printf("recovery: cleanup of the work folder of job %s: %v", j.ID, err)
			}
		}
	}
}
