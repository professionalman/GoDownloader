package job

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// pollNow runs one monitor tick with the poll throttle cleared, so every call polls the engine.
func pollNow(mon *Monitor, id string) {
	mon.mu.Lock()
	delete(mon.lastPolled, id)
	mon.mu.Unlock()
	mon.tick(context.Background())
}

func updatesWithError(env *raceEnv, id, prefix string) int {
	env.bus.mu.Lock()
	defer env.bus.mu.Unlock()
	n := 0
	for _, ev := range env.bus.events {
		if ev.Job.ID == id && ev.Type == EventJobUpdated && strings.HasPrefix(ev.Job.Error, prefix) {
			n++
		}
	}
	return n
}

// OBS-9 (Stage C): an active download whose engine becomes unreachable is held with a visible reason instead of
// being failed after five polls, and continues (reason cleared) when the engine answers again.
func TestOBS9_ActiveDownloadSurvivesEngineOutage(t *testing.T) {
	env := newRaceEnv(t)
	env.running(t, "o9")
	mon := NewMonitor(env.m, time.Second)

	var mu sync.Mutex
	down := true
	env.eng.statusFunc = func(ctx context.Context, j *Job) (*EngineStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			// Shaped like aria2.UnavailableError: full text with the transport error, plus a short Summary().
			return nil, wrapErr("aria2 tellStatus failed", &summaryErr{
				full:    "aria2 is not reachable at http://127.0.0.1:6800/jsonrpc: dial tcp: connection refused",
				summary: "aria2 is not reachable at http://127.0.0.1:6800/jsonrpc."})
		}
		return progress(60), nil
	}

	for i := 0; i < 3*maxConsecutiveFailures; i++ {
		pollNow(mon, "o9")
	}
	j, _ := env.repo.GetByID(context.Background(), "o9")
	if j.Status != StatusDownloading {
		t.Fatalf("active download failed during an engine outage: status=%s error=%q", j.Status, j.Error)
	}
	const want = "Connection to aria2 lost: aria2 is not reachable at http://127.0.0.1:6800/jsonrpc. GoDownloader reconnects automatically."
	if j.Error != want {
		t.Fatalf("outage reason = %q, want %q", j.Error, want)
	}
	if !env.active("o9") {
		t.Fatal("held job left the active set")
	}
	if n := updatesWithError(env, "o9", activeOutagePrefix); n != 1 {
		t.Fatalf("expected exactly one update announcing the outage (no per-poll spam), got %d", n)
	}

	mu.Lock()
	down = false
	mu.Unlock()
	pollNow(mon, "o9")
	j, _ = env.repo.GetByID(context.Background(), "o9")
	if j.Status != StatusDownloading || j.Error != "" || j.Progress != 60 {
		t.Fatalf("after reconnect: status=%s error=%q progress=%v", j.Status, j.Error, j.Progress)
	}
	if active := env.m.GetActiveJobs()["o9"]; active == nil || active.Error != "" {
		t.Fatalf("active entry still carries the outage reason: %+v", active)
	}
}

// The hold is bounded: an engine unreachable for longer than maxActiveEngineOutage fails the job as before.
func TestOBS9_OutageLongerThanLimitFailsJob(t *testing.T) {
	env := newRaceEnv(t)
	env.running(t, "o9max")
	mon := NewMonitor(env.m, time.Second)
	env.eng.statusFunc = func(ctx context.Context, j *Job) (*EngineStatus, error) {
		return nil, &testUnavailableErr{msg: "qBittorrent is not reachable"}
	}
	pollNow(mon, "o9max")
	mon.mu.Lock()
	mon.outageSince["o9max"] = time.Now().Add(-maxActiveEngineOutage - time.Second)
	mon.mu.Unlock()
	pollNow(mon, "o9max")
	j, _ := env.repo.GetByID(context.Background(), "o9max")
	if j.Status != StatusFailed {
		t.Fatalf("outage beyond the limit must fail the job, got %s", j.Status)
	}
	if env.active("o9max") {
		t.Fatal("failed job still active")
	}
}

