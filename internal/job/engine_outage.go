package job

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// OBS-9 (Stage C, real qBittorrent 5.3.1): when qBittorrent was stopped while a torrent was downloading, the monitor
// counted every failed status poll (one per second) and failed the job after five, so a restart of the daemon - which
// keeps its torrents - turned an active download into FAILED within seconds. An unreachable engine says nothing about
// the task itself, so the job is now held: it stays in its state with a visible "connection lost" reason and zero speed,
// and the monitor keeps polling. When the engine answers again the reason is cleared and progress continues. If the
// engine stays unreachable for maxActiveEngineOutage the job fails as before (a task that is really gone - for example
// an aria2 restart without a session file - is reported by the engine as "not found", which is not an outage, so it
// still fails through the normal failure count).

// maxActiveEngineOutage bounds how long an active job waits for its engine before it is failed.
const maxActiveEngineOutage = 30 * time.Minute

// activeOutagePrefix starts the reason shown on an active job whose engine is unreachable.
const activeOutagePrefix = "Connection to "

func activeEngineWaitingMessage(engine string, err error) string {
	return fmt.Sprintf("%s%s lost: %s. GoDownloader reconnects automatically.", activeOutagePrefix, engineDisplayName(engine), engineUnavailableReason(err))
}

// recordEngineOutage handles one failed status poll caused by an unreachable engine.
func (m *Monitor) recordEngineOutage(ctx context.Context, j *Job, cause error) {
	now := time.Now()
	m.mu.Lock()
	since, ongoing := m.outageSince[j.ID]
	if !ongoing {
		m.outageSince[j.ID] = now
		since = now
	}
	m.mu.Unlock()
	if !ongoing {
		m.manager.forgetGlobalLimit(j.Engine)
	}

	if now.Sub(since) >= maxActiveEngineOutage {
		log.Printf("monitor: %s unreachable for job %s since %s; failing it", engineDisplayName(j.Engine), j.ID, since.Format(time.RFC3339))
		m.mu.Lock()
		delete(m.outageSince, j.ID)
		m.consecutiveFailures[j.ID] = maxConsecutiveFailures - 1
		m.mu.Unlock()
		m.recordFailure(ctx, j, cause.Error())
		return
	}
	if ongoing {
		return // reason already shown; no per-poll log spam
	}

	log.Printf("monitor: lost connection to %s for active job %s; holding it and reconnecting: %v", engineDisplayName(j.Engine), j.ID, cause)
	stateLock := m.manager.jobStateLock(j.ID)
	stateLock.Lock()
	defer stateLock.Unlock()
	m.manager.refreshFromActive(j)
	observed := j.Status
	j.Error = activeEngineWaitingMessage(j.Engine, cause)
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = now
	won, err := m.manager.persistObservedState(ctx, j, observed)
	if err != nil {
		log.Printf("monitor: failed to record connection-lost reason for job %s: %v", j.ID, err)
		return
	}
	if won && m.manager.replaceActiveIfPresent(j) {
		m.manager.publish(EventJobUpdated, j)
	}
}

// endEngineOutage is called after a successful status poll. It reports whether an outage of j's engine just ended,
// and clears the connection-lost reason from j so the following engine update persists the job without it.
func (m *Monitor) endEngineOutage(j *Job) bool {
	m.mu.Lock()
	_, ongoing := m.outageSince[j.ID]
	delete(m.outageSince, j.ID)
	m.mu.Unlock()
	if !ongoing && !strings.HasPrefix(j.Error, activeOutagePrefix) {
		return false
	}
	if ongoing {
		log.Printf("monitor: connection to %s restored for job %s", engineDisplayName(j.Engine), j.ID)
	}
	if strings.HasPrefix(j.Error, activeOutagePrefix) {
		j.Error = ""
	}
	return true
}
