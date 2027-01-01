package job

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Two engines can download torrents: the built-in one and qBittorrent. A job keeps the engine it was added with, because
// only that one knows its torrent; the choice in the Settings is for new torrents.

func isTorrentEngine(name string) bool {
	return name == string(EngineFamilyTorrent) || name == string(EngineFamilyQBittorrent)
}

func isTorrentJob(j *Job) bool {
	return j.Type == TypeTorrent || isTorrentEngine(j.Engine)
}

// torrentEngineOf is the engine that holds the torrent of j.
func torrentEngineOf(j *Job) string {
	if !isTorrentEngine(j.Engine) {
		return string(EngineFamilyQBittorrent) // was the only one when the job was added
	}
	return j.Engine
}

// torrentEngineNamer is implemented by engine registries that choose the engine for new torrents.
type torrentEngineNamer interface {
	TorrentEngineName() string
}

// torrentEngineSetter is implemented by engine registries whose torrent engine can be changed at runtime.
type torrentEngineSetter interface {
	SetTorrentEngine(name string)
}

// torrentEngineName is the engine new torrents use.
func (m *Manager) torrentEngineName() string {
	if namer, ok := m.engines.(torrentEngineNamer); ok {
		return namer.TorrentEngineName()
	}
	return string(EngineFamilyQBittorrent)
}

// ApplyTorrentEngineSetting applies the Settings choice of engine for new torrents. Existing Jobs keep their engine.
func (m *Manager) ApplyTorrentEngineSetting(ctx context.Context) {
	setter, ok := m.engines.(torrentEngineSetter)
	if !ok || m.settings == nil {
		return
	}
	st, err := m.settings.GetSettings(ctx)
	if err != nil {
		return
	}
	setter.SetTorrentEngine(st.Network.TorrentEngine)
}

// UsesQBittorrent reports whether qBittorrent matters: new torrents go to it, or a torrent that is not finished is in it.
// It does not have to be there otherwise.
func (m *Manager) UsesQBittorrent(ctx context.Context) bool {
	if m.torrentEngineName() == string(EngineFamilyQBittorrent) {
		return true
	}
	jobs, err := m.repo.List(ctx)
	return err != nil || hasUnfinishedTorrentIn(jobs, string(EngineFamilyQBittorrent))
}

func hasUnfinishedTorrentIn(jobs []Job, engine string) bool {
	for i := range jobs {
		if isTorrentJob(&jobs[i]) && torrentEngineOf(&jobs[i]) == engine && !isTerminalStatus(jobs[i].Status) {
			return true
		}
	}
	return false
}

// engineSentenceName is engineDisplayName at the start of a sentence.
func engineSentenceName(engine string) string {
	name := engineDisplayName(engine)
	if rest, ok := strings.CutPrefix(name, "the "); ok {
		return "The " + rest
	}
	return name
}

func torrentEngineMissing(engine string) *AppError {
	if engine == string(EngineFamilyQBittorrent) {
		return &AppError{Code: ErrEngineError, Message: "qBittorrent engine not available"}
	}
	return &AppError{Code: ErrEngineError, Message: engineSentenceName(engine) + " is not available."}
}

// prepareTorrentConnections gives an engine that makes its own connections the network settings of j. An error means that j
// must not go on: the engine has no settings to connect with.
func (m *Manager) prepareTorrentConnections(ctx context.Context, j *Job, engine IEngine) error {
	if _, ok := engine.(ITorrentPolicyReceiver); !ok {
		return nil
	}
	return m.prepareNetworkDispatch(ctx, j, engine)
}

// continueMetadataLookup lets the engine go on with a torrent that it already has, for example after a restart. A torrent whose
// files are known stays stopped: they are not chosen yet. The error of an earlier attempt is forgotten.
func (m *Manager) continueMetadataLookup(ctx context.Context, j *Job, engine ITorrentEngine, infoHash string) error {
	if _, ok := engine.(ITorrentPolicyReceiver); !ok {
		return nil
	}
	if keepsTorrentData(ctx, engine, infoHash) {
		return engine.AdoptTorrent(ctx, infoHash, j.ID)
	}
	known := *j
	known.EngineID = infoHash
	return engine.Resume(ctx, &known)
}

// keepsTorrentData reports whether an engine that keeps the unfinished files itself knows the files of a torrent. Removing
// the torrent would delete what it has loaded.
func keepsTorrentData(ctx context.Context, engine ITorrentEngine, infoHash string) bool {
	if _, ok := engine.(ITorrentPolicyReceiver); !ok {
		return false
	}
	files, err := engine.GetFiles(ctx, infoHash)
	return err == nil && len(files) > 0
}

// torrentOwner reports whether the engine holds the torrent for this job, or for another one in the list. The same torrent
// can be added again after a job has ended.
func (m *Manager) torrentOwner(ctx context.Context, engine ITorrentEngine, infoHash, jobID string) (own, foreign bool, err error) {
	owner, err := engine.GetTorrentOwnership(ctx, infoHash)
	if err != nil || owner == nil {
		return false, false, err
	}
	if torrentOwnedByJob(owner, jobID) {
		return true, false, nil
	}
	for _, tag := range owner.Tags {
		if other, err := m.repo.GetByID(ctx, tag); err == nil && other != nil && other.ID != jobID {
			return false, true, nil
		}
	}
	return false, false, nil
}

