package job

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"downloader/internal/storage"

	"github.com/google/uuid"
)

// validateArtifactFile checks whether an artifact exists at filePath and satisfies size and digest requirements. A file of
// unknown size (0) may only be empty with allowEmpty.
func validateArtifactFile(filePath string, expectedSize int64, expectedDigest string, allowEmpty bool) bool {
	if filePath == "" {
		return false
	}
	fi, err := os.Stat(filePath)
	if err != nil {
		return false
	}
	if fi.IsDir() {
		return false
	}
	if expectedSize > 0 {
		if fi.Size() != expectedSize {
			return false
		}
	} else if fi.Size() <= 0 && !allowEmpty {
		return false
	}

	if expectedDigest != "" {
		f, err := os.Open(filePath)
		if err != nil {
			return false
		}
		defer f.Close()

		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return false
		}
		sum := hex.EncodeToString(h.Sum(nil))
		normalizedExpected := strings.TrimPrefix(strings.ToLower(expectedDigest), "sha256:")
		if !strings.EqualFold(sum, normalizedExpected) {
			return false
		}
	}

	return true
}

// acceptsEmpty reports whether an empty file is a valid result for j: some files on the web are empty, a video never is.
func acceptsEmpty(j *Job) bool { return j.Type == TypeDownload }

// fileExists checks whether a non-directory file exists at filePath.
func fileExists(filePath string) bool {
	if filePath == "" {
		return false
	}
	fi, err := os.Stat(filePath)
	return err == nil && !fi.IsDir()
}

// sameContent reports whether two files have the same content.
func sameContent(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA != nil || errB != nil || infoA.Size() != infoB.Size() {
		return false
	}
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	bufA, bufB := make([]byte, 1<<20), make([]byte, 1<<20)
	for {
		n, errA := io.ReadFull(fa, bufA)
		m, errB := io.ReadFull(fb, bufB)
		if !bytes.Equal(bufA[:n], bufB[:m]) {
			return false
		}
		if errA != nil || errB != nil {
			return isEOF(errA) && isEOF(errB)
		}
	}
}

func isEOF(err error) bool { return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) }

// findRenamedArtifact searches destDir for collision-renamed candidates matching expectedSize and expectedDigest.
// Invariant: An artifact path that was NOT durably recorded before the crash must not be adopted
// solely because its filename matches the collision naming pattern and its size matches ExpectedSize.
// Reconnection is permitted ONLY when ExpectedDigest is non-empty and cryptographically verified.
func findRenamedArtifact(destDir, originalDestPath string, expectedSize int64, expectedDigest string) (string, bool) {
	if expectedDigest == "" {
		return "", false
	}

	filename := filepath.Base(originalDestPath)
	base, ext := storage.SplitFilenameExt(filename)

	cleanBase := base
	if idx := strings.LastIndex(base, " ("); idx != -1 && strings.HasSuffix(base, ")") {
		numStr := base[idx+2 : len(base)-1]
		isDigits := true
		for _, r := range numStr {
			if r < '0' || r > '9' {
				isDigits = false
				break
			}
		}
		if isDigits && len(numStr) > 0 {
			cleanBase = base[:idx]
		}
	}

	for counter := 1; counter <= 1000; counter++ {
		candidate := fmt.Sprintf("%s (%d)%s", cleanBase, counter, ext)
		candPath := filepath.Join(destDir, candidate)
		if fileExists(candPath) && validateArtifactFile(candPath, expectedSize, expectedDigest, false) {
			return candPath, true
		}
	}
	return "", false
}

// isStagedDirect reports whether j is a direct (aria2) download that writes into its Job-owned work directory and is
// published by journaled finalization (D-6). Direct Jobs without a work directory are legacy Jobs that still write
// in place; they are finalized as before.
func isStagedDirect(j *Job) bool {
	return j != nil && j.Type == TypeDownload && j.WorkDir != ""
}

// engineExecDir is the directory an engine writes into for j: the Job-owned work directory for media and staged
// direct downloads, otherwise the destination directory.
func engineExecDir(j *Job, targetDir string) string {
	if j != nil && j.WorkDir != "" && (j.Type == TypeMedia || j.Type == TypeDownload) {
		return j.WorkDir
	}
	return targetDir
}

