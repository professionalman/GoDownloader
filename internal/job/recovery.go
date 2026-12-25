package job

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Recover runs startup recovery for all recoverable jobs and pending finalizations.
func (m *Manager) Recover(ctx context.Context) {
	m.recover(ctx)
}

// recover attempts to reconnect to running engine downloads on startup.
func (m *Manager) recover(ctx context.Context) {
	var summary RecoverySummary
	defer func() {
		m.mu.Lock()
		m.recoverySummary = summary.Clone()
		m.mu.Unlock()
	}()

	if m.execRepo != nil {
		m.reconcileFinalizationJournal(ctx, &summary)
	}

	jobs, err := m.repo.ListRecoverable(ctx)
	if err != nil {
		log.Printf("recovery: failed to list recoverable jobs: %v", err)
		return
	}

	if len(jobs) == 0 {
		log.Println("recovery: no jobs to recover")
		return
	}

	log.Printf("recovery: found %d jobs to recover", len(jobs))

	for i := range jobs {
		j := &jobs[i]
		if _, later := m.saveLater[j.ID]; later {
			continue
		}
		if j.Type == TypeTorrent {
			if err := m.hydrateTorrentState(ctx, j); err != nil {
				log.Printf("recovery: failed to hydrate torrent state for job %s: %v", j.ID, err)
				j.Status = StatusFailed
				j.Error = "Torrent metadata state could not be recovered."
				j.SpeedBytesPerSecond = 0
				j.ETASeconds = 0
				j.UpdatedAt = time.Now()
				if updateErr := m.repo.Update(ctx, j); updateErr != nil {
					log.Printf("recovery error: failed to persist failed status for job %s: %v", j.ID, updateErr)
					continue
				}
				m.publish(EventJobFailed, j)
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueTorrentMetadataUnrecoverable})
				continue
			}
		}
		m.hydrateJob(ctx, j)
		m.recoverJob(ctx, j, &summary)
	}
}

