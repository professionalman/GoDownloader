package job

import (
	"context"
	"fmt"
	"log"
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
// files are known stays stopped: they are not chosen yet.
func (m *Manager) continueMetadataLookup(ctx context.Context, j *Job, engine ITorrentEngine, infoHash string) error {
	if _, ok := engine.(ITorrentPolicyReceiver); !ok {
		return nil
	}
	if files, err := engine.GetFiles(ctx, infoHash); err == nil && len(files) > 0 {
		return nil
	}
	known := *j
	known.EngineID = infoHash
	return engine.Resume(ctx, &known)
}

// continueTorrentAfterRestart starts the torrent of an active job again. An engine in this process stopped with it, and
// waits for the network settings. It reports false when the job does not go on; its state is saved then.
func (m *Manager) continueTorrentAfterRestart(ctx context.Context, j *Job, engine IEngine, summary *RecoverySummary) bool {
	if _, ok := engine.(ITorrentPolicyReceiver); !ok || !isTorrentJob(j) {
		return true
	}
	if err := m.prepareTorrentConnections(ctx, j, engine); err != nil {
		// Paused, not failed: with other settings Resume continues it.
		log.Printf("recovery: job %s stays paused, its network settings could not be applied: %v", j.ID, err)
		j.Status = StatusPaused
		j.Error = fmt.Sprintf("Paused because the network settings could not be applied: %s", shownError(err))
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
	if err := engine.Resume(ctx, j); err != nil {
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