// fallbackExecDir is engineExecDir for the scheduler-less start paths (test doubles): it also writes the work
// directory's ownership marker, which the scheduler path does in dispatchQueuedJob.
func (m *Manager) fallbackExecDir(ctx context.Context, j *Job) string {
	dir := engineExecDir(j, m.downloadDir)
	if dir == j.WorkDir && m.storageService != nil {
		if err := m.storageService.PrepareWorkDir(ctx, j.ID, j.WorkDir); err != nil {
			log.Printf("fallbackExecDir: prepare workdir failed for job %s: %v", j.ID, err)
		}
	}
	return dir
}

// stagedOutputFile validates that an engine-reported output path is a regular file inside workDir and returns its
// size. Containment is what ties the artifact to its Job: nothing outside the Job's work directory is ever published.
func stagedOutputFile(workDir, outputPath string) (int64, error) {
	if outputPath == "" {
		return 0, fmt.Errorf("engine did not report an output path")
	}
	rel, err := filepath.Rel(filepath.Clean(workDir), filepath.Clean(outputPath))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return 0, fmt.Errorf("output path %s is outside the job work directory", outputPath)
	}
	fi, err := os.Lstat(outputPath)
	if err != nil {
		return 0, fmt.Errorf("output path %s is not accessible: %v", outputPath, err)
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("output path %s is not a regular file", outputPath)
	}
	return fi.Size(), nil
}

