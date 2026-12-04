package job

import (
	"context"
	"log"

	"downloader/internal/networkpolicy"
)

// OBS-11: Retry of a torrent re-acquires its metadata, which used to end in AWAITING_SELECTION every time, so the
// user had to pick the same files and seeding policy again. When the torrent had been started before (the user
// confirmed a selection and it was dispatched at least once), Retry now reuses that confirmed choice and goes straight
// back to the queue. The saved choice is only applied when the re-acquired file list is identical (same indices,
// paths and sizes); otherwise, or when anything fails, the job stays in AWAITING_SELECTION as before.

// savedTorrentChoice is the confirmed selection of a torrent job, captured before Retry re-acquires metadata.
type savedTorrentChoice struct {
	files  []TorrentFileRecord
	policy networkpolicy.SeedingPolicy
}

// captureTorrentChoiceForRetry returns the confirmed choice of j, or nil when j was never started or the saved
// choice is incomplete (then Retry asks for a selection as before).
func (m *Manager) captureTorrentChoiceForRetry(ctx context.Context, j *Job) *savedTorrentChoice {
	if m.torrentRepo == nil || m.execRepo == nil {
		return nil
	}
	// A dispatch attempt exists only after the user confirmed a selection (StartTorrentWithPolicy).
	exec, err := m.execRepo.GetLatestExecution(ctx, j.ID)
	if err != nil || exec == nil {
		return nil
	}
	rec, err := m.torrentRepo.GetTorrentJob(ctx, j.ID)
	if err != nil || rec == nil {
		return nil
	}
	files, err := m.torrentRepo.GetTorrentFiles(ctx, j.ID)
	if err != nil || len(files) == 0 {
		return nil
	}
	anySelected := false
	for _, f := range files {
		if f.Selected {
			anySelected = true
			break
		}
	}
	if !anySelected {
		return nil
	}
	if networkpolicy.ValidateSeeding(rec.SeedingPolicy) != nil {
		return nil
	}
	return &savedTorrentChoice{files: append([]TorrentFileRecord(nil), files...), policy: rec.SeedingPolicy}
}

// restartTorrentWithSavedChoice starts jobID (now AWAITING_SELECTION after re-acquired metadata) with the choice
// confirmed before the retry, when the file list is unchanged. Any mismatch or error leaves the selection to the user.
func (m *Manager) restartTorrentWithSavedChoice(ctx context.Context, jobID string, choice *savedTorrentChoice) {
	current, err := m.torrentRepo.GetTorrentFiles(ctx, jobID)
	if err != nil || !sameTorrentFileList(choice.files, current) {
		log.Printf("retry: torrent job %s file list changed or unreadable (%v); asking for a new file selection", jobID, err)
		return
	}
	selections := make([]TorrentFileSelection, 0, len(choice.files))
	for _, f := range choice.files {
		priority := TorrentFilePriority(f.Priority)
		if !f.Selected {
			priority = PrioritySkip
		} else if priority == "" || priority == PrioritySkip {
			priority = PriorityNormal
		}
		selections = append(selections, TorrentFileSelection{Index: f.FileIndex, Priority: priority})
	}
	if _, err := m.StartTorrentWithPolicy(ctx, jobID, selections, choice.policy); err != nil {
		log.Printf("retry: torrent job %s could not reuse its previous file selection: %v; asking for a new selection", jobID, err)
		return
	}
	log.Printf("retry: torrent job %s restarted with its previous file selection and seeding policy", jobID)
}

// sameTorrentFileList reports whether two file lists have the same files at the same indices.
func sameTorrentFileList(a, b []TorrentFileRecord) bool {
	if len(a) != len(b) {
		return false
	}
	byIndex := make(map[int]TorrentFileRecord, len(b))
	for _, f := range b {
		byIndex[f.FileIndex] = f
	}
	for _, f := range a {
		g, ok := byIndex[f.FileIndex]
		if !ok || g.Path != f.Path || g.Size != f.Size {
			return false
		}
	}
	return true
}