func (m *Manager) recoverJob(ctx context.Context, j *Job, summary *RecoverySummary) {
	log.Printf("recovery: recovering job %s (status=%s, engine=%s, engineID=%s)", j.ID, j.Status, j.Engine, j.EngineID)

	// 1. QUEUED jobs: In V0.5, QUEUED jobs are ready to execute and waiting for Scheduler capacity.
	// They must remain QUEUED across backend restarts.
	if j.Status == StatusQueued {
		log.Printf("recovery: job %s is QUEUED (waiting for scheduler), preserving QUEUED status", j.ID)
		m.publish(EventJobUpdated, j)
		return
	}

	// 2. PAUSED jobs: Must remain PAUSED across backend restarts.
	if j.Status == StatusPaused {
		log.Printf("recovery: job %s is PAUSED, preserving PAUSED status", j.ID)
		m.publish(EventJobUpdated, j)
		return
	}

	// 2b. Torrent jobs in ANALYZING: resume metadata acquisition and reconciliation across backend restarts
	if isTorrentJob(j) && j.Status == StatusAnalyzing {
		torrentFilePath := ""
		if m.torrentRepo != nil {
			rec, err := m.torrentRepo.GetTorrentJob(ctx, j.ID)
			if err != nil {
				log.Printf("recovery: failed to load torrent job record for analyzing job %s: %v", j.ID, err)
			} else if rec != nil {
				torrentFilePath = rec.TorrentFilePath
			}
		}

		if strings.HasPrefix(j.Source, "torrent://") || filepath.Ext(j.Source) == ".torrent" {
			if torrentFilePath == "" {
				j.Status = StatusFailed
				j.Error = "Torrent metainfo record missing during restart recovery. Retry the job."
				j.UpdatedAt = time.Now()
				if updateErr := m.repo.Update(ctx, j); updateErr != nil {
					log.Printf("recovery error: failed to persist failed status for analyzing job %s: %v", j.ID, updateErr)
					return
				}
				m.publish(EventJobFailed, j)
				if summary != nil {
					summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueTorrentMetadataUnrecoverable})
				}
				return
			}
			if _, err := os.Stat(torrentFilePath); os.IsNotExist(err) {
				j.Status = StatusFailed
				j.Error = fmt.Sprintf("Torrent metainfo file missing at %s during restart recovery. Retry the job.", torrentFilePath)
				j.UpdatedAt = time.Now()
				if updateErr := m.repo.Update(ctx, j); updateErr != nil {
					log.Printf("recovery error: failed to persist failed status for analyzing job %s: %v", j.ID, updateErr)
					return
				}
				m.publish(EventJobFailed, j)
				if summary != nil {
					summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueTorrentMetadataUnrecoverable})
				}
				return
			}
		}

		log.Printf("recovery: resuming metadata acquisition for analyzing torrent job %s (source=%s, file=%s)", j.ID, j.Source, torrentFilePath)
		m.publish(EventJobUpdated, j)
		if summary != nil {
			summary.RestartedMetadataAcquisitions++
		}
		go m.acquireTorrentMetadata(j.ID, j.Source, torrentFilePath)
		return
	}

	// 2c. Media jobs in ANALYZING: check if metadata was already completed or needs resumption
	if (j.Type == TypeMedia || j.Engine == "ytdlp") && j.Status == StatusAnalyzing {
		if j.MediaInfo != nil && len(j.MediaInfo.Formats) > 0 {
			// Legacy/interrupted row that finished analysis before restart: normalize to awaiting_selection
			log.Printf("recovery: media job %s has completed analysis metadata, normalizing to awaiting_selection", j.ID)
			j.Status = StatusAwaitingSelection
			j.UpdatedAt = time.Now()
			if updateErr := m.repo.Update(ctx, j); updateErr != nil {
				log.Printf("recovery error: failed to normalize analyzing job %s: %v", j.ID, updateErr)
				return
			}
			m.publish(EventJobUpdated, j)
			return
		}

		// Analyzing without metadata: resume analysis through bounded admission
		log.Printf("recovery: media job %s was analyzing without metadata, queuing for bounded analysis resumption", j.ID)
		m.publish(EventJobUpdated, j)
		if summary != nil {
			summary.RestartedMediaAnalyses++
		}
		m.recordPendingMediaAnalysis(j.ID)
		return
	}

	// 2d. Media jobs in AWAITING_SELECTION: preserve state or fail if metadata lost
	if (j.Type == TypeMedia || j.Engine == "ytdlp") && j.Status == StatusAwaitingSelection {
		if j.MediaInfo == nil || len(j.MediaInfo.Formats) == 0 {
			j.Status = StatusFailed
			j.Error = "Media metadata was lost during restart. Retry the job."
			j.UpdatedAt = time.Now()
			if updateErr := m.repo.Update(ctx, j); updateErr != nil {
				log.Printf("recovery error: failed to persist failed status for awaiting_selection media job %s: %v", j.ID, updateErr)
				return
			}
			m.publish(EventJobFailed, j)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
			}
			return
		}

		log.Printf("recovery: media job %s in awaiting_selection with valid metadata, preserving state", j.ID)
		m.publish(EventJobUpdated, j)
		return
	}

	// 3. Media subprocesses in DOWNLOADING or PROCESSING state do not survive backend restart.
	if (j.Type == TypeMedia || j.Engine == "ytdlp") && (j.Status == StatusDownloading || j.Status == StatusProcessing) {
		if m.requeueInterruptedMedia(ctx, j, summary) {
			return
		}
		was := j.Status
		log.Printf("recovery: active media job %s was in status %s during restart, marking failed", j.ID, j.Status)
		j.Status = StatusFailed
		j.Error = "Media download was interrupted by application restart. Retry the job."
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if won, updateErr := m.saveIfStatus(ctx, j, was); updateErr != nil || !won {
			log.Printf("recovery error: failed status for media job %s not persisted (won=%v): %v", j.ID, won, updateErr)
			return
		}
		m.publish(EventJobFailed, j)
		if summary != nil {
			summary.InterruptedMediaJobs++
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueInterruptedMedia})
		}
		return
	}

	// 4. Torrent jobs in AWAITING_SELECTION: keep state as-is
	if isTorrentJob(j) && j.Status == StatusAwaitingSelection {
		if j.EngineID == "" {
			j.Status = StatusFailed
			j.Error = "Torrent metadata was lost during restart. Retry the job."
			j.UpdatedAt = time.Now()
			if updateErr := m.repo.Update(ctx, j); updateErr != nil {
				log.Printf("recovery error: failed to persist failed status for awaiting_selection job %s: %v", j.ID, updateErr)
				return
			}
			m.publish(EventJobFailed, j)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueTorrentMetadataUnrecoverable})
			}
			return
		}
		eng, ok := m.engines.Get(j.Engine)
		if !ok {
			j.Status = StatusFailed
			j.Error = engineSentenceName(j.Engine) + " is not available."
			j.UpdatedAt = time.Now()
			if updateErr := m.repo.Update(ctx, j); updateErr != nil {
				log.Printf("recovery error: failed to persist failed status for awaiting_selection job %s: %v", j.ID, updateErr)
				return
			}
			m.publish(EventJobFailed, j)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueEngineUnavailable})
			}
			return
		}
		_, err := eng.Status(ctx, j)
		if err != nil {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("Torrent was removed from %s during restart. Retry the job.", engineDisplayName(j.Engine))
			j.UpdatedAt = time.Now()
			if updateErr := m.repo.Update(ctx, j); updateErr != nil {
				log.Printf("recovery error: failed to persist failed status for awaiting_selection job %s: %v", j.ID, updateErr)
				return
			}
			m.publish(EventJobFailed, j)
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
			}
			return
		}
		log.Printf("recovery: torrent job %s still in awaiting_selection, keeping state", j.ID)
		m.publish(EventJobUpdated, j)
		return
	}

	// 5. Active running jobs (DOWNLOADING, SEEDING): require EngineID to reattach
	if j.EngineID == "" {
		log.Printf("recovery: active job %s has no engine ID, marking failed", j.ID)
		j.Status = StatusFailed
		j.Error = "Download engine state could not be recovered."
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist failed status for active job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobFailed, j)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
		}
		return
	}

	eng, ok := m.engines.Get(j.Engine)
	if !ok {
		log.Printf("recovery: engine %q not available for job %s, marking failed", j.Engine, j.ID)
		j.Status = StatusFailed
		j.Error = "Download engine not available."
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist failed status for active job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobFailed, j)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueEngineUnavailable})
		}
		return
	}
	if j.Type == TypeTorrent && j.EngineID != "" {
		if controller, supported := eng.(ISeedingPolicyController); supported {
			if applyErr := controller.ApplySeedingPolicy(ctx, j, j.SeedingPolicy); applyErr != nil && m.torrentRepo != nil {
				if rec, recErr := m.torrentRepo.GetTorrentJob(ctx, j.ID); recErr == nil && rec != nil {
					rec = cloneTorrentRecord(rec)
					rec.SeedingReconcilePending = true
					_ = m.torrentRepo.UpdateTorrentJob(ctx, rec)
				}
			}
		}
	}

	if j.Engine == string(EngineFamilyNativeHTTP) && (j.Status == StatusDownloading || j.Status == StatusQueued) {
		if err := m.recreateWorkDir(ctx, j); err != nil {
			log.Printf("recovery: job %s cannot start over: %v", j.ID, err)
			m.failJobWithReason(ctx, j, shownError(err))
			if summary != nil {
				summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
			}
			return
		}
		// The built-in engine re-attaches a running download by resuming it in-process (Status): give it the runtime
		// policy (proxy password, sensitive header values, effective limits) first. Without it the engine falls back
		// to the stored policy, which carries no secrets.
		if prepErr := m.prepareNetworkDispatch(ctx, j, eng); prepErr != nil {
			log.Printf("recovery: network policy for job %s not prepared: %v", j.ID, prepErr)
		}
	}
	if !m.continueTorrentAfterRestart(ctx, j, eng, summary) {
		return
	}
	status, err := eng.Status(ctx, j)
	if IsEngineUnavailable(err) {
		// The other program may only start later. The monitor waits for it, as for one that was closed.
		log.Printf("recovery: job %s waits for %s: %v", j.ID, engineDisplayName(j.Engine), err)
		j.Error = activeEngineWaitingMessage(j.Engine, err)
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist the waiting job %s: %v", j.ID, updateErr)
		}
		m.addActive(j)
		m.publish(EventJobUpdated, j)
		return
	}
	if err != nil {
		log.Printf("recovery: engine status failed for job %s: %v", j.ID, err)
		j.Status = StatusFailed
		j.Error = "Download engine state could not be recovered."
		if isDirectHTTPEngine(j.Engine) {
			// OBS-3: the aria2 client's errors are classified and secret-free (unreachable, timeout, rejected secret,
			// unknown GID), so the reason is shown instead of only the generic text. The built-in engine's errors are
			// secret-free too (missing work directory).
			j.Error = fmt.Sprintf("Download engine state could not be recovered: %v", err)
		}
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist failed status for active job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobFailed, j)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
		}
		return
	}

	switch status.Status {
	case StatusDownloading, StatusQueued, StatusSeeding:
		log.Printf("recovery: job %s is active in engine (engineStatus=%s), reattaching", j.ID, status.Status)

		if j.Type == TypeTorrent && status.Status == StatusSeeding && !j.SeedAfterComplete {
			log.Printf("recovery: torrent job %s is seeding in engine but seedAfterComplete=false; completing and removing from daemon", j.ID)
			_ = m.finalizeCompletedTorrent(ctx, j)
			return
		}

		j.Status = status.Status
		j.TotalBytes = status.TotalBytes
		j.CompletedBytes = status.CompletedBytes
		j.SpeedBytesPerSecond = status.SpeedBytesPerSecond
		j.ETASeconds = status.ETASeconds
		j.Progress = status.Progress
		if status.FileName != "" {
			j.Name = status.FileName
		}
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist reattached status for job %s: %v", j.ID, updateErr)
			return
		}
		m.addActive(j)
		if summary != nil {
			summary.ReattachedTransfers++
		}
		m.publish(EventJobUpdated, j)

	case StatusPaused:
		log.Printf("recovery: job %s is paused in engine", j.ID)
		j.Status = StatusPaused
		j.TotalBytes = status.TotalBytes
		j.CompletedBytes = status.CompletedBytes
		j.Progress = status.Progress
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		if status.FileName != "" {
			j.Name = status.FileName
		}
		j.UpdatedAt = time.Now()
		m.repo.Update(ctx, j)
		m.publish(EventJobUpdated, j)

	case StatusCompleted:
		log.Printf("recovery: job %s completed in engine", j.ID)
		if isStagedDirect(j) {
			// D-6: the engine finished in the Job's work directory while GoDownloader was not running. Completion
			// requires publication through the journaled finalization path, exactly as for a live completion.
			size, stagedErr := stagedOutputFile(j.WorkDir, status.OutputPath)
			if stagedErr != nil {
				log.Printf("recovery: staged direct download of job %s cannot be finalized: %v", j.ID, stagedErr)
				m.failJobWithReason(ctx, j, fmt.Sprintf("download completed but its file cannot be finalized: %v", stagedErr))
				if summary != nil {
					summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueFinalizationFailed})
				}
				return
			}
			m.finalizeMediaArtifact(ctx, j, status.OutputPath, size)
			return
		}
		if j.Type == TypeDownload && status.FileName != "" {
			j.FinalPath = filepath.Join(j.DestinationDir, status.FileName)
		} else if j.Type == TypeTorrent {
			_ = m.finalizeCompletedTorrent(ctx, j)
			return
		}
		j.Status = StatusCompleted
		j.Progress = 100
		j.TotalBytes = status.TotalBytes
		j.CompletedBytes = status.CompletedBytes
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		if status.FileName != "" {
			j.Name = status.FileName
		}
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist COMPLETED status for job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobCompleted, j)

	case StatusFailed:
		log.Printf("recovery: job %s failed in engine: %s", j.ID, status.Error)
		j.Status = StatusFailed
		j.Error = status.Error
		if j.Error == "" {
			j.Error = "Download failed during recovery."
		}
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist failed status for job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobFailed, j)
		// Discovered current state from external engine, not a failure caused by restart recovery.

	case StatusCancelled:
		log.Printf("recovery: job %s was cancelled in engine", j.ID)
		j.Status = StatusCancelled
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist cancelled status for job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobCancelled, j)

	default:
		log.Printf("recovery: job %s has unknown engine status %q, marking failed", j.ID, status.Status)
		j.Status = StatusFailed
		j.Error = "Download engine state could not be recovered."
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist failed status for job %s: %v", j.ID, updateErr)
			return
		}
		m.publish(EventJobFailed, j)
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
		}
	}
}

// recreateWorkDir gives a job whose work folder was deleted a new one, in which the built-in engine starts over.
func (m *Manager) recreateWorkDir(ctx context.Context, j *Job) error {
	if m.storageService == nil || j.WorkDir == "" {
		return nil
	}
	if _, err := os.Stat(j.WorkDir); !os.IsNotExist(err) {
		return nil
	}
	log.Printf("recovery: the work folder of job %s is gone; the download starts over", j.ID)
	return m.storageService.PrepareWorkDir(ctx, j.ID, j.WorkDir)
}