// cleanupStagedDirectWorkDir removes a staged direct Job's work directory after the Job became terminal (cancelled).
// aria2 releases its file handles asynchronously after forceRemove, so a locked file is retried briefly; anything
// left is reclaimed by the marker-validated startup cleanup.
func (m *Manager) cleanupStagedDirectWorkDir(ctx context.Context, j *Job) {
	if m.storageService == nil || !isStagedDirect(j) {
		return
	}
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		// Remove the Job's files while the ownership marker still exists: RemoveAll would delete the marker
		// (".godownloader-workdir" sorts first) and then stop at a still-locked file, leaving an unmarked directory
		// that no cleanup may touch.
		if err = removeWorkDirFilesKeepingMarker(j.ID, j.WorkDir); err == nil {
			if err = m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err == nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
	log.Printf("cleanupStagedDirectWorkDir: work directory of job %s not removed yet (startup cleanup will retry): %v", j.ID, err)
}

// removeWorkDirFilesKeepingMarker deletes every entry of a marker-validated work directory except the marker itself.
func removeWorkDirFilesKeepingMarker(jobID, workDir string) error {
	entries, err := os.ReadDir(workDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := storage.ValidateWorkDirMarker(workDir, jobID); err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == storage.WorkDirMarkerFilename {
			continue
		}
		if err := os.RemoveAll(filepath.Join(workDir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// failJobWithReason marks a job as FAILED with the given reason, updates DB, cleans up active state, and kicks scheduler.
// The write is conditional on the state j was observed in, so it cannot overwrite a cancellation or another
// transition that committed after the observation (startup recovery passes a freshly read row, so it is unaffected).
func (m *Manager) failJobWithReason(ctx context.Context, j *Job, reason string) {
	observed := j.Status
	j.Status = StatusFailed
	j.Error = reason
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = time.Now()
	won, updateErr := m.persistObservedState(ctx, j, observed)
	if updateErr != nil {
		log.Printf("failJobWithReason: failed to persist FAILED status for job %s: %v", j.ID, updateErr)
		return
	}
	if !won {
		log.Printf("failJobWithReason: job %s left %s concurrently; FAILED not persisted", j.ID, observed)
		return
	}
	m.removeActive(j.ID)
	m.publish(EventJobFailed, j)
	m.cleanupTerminalEngineState(j)
	if m.scheduler != nil {
		m.scheduler.Kick()
	}
}

// Reasons for a download that finished, but whose file is not there. They are shown to the user.
const (
	errFileUnusable = "The downloaded file is empty or incomplete. Retry downloads it again."
	errFileGone     = "The downloaded file was not found after the restart. Retry downloads it again."
)

// failSaving ends a job whose finished file could not be moved to its folder. The built-in engine finds the finished file
// again and saves it without another download. aria2 cannot: it would load the file again, under a second name next to this
// one, so the file is removed.
func (m *Manager) failSaving(ctx context.Context, j *Job, err error) {
	what, retry := "file", "Retry saves it without downloading again."
	if j.Type == TypeMedia {
		what = "video"
	}
	if j.Type == TypeMedia || j.Engine != string(EngineFamilyNativeHTTP) {
		retry = "Retry downloads it again."
	}
	if isStagedDirect(j) && j.Engine != string(EngineFamilyNativeHTTP) {
		if cleanErr := removeWorkDirFilesKeepingMarker(j.ID, j.WorkDir); cleanErr != nil {
			log.Printf("failSaving: the unsaved file of job %s stays in its work folder: %v", j.ID, cleanErr)
		} else {
			j.CompletedBytes, j.Progress = 0, 0
		}
	}
	m.failJobWithReason(ctx, j, fmt.Sprintf("The %s is downloaded, but it could not be saved to %s: %s. %s", what, j.DestinationDir, storage.Reason(err), retry))
}

// driveAwareStorage is a storage service that knows which folders are on the same drive.
type driveAwareStorage interface {
	PreflightStaged(ctx context.Context, jobID, destinationDir, workDir string, totalBytes int64) error
	NeedsCopy(srcPath, destinationDir string) bool
}

var _ driveAwareStorage = (*storage.StorageService)(nil)

// announceSaving tells the user that a finished file is being copied to another drive, which can take minutes. The text is
// only shown, never stored.
func (m *Manager) announceSaving(j *Job, srcFile string) {
	if s, ok := m.storageService.(driveAwareStorage); ok && s.NeedsCopy(srcFile, j.DestinationDir) {
		saving := *j
		saving.Error = fmt.Sprintf("Saving the file to %s...", j.DestinationDir)
		m.publishProgress(&saving)
	}
}

func markFromWeb(j *Job, path string) {
	if err := storage.MarkFromWeb(path, j.Source); err != nil {
		log.Printf("the file of job %s could not be marked as coming from the internet: %v", j.ID, err)
	}
}

// preflight checks the free space for j before it starts.
func (m *Manager) preflight(ctx context.Context, j *Job, targetDir string, total, completed int64) error {
	staged, ok := m.storageService.(driveAwareStorage)
	if ok && j.WorkDir != "" && j.Type != TypeTorrent {
		return staged.PreflightStaged(ctx, j.ID, targetDir, j.WorkDir, total)
	}
	return m.storageService.Preflight(ctx, targetDir, j.WorkDir, total, completed)
}

// shownError is the text of err for the user.
func shownError(err error) string {
	if text := storage.UserText(err); text != "" {
		return text
	}
	return err.Error()
}

// finalizeMediaArtifact orchestrates durable journaled finalization of a completed staged artifact: media downloads
// and, since D-6, staged direct (aria2) downloads. srcFile must lie inside the Job's work directory.
func (m *Manager) finalizeMediaArtifact(ctx context.Context, j *Job, srcFile string, expectedSize int64) {
	m.publishArtifact(ctx, j, srcFile, expectedSize, nil)
}

// savingTurn is what saveFinished has prepared for a file: the reserved folder, and the record that keeps the file from
// being downloaded again when GoDownloader ends before its turn (or nil).
type savingTurn struct {
	unlockFolder func()
	rec          *FinalizationRecord
}

func (m *Manager) newFinalizationRecord(ctx context.Context, j *Job, srcFile, targetPath string, size int64) *FinalizationRecord {
	rec := &FinalizationRecord{
		ID:              uuid.New().String(),
		JobID:           j.ID,
		StagingPath:     srcFile,
		DestinationPath: targetPath,
		ExpectedSize:    size,
		ConflictPolicy:  string(j.ConflictPolicy),
		Phase:           FinalizationPhasePrepared,
		CleanupPath:     j.WorkDir,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if latest, err := m.execRepo.GetLatestExecution(ctx, j.ID); err == nil && latest != nil {
		rec.ExecutionID = latest.ID
	}
	return rec
}

// noteFinished records the finished file of j before it waits for its folder. The built-in engine finds its file again
// after a restart; for the others only this record says that the file is complete.
func (m *Manager) noteFinished(ctx context.Context, j *Job, status *EngineStatus) *FinalizationRecord {
	if m.execRepo == nil || j.FinalPath != "" || j.Engine == string(EngineFamilyNativeHTTP) {
		return nil
	}
	size, err := stagedOutputFile(j.WorkDir, status.OutputPath)
	if err != nil {
		return nil // reported when the file is saved
	}
	rec := m.newFinalizationRecord(ctx, j, status.OutputPath, filepath.Join(j.DestinationDir, filepath.Base(status.OutputPath)), size)
	if err := m.execRepo.SaveFinalizationRecord(ctx, rec); err != nil {
		log.Printf("noteFinished: the finished file of job %s could not be recorded: %v", j.ID, err)
		return nil
	}
	return rec
}

// closeUnused ends a record of noteFinished whose file was not moved after all.
func (m *Manager) closeUnused(ctx context.Context, rec *FinalizationRecord) {
	if rec != nil && rec.Phase == FinalizationPhasePrepared {
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "the file was not saved")
	}
}

// recordOfSavedFile returns the open record of the file that j was saved to, or nil.
func (m *Manager) recordOfSavedFile(ctx context.Context, j *Job) *FinalizationRecord {
	if m.execRepo == nil {
		return nil
	}
	rec, err := m.execRepo.GetFinalizationByJobID(ctx, j.ID)
	if err != nil || rec == nil || rec.DestinationPath != j.FinalPath || rec.Phase == FinalizationPhaseComplete || rec.Phase == FinalizationPhaseFailed {
		return nil
	}
	return rec
}

// forgetEarlierFile clears j.FinalPath when it is the file of an earlier attempt, for example of a video whose subtitles
// could not be saved. Otherwise the file of this attempt would count as saved already, and be removed with the work folder.
// j.FinalPath belongs to this attempt when the file was moved there from the place that the engine names.
func (m *Manager) forgetEarlierFile(ctx context.Context, j *Job, status *EngineStatus) {
	if j.FinalPath == "" || j.WorkDir == "" || (j.Type != TypeMedia && !isStagedDirect(j)) || !fileExists(status.OutputPath) {
		return
	}
	if rec := m.recordOfSavedFile(ctx, j); rec == nil || rec.StagingPath != status.OutputPath {
		j.FinalPath = ""
	}
}

// publishArtifact is finalizeMediaArtifact for a caller that may have prepared it already; turn can be nil.
func (m *Manager) publishArtifact(ctx context.Context, j *Job, srcFile string, expectedSize int64, turn *savingTurn) {
	// observed is the live state the completion observation was made in; the COMPLETED commit is conditional on it.
	observed := j.Status
	// Checked before the file is moved: Retry must not find an unusable file in the destination.
	if !validateArtifactFile(srcFile, expectedSize, "", acceptsEmpty(j)) {
		log.Printf("finalizeMediaArtifact: job %s: %s is not usable (expected %d bytes)", j.ID, srcFile, expectedSize)
		m.failJobWithReason(ctx, j, errFileUnusable)
		return
	}
	// Held from the choice of the name through the journal to the move: a second job with the same file name chooses after
	// the first file is there. A file that another program creates in between is not replaced (see below).
	if turn == nil {
		m.announceSaving(j, srcFile)
		turn = &savingTurn{unlockFolder: storage.LockFolder(j.DestinationDir)}
		defer turn.unlockFolder()
	}
	targetPath := filepath.Join(j.DestinationDir, filepath.Base(srcFile))
	if m.storageService != nil {
		resolved, err := m.storageService.ResolveFinalPath(srcFile, j.DestinationDir, storage.FilenameConflictPolicy(j.ConflictPolicy))
		if err != nil {
			log.Printf("finalizeMediaArtifact: resolve final path failed for job %s: %v", j.ID, err)
			m.failSaving(ctx, j, err)
			return
		}
		targetPath = resolved
	}

	rec := turn.rec
	if m.execRepo != nil && (rec == nil || rec.DestinationPath != targetPath) {
		if rec == nil {
			rec = m.newFinalizationRecord(ctx, j, srcFile, targetPath, expectedSize)
		}
		rec.DestinationPath = targetPath
		if err := m.execRepo.SaveFinalizationRecord(ctx, rec); err != nil {
			log.Printf("finalizeMediaArtifact: failed to save prepared finalization record for job %s: %v", j.ID, err)
		}
	}

	if rec != nil && m.execRepo != nil {
		rec.Phase = FinalizationPhaseInProgress
		rec.UpdatedAt = time.Now()
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseInProgress, "")
	}

	// Invariant: The path durably recorded in the journal before source-removing filesystem mutation
	// is the exact path targeted by that mutation. Move to targetPath without re-running conflict resolution.
	allowOverwrite := storage.FilenameConflictPolicy(j.ConflictPolicy) == storage.ConflictPolicyOverwrite
	var finErr error
	if m.storageService != nil {
		finErr = m.storageService.FinalizeFileToPath(ctx, srcFile, targetPath, allowOverwrite)
	} else {
		finErr = storage.MoveOrCopyFileExact(srcFile, targetPath, allowOverwrite)
	}
	turn.unlockFolder()

	if finErr != nil {
		log.Printf("finalizeMediaArtifact: media finalization failed for job %s: %v", j.ID, finErr)
		if rec != nil && m.execRepo != nil {
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, finErr.Error())
		}
		m.failSaving(ctx, j, finErr)
		return
	}

	finalPath := targetPath

	if !validateArtifactFile(finalPath, expectedSize, "", acceptsEmpty(j)) {
		valErr := fmt.Sprintf("finalized file validation failed for job %s at %s", j.ID, finalPath)
		log.Printf("finalizeMediaArtifact: %s", valErr)
		if rec != nil && m.execRepo != nil {
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, valErr)
		}
		m.failJobWithReason(ctx, j, errFileUnusable)
		return
	}
	markFromWeb(j, finalPath)

	if rec != nil && m.execRepo != nil {
		rec.Phase = FinalizationPhaseValidated
		rec.UpdatedAt = time.Now()
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseValidated, "")
	}

	j.FinalPath = finalPath
	j.Name = filepath.Base(finalPath)
	m.updateActiveJobFinalization(j.ID, j.FinalPath, j.Name)

	if subErr := m.finalizeMediaSubtitles(ctx, j, srcFile); subErr != nil {
		log.Printf("finalizeMediaArtifact: subtitle finalization failed for job %s: %v", j.ID, subErr)
		if rec != nil && m.execRepo != nil {
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, subErr.Error())
		}
		m.failJobWithReason(ctx, j, fmt.Sprintf("The video is saved in %s, but its subtitles could not be saved: %s. Retry downloads both again.", j.DestinationDir, storage.Reason(subErr)))
		return
	}
	m.commitPublished(ctx, j, rec, expectedSize, observed)
}

