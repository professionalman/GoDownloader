package job

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// OBS-1: when an external engine cannot serve requests at all (daemon unreachable, unresponsive or rejecting
// GoDownloader's credentials), dispatching queued work to it fails before any download is attempted. Failing
// those jobs would drain the whole queue on one outage and force a manual Retry per job. Instead, the work stays
// QUEUED with a visible reason and the scheduler holds that engine, re-trying it with exponential backoff (the
// transient-error model used by Windows BITS: transient errors retry automatically, fatal errors fail the job).
// Errors that concern the job itself (bad URL, HTTP errors, storage) still fail the job as before.

const (
	engineHoldInitial = 5 * time.Second
	engineHoldMax     = 60 * time.Second
)

// engineUnavailableError is implemented by engine errors meaning "the engine itself is unavailable".
type engineUnavailableError interface {
	EngineUnavailable() bool
}

// IsEngineUnavailable reports whether err (or any error it wraps) means the engine could not serve the request.
func IsEngineUnavailable(err error) bool {
	var u engineUnavailableError
	return errors.As(err, &u) && u.EngineUnavailable()
}

// engineHold is the per-engine backoff state.
type engineHold struct {
	until  time.Time
	delay  time.Duration
	reason string
}

// engineUnavailableSummary is implemented by engine outage errors that carry a short, user-facing reason (without
// the low-level transport error appended to Error()).
type engineUnavailableSummary interface {
	Summary() string
}

// engineUnavailableReason is the readable reason for an outage: the engine's summary when it has one (e.g. "aria2 is
// not reachable at … (is the aria2 daemon running?)"), otherwise the error text, without a trailing period.
func engineUnavailableReason(err error) string {
	reason := err.Error()
	var s engineUnavailableSummary
	if errors.As(err, &s) && s.Summary() != "" {
		reason = s.Summary()
	}
	return strings.TrimRight(strings.TrimSpace(reason), ".")
}

// engineWaitingMessage is the reason shown on a queued job while its engine is held.
func engineWaitingMessage(engine string, err error) string {
	return fmt.Sprintf("Waiting for %s: %s. GoDownloader retries automatically.", engineDisplayName(engine), engineUnavailableReason(err))
}

func engineDisplayName(engine string) string {
	switch engine {
	case "aria2":
		return "aria2"
	case "qbittorrent":
		return "qBittorrent"
	case string(EngineFamilyTorrent):
		return "the built-in torrent engine"
	case "ytdlp":
		return "yt-dlp"
	case string(EngineFamilyNativeHTTP):
		return "the built-in HTTP engine"
	}
	return engine
}

// isDirectHTTPEngine reports whether engine downloads plain HTTP(S) links (aria2 or the built-in engine).
func isDirectHTTPEngine(engine string) bool {
	return engine == "aria2" || engine == string(EngineFamilyNativeHTTP)
}

// directEngineNamer is implemented by engine registries that choose the engine for new plain HTTP(S) Jobs.
type directEngineNamer interface {
	DirectEngineName() string
}

// directEngineChooser is implemented by engine registries that take the engine for plain HTTP(S) links as a choice.
type directEngineChooser interface {
	DetectWith(source, direct string) string
}

// directEngineSetter is implemented by engine registries whose direct-download engine can be changed at runtime.
type directEngineSetter interface {
	SetDirectEngine(name string)
}

// holdEngine records an outage of engine and returns the hold duration. Consecutive outages double the delay up
// to engineHoldMax; a successful dispatch clears it (releaseEngineHold).
func (s *Scheduler) holdEngine(engine string, cause error) time.Duration {
	now := s.now() // s.now takes s.mu: read the clock before locking
	s.mu.Lock()
	if s.engineHolds == nil {
		s.engineHolds = make(map[string]*engineHold)
	}
	h := s.engineHolds[engine]
	if h == nil {
		h = &engineHold{delay: engineHoldInitial}
		s.engineHolds[engine] = h
	} else if h.delay < engineHoldMax {
		h.delay *= 2
		if h.delay > engineHoldMax {
			h.delay = engineHoldMax
		}
	}
	h.until = now.Add(h.delay)
	h.reason = cause.Error()
	delay := h.delay
	s.mu.Unlock()

	log.Printf("scheduler: engine %s unavailable, holding its queued jobs for %s: %v", engine, delay, cause)
	time.AfterFunc(delay, s.Kick)
	return delay
}

// engineHeld reports whether engine is in an outage hold at the scheduler's current time.
func (s *Scheduler) engineHeld(engine string) bool {
	now := s.now() // s.now takes s.mu: read the clock before locking
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.engineHolds[engine]
	return h != nil && now.Before(h.until)
}

// releaseEngineHold clears the outage state of engine after it served a dispatch.
func (s *Scheduler) releaseEngineHold(engine string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.engineHolds[engine]; ok {
		delete(s.engineHolds, engine)
		log.Printf("scheduler: engine %s is available again", engine)
	}
}

// EngineHoldReason returns the current outage reason of engine, or "" when it is not held.
func (s *Scheduler) EngineHoldReason(engine string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.engineHolds[engine]; h != nil {
		return h.reason
	}
	return ""
}

// keepQueuedForEngineOutage leaves a job whose dispatch hit an engine outage QUEUED (queue entry untouched) and
// records the waiting reason on it. A transition that committed meanwhile (cancel, pause, delete) wins.
func (s *Scheduler) keepQueuedForEngineOutage(current *Job, observed JobStatus, cause error) {
	s.holdEngine(current.Engine, cause)
	msg := engineWaitingMessage(current.Engine, cause)
	if current.Status == StatusQueued && current.Error == msg {
		return
	}
	current.Status = StatusQueued
	current.Error = msg
	current.SpeedBytesPerSecond = 0
	current.ETASeconds = 0
	current.UpdatedAt = time.Now()
	won, err := s.saveIfStatus(s.ctx, current, observed)
	if err != nil {
		log.Printf("scheduler: failed to record engine-wait reason for job %s: %v", current.ID, err)
		return
	}
	if won {
		s.publish(EventJobUpdated, current)
	}
}
