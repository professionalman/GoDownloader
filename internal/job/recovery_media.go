package job

import (
	"context"
	"log"
	"time"

	"downloader/internal/storage"
)

// maxVideoStarts is how often a video is started before a restart of GoDownloader no longer starts it again by itself. It
// ends a loop in which the video is what makes GoDownloader or the PC crash.
const maxVideoStarts = 10

// requeueInterruptedMedia queues a video again that was downloading when GoDownloader ended. The download program ended with
// it. When GoDownloader closed in order, the video continues with the files that are there; after a crash it starts from the
// beginning, in the format the user chose. It returns false when that is not possible.
func (m *Manager) requeueInterruptedMedia(ctx context.Context, j *Job, summary *RecoverySummary) bool {
	if j.MediaInfo == nil || j.MediaInfo.SelectedFmt == "" || j.WorkDir == "" || m.queueRepo == nil || m.execRepo == nil {
		return false
	}
	action := QueueActionResume
	if !storage.WorkDirSealed(j.WorkDir, j.ID) {
		action = QueueActionStart
		latest, err := m.execRepo.GetLatestExecution(ctx, j.ID)
		if err != nil || latest == nil || latest.AttemptNumber >= maxVideoStarts {
			log.Printf("recovery: media job %s is not started again (last start %+v, %v)", j.ID, latest, err)
			return false
		}
		if err := storage.EmptyWorkDir(j.WorkDir, j.ID); err != nil {
			log.Printf("recovery: the work folder of media job %s could not be emptied: %v", j.ID, err)
			return false
		}
	}
	// The queue entry comes first: a queued job without one would wait for ever, an entry without a queued job is ignored.
	if err := m.enqueueJob(ctx, j, action); err != nil {
		log.Printf("recovery: media job %s could not be queued again: %v", j.ID, err)
		return false
	}
	queued := *j
	queued.Status = StatusQueued
	queued.Error = ""
	queued.SpeedBytesPerSecond, queued.ETASeconds = 0, 0
	if action == QueueActionStart {
		queued.EngineID, queued.CompletedBytes, queued.Progress = "", 0, 0
	}
	queued.UpdatedAt = time.Now()
	won, err := m.saveIfStatus(ctx, &queued, j.Status)
	if err != nil {
		log.Printf("recovery: media job %s could not be queued again: %v", j.ID, err)
		return false
	}
	if !won {
		log.Printf("recovery: media job %s changed meanwhile and is left as it is", j.ID)
		return true
	}
	log.Printf("recovery: media job %s was interrupted and is queued again (%s)", j.ID, action)
	m.publish(EventJobUpdated, &queued)
	if summary != nil {
		summary.RequeuedMediaJobs++
	}
	return true
}