// commitPublished stores j as completed after its file was moved to j.FinalPath, and removes what is no longer needed. When
// it cannot be stored, the record stays open: the monitor tries again, or the next start does.
func (m *Manager) commitPublished(ctx context.Context, j *Job, rec *FinalizationRecord, size int64, observed JobStatus) {
	j.Name = filepath.Base(j.FinalPath)
	if size > 0 {
		j.TotalBytes = size
		j.CompletedBytes = size
	}
	j.Status = StatusCompleted
	j.Error = ""
	j.Progress = 100
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = time.Now()
	won, err := m.persistObservedState(ctx, j, observed)
	if err != nil {
		log.Printf("finalizeMediaArtifact: failed to update job %s to COMPLETED: %v", j.ID, err)
		return
	}
	if !won {
		// Another transition (e.g. a pause or delete that does not take the job state lock) committed first; it
		// stays authoritative. The validated artifact remains at its final path and the journal records the outcome.
		log.Printf("finalizeMediaArtifact: job %s left %s concurrently; COMPLETED not persisted", j.ID, observed)
		if rec != nil && m.execRepo != nil {
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "job state changed before commit")
		}
		return
	}

	if rec != nil && m.execRepo != nil {
		rec.Phase = FinalizationPhaseDBCommitted
		rec.UpdatedAt = time.Now()
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseDBCommitted, "")
	}

	m.removeActive(j.ID)
	m.publish(EventJobCompleted, j)
	m.cleanupTerminalEngineState(j)

	if rec != nil && m.execRepo != nil {
		rec.Phase = FinalizationPhaseCleanupPending
		rec.UpdatedAt = time.Now()
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseCleanupPending, "")
	}

	if m.storageService != nil && j.WorkDir != "" {
		if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
			log.Printf("finalizeMediaArtifact: cleanup workdir error for completed job %s: %v", j.ID, err)
		}
	}

	if rec != nil && m.execRepo != nil {
		if err := m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseComplete, ""); err != nil {
			log.Printf("finalizeMediaArtifact: failed to update finalization phase to COMPLETE for job %s: %v", j.ID, err)
		} else {
			rec.Phase = FinalizationPhaseComplete
			rec.UpdatedAt = time.Now()
			now := time.Now()
			rec.CompletedAt = &now
		}
	}

	if m.scheduler != nil {
		m.scheduler.Kick()
	}
}