// torrentFilesInUse are the files of other torrents in the list that j must not delete: the ones that are not finished, and
// also the finished ones when j itself did not finish.
func (m *Manager) torrentFilesInUse(ctx context.Context, j *Job) (map[string]bool, error) {
	jobs, err := m.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for i := range jobs {
		other := &jobs[i]
		if other.ID == j.ID || !isTorrentJob(other) || other.DestinationDir == "" ||
			isTerminalStatus(other.Status) && (other.Status != StatusCompleted || j.Status == StatusCompleted) {
			continue
		}
		files, err := m.torrentRepo.GetTorrentFiles(ctx, other.ID)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if f.Selected && f.Path != "" {
				used[torrentPathKey(other.DestinationDir, f.Path)] = true
			}
		}
	}
	return used, nil
}

func torrentPathKey(dir, path string) string {
	return strings.ToLower(filepath.Join(dir, path))
}

// madeByTorrent reports whether a file in the place of a torrent's file is from this torrent. A torrent of the built-in engine
// that ended early may never have written it; its unfinished files have other names and are gone.
func madeByTorrent(j *Job, path string, size int64) bool {
	if j.Status == StatusCompleted || torrentEngineOf(j) != string(EngineFamilyTorrent) {
		return true
	}
	fi, err := os.Lstat(path)
	return err == nil && j.CompletedBytes > 0 && fi.Size() == size
}

// continueTorrentAfterRestart starts the torrent of an active job again. An engine in this process stopped with it, and
// waits for the network settings. It reports false when the job does not go on; its state is saved then.
func (m *Manager) continueTorrentAfterRestart(ctx context.Context, j *Job, engine IEngine, summary *RecoverySummary) bool {
	if _, ok := engine.(ITorrentPolicyReceiver); !ok || !isTorrentJob(j) {
		return true
	}
	// Paused, not failed: Resume continues it with other settings, or when its drive is connected again.
	pause := func(reason string) bool {
		log.Printf("recovery: job %s: %s", j.ID, reason)
		j.Status = StatusPaused
		j.Error = reason
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if updateErr := m.repo.Update(ctx, j); updateErr != nil {
			log.Printf("recovery error: failed to persist paused status for job %s: %v", j.ID, updateErr)
			return false
		}
		m.publish(EventJobUpdated, j)
		return false
	}
	if err := m.prepareTorrentConnections(ctx, j, engine); err != nil {
		return pause("Paused because the network settings could not be applied: " + shownError(err))
	}
	if err := engine.Resume(ctx, j); err != nil {
		if !strings.Contains(err.Error(), "torrent not found") {
			return pause("Paused because the torrent could not be continued: " + shownError(err))
		}
		log.Printf("recovery: torrent of job %s could not be continued: %v", j.ID, err)
		m.failJobWithReason(ctx, j, "The torrent could not be continued: "+shownError(err))
		if summary != nil {
			summary.Issues = append(summary.Issues, RecoveryIssue{JobID: j.ID, Kind: RecoveryIssueExternalStateUnrecoverable})
		}
		return false
	}
	if torrentEng, ok := engine.(ITorrentEngine); ok {
		// Read as paused, the job would stay so. The status that follows tells about a real problem.
		if err := m.confirmTorrentEngineActive(ctx, j, torrentEng, 3*time.Second); err != nil {
			log.Printf("recovery: torrent of job %s: %v", j.ID, err)
		}
	}
	return true
}

// continueSeeding starts a finished torrent of the built-in engine again when its job goes on seeding. It is stopped when the
// user paused the download at the moment it finished, or raised the limit just after the engine had reached the old one.
// The engine needs a moment to connect, so the caller does not wait.
func (m *Manager) continueSeeding(ctx context.Context, j *Job) {
	engine, _ := m.engines.Get(j.Engine)
	if _, ok := engine.(ITorrentPolicyReceiver); !ok {
		return
	}
	m.mu.Lock()
	last, again := m.seedingContinued[j.ID]
	if again && time.Since(last) < 30*time.Second { // still connecting, or it did not work
		m.mu.Unlock()
		return
	}
	if m.seedingContinued == nil {
		m.seedingContinued = map[string]time.Time{}
	}
	m.seedingContinued[j.ID] = time.Now()
	m.mu.Unlock()

	id, ctx := j.ID, context.WithoutCancel(ctx)
	go func() {
		lock := m.terminalLock(id) // the user can end the seeding meanwhile
		lock.Lock()
		defer lock.Unlock()
		current, err := m.repo.GetByID(ctx, id)
		if err != nil || current == nil || current.Status != StatusSeeding {
			return
		}
		err = m.prepareTorrentConnections(ctx, current, engine) // the proxy can have changed since the torrent started
		if err == nil {
			err = engine.Resume(ctx, current)
		}
		if err != nil {
			log.Printf("torrent of job %s could not go on seeding: %v", id, err)
		}
	}()
}

// finishedInsteadOfCancelled completes a torrent that finished while it was cancelled. The engine has already removed it, so it
// cannot be seeded, and its files are complete. It returns nil when that is not what happened.
func (m *Manager) finishedInsteadOfCancelled(ctx context.Context, id string) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}
	if !isTorrentJob(j) || j.Status != StatusSeeding {
		return nil, nil
	}
	if err := m.finalizeCompletedTorrentWithReason(ctx, j, "policy_none"); err != nil {
		return nil, asAppError(err, "the download has finished, but this could not be saved")
	}
	return j, nil
}