// A task the engine reports as gone (not an outage) still fails through the normal failure count.
func TestOBS9_TaskErrorsStillFailAfterThreshold(t *testing.T) {
	env := newRaceEnv(t)
	env.running(t, "o9gone")
	mon := NewMonitor(env.m, time.Second)
	env.eng.statusFunc = func(ctx context.Context, j *Job) (*EngineStatus, error) {
		return nil, errors.New("aria2 tellStatus failed: aria2 error 1: GID 0123 is not found")
	}
	for i := 0; i < maxConsecutiveFailures; i++ {
		pollNow(mon, "o9gone")
	}
	if j, _ := env.repo.GetByID(context.Background(), "o9gone"); j.Status != StatusFailed {
		t.Fatalf("a vanished task must still fail after %d polls, got %s", maxConsecutiveFailures, j.Status)
	}
}

// Queued-job waiting reason uses the engine's short summary when available and never doubles the period.
func TestEngineWaitingMessage_UsesSummaryWithoutDoublePeriod(t *testing.T) {
	msg := engineWaitingMessage("qbittorrent", wrapErr("start", &summaryErr{full: "qBittorrent is not reachable at X: dial tcp: refused.", summary: "qBittorrent is not reachable at X (is qBittorrent running?)"}))
	if msg != "Waiting for qBittorrent: qBittorrent is not reachable at X (is qBittorrent running?). GoDownloader retries automatically." {
		t.Fatalf("unexpected message: %q", msg)
	}
	plain := engineWaitingMessage("aria2", &testUnavailableErr{msg: "down."})
	if strings.Contains(plain, "..") {
		t.Fatalf("double period: %q", plain)
	}
}

type summaryErr struct{ full, summary string }

func (e *summaryErr) Error() string           { return e.full }
func (e *summaryErr) Summary() string         { return e.summary }
func (e *summaryErr) EngineUnavailable() bool { return true }

// C2b (Stage C): cancelling a torrent job that waits for file selection removes the torrent GoDownloader added to
// qBittorrent - only when ownership is proven (category + job tag), and never with its files.
func TestC2b_CancelAwaitingSelectionRemovesOwnedTorrentOnly(t *testing.T) {
	cases := []struct {
		name       string
		ownership  *TorrentOwnership
		wantRemove bool
	}{
		{"owned by this job", &TorrentOwnership{Category: "godownloader", Tags: []string{"c2b-job"}}, true},
		{"external torrent", &TorrentOwnership{Category: "linux-isos"}, false},
		{"godownloader category, other job", &TorrentOwnership{Category: "godownloader", Tags: []string{"job_other"}}, false},
		{"already gone", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _, cleanup, torrentEng := setupManagerTest(t)
			t.Cleanup(cleanup)
			m.engines.(*fakeEngineRegistry).engines["qbittorrent"] = torrentEng
			var removed []string
			var removedWithFiles bool
			torrentEng.getOwnershipFunc = func(hash string) (*TorrentOwnership, error) { return tc.ownership, nil }
			torrentEng.removeTorrentFunc = func(hash string, deleteFiles bool) error {
				removed = append(removed, hash)
				removedWithFiles = removedWithFiles || deleteFiles
				return nil
			}
			now := time.Now()
			j := &Job{ID: "c2b-job", Source: "magnet:?xt=urn:btih:c2b", Name: "t", Type: TypeTorrent, Engine: "qbittorrent",
				EngineID: "c2bhash", Status: StatusAwaitingSelection, CreatedAt: now, UpdatedAt: now}
			if err := m.repo.Create(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			got, err := m.Cancel(context.Background(), j.ID)
			if err != nil || got.Status != StatusCancelled {
				t.Fatalf("cancel: %v %+v", err, got)
			}
			if tc.wantRemove != (len(removed) == 1 && removed[0] == "c2bhash") {
				t.Fatalf("removed=%v, want removal=%v", removed, tc.wantRemove)
			}
			if removedWithFiles {
				t.Fatal("a cancelled job's torrent must never be removed with its files")
			}
		})
	}
}

func TestTorrentOwnedByJob(t *testing.T) {
	if torrentOwnedByJob(nil, "j") || torrentOwnedByJob(&TorrentOwnership{Category: "GODOWNLOADER", Tags: []string{"j"}}, "j") {
		t.Fatal("ownership requires the exact godownloader category")
	}
	if !torrentOwnedByJob(&TorrentOwnership{Category: "godownloader", Tags: []string{"x", "j"}}, "j") {
		t.Fatal("category plus job tag is ownership")
	}
}