// reconcileFinalizationJournal queries pending finalization records and recovers each towards completion.
func (m *Manager) reconcileFinalizationJournal(ctx context.Context, summary *RecoverySummary) {
	if m.execRepo == nil {
		return
	}

	pending, err := m.execRepo.GetPendingFinalizations(ctx)
	if err != nil {
		log.Printf("reconcileFinalizationJournal: failed to query pending finalizations: %v", err)
		return
	}

	if len(pending) == 0 {
		return
	}

	log.Printf("reconcileFinalizationJournal: found %d pending finalization records to reconcile", len(pending))

	for i := range pending {
		rec := &pending[i]
		m.reconcileFinalizationRecord(ctx, rec, summary)
	}
}

// reconcileFinalizationRecord resolves a single finalization journal entry according to disk and DB state.
func (m *Manager) reconcileFinalizationRecord(ctx context.Context, rec *FinalizationRecord, summary *RecoverySummary) {
	if rec.Phase == FinalizationPhaseComplete || rec.Phase == FinalizationPhaseFailed {
		return
	}

	j, err := m.repo.GetByID(ctx, rec.JobID)
	if err != nil || j == nil {
		log.Printf("reconcileFinalizationRecord: job %s not found for record %s: %v", rec.JobID, rec.ID, err)
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "job not found")
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
		}
		return
	}

	saved := rec.Phase == FinalizationPhaseDBCommitted || rec.Phase == FinalizationPhaseCleanupPending
	switch {
	case j.Status == StatusCancelled && !saved: // cancelled while the file waited for its turn
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "job was cancelled")
		return
	case j.Status == StatusCompleted && !saved: // only this record was not closed; the user may have moved the file since
		_ = m.executeCleanupAndComplete(ctx, j, rec, summary)
		return
	}

	srcExists := fileExists(rec.StagingPath)
	if srcExists && !saved && m.saveLater != nil {
		if s, ok := m.storageService.(driveAwareStorage); ok && s.NeedsCopy(rec.StagingPath, j.DestinationDir) {
			m.deferSaving(j, rec)
			return
		}
	}
	dstExists := fileExists(rec.DestinationPath)
	dstValid := dstExists && validateArtifactFile(rec.DestinationPath, rec.ExpectedSize, rec.ExpectedDigest, acceptsEmpty(j))

	switch rec.Phase {
	case FinalizationPhasePrepared:
		if srcExists {
			m.resumeFinalizationFromSource(ctx, j, rec, summary)
		} else if dstValid && rec.ExpectedDigest != "" {
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseValidated, "")
			rec.Phase = FinalizationPhaseValidated
			m.commitAndCleanupFinalization(ctx, j, rec, summary)
		} else {
			log.Printf("reconcileFinalizationRecord: job %s staging file missing in prepared phase", j.ID)
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "staging file missing")
			m.failJobWithReason(ctx, j, errFileGone)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
			}
		}

	case FinalizationPhaseInProgress:
		if srcExists && dstValid && sameContent(rec.StagingPath, rec.DestinationPath) {
			// The copy to another drive was complete; only the source was not removed yet.
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseValidated, "")
			rec.Phase = FinalizationPhaseValidated
			m.commitAndCleanupFinalization(ctx, j, rec, summary)
		} else if srcExists {
			m.resumeFinalizationFromSource(ctx, j, rec, summary)
		} else if dstValid {
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseValidated, "")
			rec.Phase = FinalizationPhaseValidated
			m.commitAndCleanupFinalization(ctx, j, rec, summary)
		} else if rec.ConflictPolicy == string(storage.ConflictPolicyRename) || rec.ConflictPolicy == string(storage.ConflictPolicyEngineManaged) || rec.ConflictPolicy == "" {
			if candPath, ok := findRenamedArtifact(j.DestinationDir, rec.DestinationPath, rec.ExpectedSize, rec.ExpectedDigest); ok {
				log.Printf("reconcileFinalizationRecord: job %s recovered collision-renamed destination artifact at %s", j.ID, candPath)
				rec.DestinationPath = candPath
				rec.UpdatedAt = time.Now()
				_ = m.execRepo.SaveFinalizationRecord(ctx, rec)
				_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseValidated, "")
				rec.Phase = FinalizationPhaseValidated
				m.commitAndCleanupFinalization(ctx, j, rec, summary)
			} else if dstExists {
				log.Printf("reconcileFinalizationRecord: job %s destination invalid and staging missing; preserving destination", j.ID)
				_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "destination file invalid and staging missing")
				m.failJobWithReason(ctx, j, errFileGone)
				if summary != nil {
					summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
				}
			} else {
				log.Printf("reconcileFinalizationRecord: job %s staging and destination missing in in_progress phase", j.ID)
				_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "artifacts missing")
				m.failJobWithReason(ctx, j, errFileGone)
				if summary != nil {
					summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
				}
			}
		} else if dstExists && !dstValid {
			// Invariant: Do NOT overwrite or delete user destination when source is missing
			log.Printf("reconcileFinalizationRecord: job %s destination invalid and staging missing; preserving destination", j.ID)
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "destination file invalid and staging missing")
			m.failJobWithReason(ctx, j, errFileGone)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
			}
		} else {
			log.Printf("reconcileFinalizationRecord: job %s staging and destination missing in in_progress phase", j.ID)
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "artifacts missing")
			m.failJobWithReason(ctx, j, errFileGone)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
			}
		}

	case FinalizationPhaseValidated:
		if dstValid {
			m.commitAndCleanupFinalization(ctx, j, rec, summary)
		} else if srcExists {
			m.resumeFinalizationFromSource(ctx, j, rec, summary)
		} else {
			log.Printf("reconcileFinalizationRecord: job %s validated destination missing and staging missing", j.ID)
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "validated destination missing and staging missing")
			m.failJobWithReason(ctx, j, errFileGone)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
			}
		}

	case FinalizationPhaseDBCommitted:
		if j.Status != StatusCompleted {
			j.Status = StatusCompleted
			j.Progress = 100
			j.FinalPath = rec.DestinationPath
			j.Name = filepath.Base(rec.DestinationPath)
			if rec.ExpectedSize > 0 {
				j.TotalBytes = rec.ExpectedSize
				j.CompletedBytes = rec.ExpectedSize
			}
			j.UpdatedAt = time.Now()
			_ = m.repo.Update(ctx, j)
		}
		_ = m.executeCleanupAndComplete(ctx, j, rec, summary)

	case FinalizationPhaseCleanupPending:
		_ = m.executeCleanupAndComplete(ctx, j, rec, summary)
	}
}

// resumeFinalizationFromSource moves/copies the staging artifact to the destination and completes finalization.
func (m *Manager) resumeFinalizationFromSource(ctx context.Context, j *Job, rec *FinalizationRecord, summary *RecoverySummary) {
	policy := storage.FilenameConflictPolicy(rec.ConflictPolicy)
	storage.RemoveUnfinishedCopy(rec.StagingPath, rec.DestinationPath)
	// Checked before the file is moved: a file that a power failure damaged must not replace a good one.
	if !validateArtifactFile(rec.StagingPath, rec.ExpectedSize, rec.ExpectedDigest, acceptsEmpty(j)) {
		log.Printf("resumeFinalizationFromSource: job %s: %s is not usable (expected %d bytes)", j.ID, rec.StagingPath, rec.ExpectedSize)
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, "staging file invalid")
		m.failJobWithReason(ctx, j, errFileUnusable)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
		}
		return
	}
	publishUnlock := storage.LockFolder(j.DestinationDir)
	defer publishUnlock()
	targetPath := rec.DestinationPath
	if m.storageService != nil {
		resolved, err := m.storageService.ResolveFinalPath(rec.StagingPath, j.DestinationDir, policy)
		if err != nil {
			log.Printf("resumeFinalizationFromSource: resolve path failed for job %s: %v", j.ID, err)
			_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, err.Error())
			m.failSaving(ctx, j, err)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
			}
			return
		}
		targetPath = resolved
	}

	if targetPath != rec.DestinationPath {
		rec.DestinationPath = targetPath
		rec.UpdatedAt = time.Now()
		_ = m.execRepo.SaveFinalizationRecord(ctx, rec)
	}

	_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseInProgress, "")
	rec.Phase = FinalizationPhaseInProgress

	// Invariant: The path durably recorded in the journal before source-removing filesystem mutation
	// is the exact path targeted by that mutation. Move to targetPath without re-running conflict resolution.
	allowOverwrite := policy == storage.ConflictPolicyOverwrite
	var finErr error
	if m.storageService != nil {
		finErr = m.storageService.FinalizeFileToPath(ctx, rec.StagingPath, targetPath, allowOverwrite)
	} else {
		finErr = storage.MoveOrCopyFileExact(rec.StagingPath, targetPath, allowOverwrite)
	}
	publishUnlock()

	if finErr != nil {
		log.Printf("resumeFinalizationFromSource: finalization failed for job %s: %v", j.ID, finErr)
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, finErr.Error())
		m.failSaving(ctx, j, finErr)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
		}
		return
	}

	finalPath := targetPath

	if !validateArtifactFile(finalPath, rec.ExpectedSize, rec.ExpectedDigest, acceptsEmpty(j)) {
		valErr := fmt.Sprintf("resumed finalization file validation failed for job %s at %s", j.ID, finalPath)
		log.Printf("resumeFinalizationFromSource: %s", valErr)
		_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseFailed, valErr)
		m.failJobWithReason(ctx, j, errFileUnusable)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
		}
		return
	}

	_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseValidated, "")
	rec.Phase = FinalizationPhaseValidated

	m.commitAndCleanupFinalization(ctx, j, rec, summary)
}

// commitAndCleanupFinalization marks the job completed in DB, publishes event, and initiates workdir cleanup.
func (m *Manager) commitAndCleanupFinalization(ctx context.Context, j *Job, rec *FinalizationRecord, summary *RecoverySummary) {
	j.FinalPath = rec.DestinationPath
	j.Name = filepath.Base(rec.DestinationPath)
	if rec.ExpectedSize > 0 {
		j.TotalBytes = rec.ExpectedSize
		j.CompletedBytes = rec.ExpectedSize
	} else if fi, statErr := os.Stat(rec.DestinationPath); statErr == nil && fi.Size() > 0 {
		j.TotalBytes = fi.Size()
		j.CompletedBytes = fi.Size()
	}
	m.updateActiveJobFinalization(j.ID, j.FinalPath, j.Name)
	markFromWeb(j, j.FinalPath)

	// Finalize standalone subtitle sidecars if staging path is known and workdir exists
	if rec.StagingPath != "" {
		if err := m.finalizeMediaSubtitles(ctx, j, rec.StagingPath); err != nil {
			log.Printf("commitAndCleanupFinalization: the subtitles of job %s could not be saved: %v", j.ID, err)
		}
	}

	j.Status = StatusCompleted
	j.Error = ""
	j.Progress = 100
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = time.Now()
	if err := m.repo.Update(ctx, j); err != nil {
		// The record stays open, so that it is tried again: soon by the background saving, or at the next start.
		log.Printf("commitAndCleanupFinalization: failed to update job %s to COMPLETED: %v", j.ID, err)
		if m.saveLater != nil {
			if stored, readErr := m.repo.GetByID(ctx, j.ID); readErr == nil && stored != nil {
				m.deferSaving(stored, rec)
			}
		}
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: rec.JobID, Kind: RecoveryIssueFinalizationFailed})
		}
		return
	}

	_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseDBCommitted, "")
	rec.Phase = FinalizationPhaseDBCommitted

	m.removeActive(j.ID)
	m.publish(EventJobCompleted, j)
	m.cleanupTerminalEngineState(j)

	_ = m.executeCleanupAndComplete(ctx, j, rec, summary)
}

// executeCleanupAndComplete cleans up the workdir and transitions journal to completed state.
func (m *Manager) executeCleanupAndComplete(ctx context.Context, j *Job, rec *FinalizationRecord, summary *RecoverySummary) error {
	if rec == nil || m.execRepo == nil {
		return nil
	}

	_ = m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseCleanupPending, "")
	rec.Phase = FinalizationPhaseCleanupPending

	cleanupPath := rec.CleanupPath
	if cleanupPath == "" {
		cleanupPath = j.WorkDir
	}

	if m.storageService != nil && cleanupPath != "" {
		if err := m.storageService.CleanupWorkDir(ctx, j.ID, cleanupPath); err != nil {
			log.Printf("executeCleanupAndComplete: cleanup workdir error for job %s: %v", j.ID, err)
		}
	}

	if err := m.execRepo.UpdateFinalizationPhase(ctx, rec.ID, FinalizationPhaseComplete, ""); err != nil {
		log.Printf("executeCleanupAndComplete: failed to update finalization phase to COMPLETE for job %s: %v", j.ID, err)
		return err
	}
	rec.Phase = FinalizationPhaseComplete
	now := time.Now()
	rec.CompletedAt = &now
	if summary != nil {
		summary.ReconciledFinalizations++
	}
	log.Printf("executeCleanupAndComplete: artifact finalization successfully completed for job %s", j.ID)
	return nil
}
