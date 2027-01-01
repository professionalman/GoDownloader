package job

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
)

const testMagnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"

// ownTorrentEngine stands for the built-in torrent engine: it makes its own connections, so it needs the network settings
// of a job. It notes the calls that let it connect.
type ownTorrentEngine struct {
	*fakeTorrentEngine
	mu        sync.Mutex
	calls     []string
	policies  map[string]*networkpolicy.RuntimePolicy
	policyErr error
	resumeErr error
	caps      networkpolicy.EngineCapabilities
}

func (e *ownTorrentEngine) note(call string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, call)
}

func (e *ownTorrentEngine) noted() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

func (e *ownTorrentEngine) Capabilities() networkpolicy.EngineCapabilities { return e.caps }

func (e *ownTorrentEngine) SetTorrentPolicy(_ context.Context, jobID string, policy *networkpolicy.RuntimePolicy) error {
	e.note("policy " + jobID)
	if e.policyErr == nil {
		e.mu.Lock()
		e.policies[jobID] = policy
		e.mu.Unlock()
	}
	return e.policyErr
}

func (e *ownTorrentEngine) AddMagnet(ctx context.Context, magnet, savePath, jobID string) (string, error) {
	e.note("add " + jobID)
	return e.fakeTorrentEngine.AddMagnet(ctx, magnet, savePath, jobID)
}

func (e *ownTorrentEngine) StartDownload(ctx context.Context, infoHash string) error {
	e.note("start " + infoHash)
	return e.fakeTorrentEngine.StartDownload(ctx, infoHash)
}

func (e *ownTorrentEngine) Resume(_ context.Context, j *Job) error {
	e.note("resume " + j.EngineID)
	return e.resumeErr
}

func (e *ownTorrentEngine) AdoptTorrent(_ context.Context, infoHash, jobID string) error {
	e.note("adopt " + infoHash + " " + jobID)
	return nil
}

func (e *ownTorrentEngine) Cancel(_ context.Context, j *Job) error {
	e.note("cancel " + j.EngineID)
	return nil
}

func (e *ownTorrentEngine) RemoveTorrent(_ context.Context, infoHash string, deleteFiles bool) error {
	if deleteFiles {
		infoHash += " with files"
	}
	e.note("remove " + infoHash)
	return nil
}

func (e *ownTorrentEngine) Shutdown() { e.note("shutdown") }

// twoTorrentRegistry has both torrent engines and a choice.
type twoTorrentRegistry struct {
	*fakeEngineRegistry
	chosen string
}

func (r *twoTorrentRegistry) TorrentEngineName() string { return r.chosen }
func (r *twoTorrentRegistry) SetTorrentEngine(name string) {
	if name != "" {
		r.chosen = name
	}
}
func (r *twoTorrentRegistry) Detect(url string) string {
	if name := r.fakeEngineRegistry.Detect(url); name != "qbittorrent" {
		return name
	}
	return r.chosen
}

func setupTwoTorrentEngines(t *testing.T) (*Manager, *ownTorrentEngine, *fakeTorrentEngine, *twoTorrentRegistry) {
	t.Helper()
	m, _, _, cleanup, qbit := setupManagerTest(t)
	t.Cleanup(cleanup)
	own := &ownTorrentEngine{
		fakeTorrentEngine: &fakeTorrentEngine{fakeEngine: &fakeEngine{}},
		policies:          map[string]*networkpolicy.RuntimePolicy{},
		caps: networkpolicy.EngineCapabilities{Pause: true, Resume: true, Cancel: true, Retry: true, Proxy: true, PerJobDownloadLimit: true,
			ProxyProtocols: []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolSOCKS5}},
	}
	registry := &twoTorrentRegistry{fakeEngineRegistry: m.engines.(*fakeEngineRegistry), chosen: "torrent"}
	registry.engines["torrent"] = own
	m.engines = registry
	return m, own, qbit, registry
}

func TestNewTorrentGoesToTheChosenEngine(t *testing.T) {
	ctx := context.Background()
	for _, chosen := range []string{"torrent", "qbittorrent"} {
		m, _, _, registry := setupTwoTorrentEngines(t)
		registry.chosen = chosen
		j, err := m.Create(ctx, testMagnet)
		if err != nil || j.Engine != chosen || j.Type != TypeTorrent {
			t.Fatalf("chosen %s: %+v (%v)", chosen, j, err)
		}
	}

	m, _, _, registry := setupTwoTorrentEngines(t)
	delete(registry.engines, "torrent")
	if _, err := m.Create(ctx, testMagnet); err == nil || err.Error() != "The built-in torrent engine is not available." {
		t.Fatalf("the message must name the missing engine: %v", err)
	}
}

func TestTorrentEngineGetsThePolicyBeforeTheMagnetLink(t *testing.T) {
	ctx := context.Background()
	add := func(t *testing.T, m *Manager) *Job {
		_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", Status: StatusAnalyzing, Source: testMagnet,
			NetworkPolicy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: "proxy", Port: 1080}}})
		m.acquireTorrentMetadata("a", testMagnet, "")
		j, _ := m.repo.GetByID(ctx, "a")
		return j
	}

	m, own, _, _ := setupTwoTorrentEngines(t)
	own.isStopped = true
	if j := add(t, m); j.Status != StatusAwaitingSelection {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	if calls := own.noted(); len(calls) < 2 || calls[0] != "policy a" || calls[1] != "add a" {
		t.Fatalf("calls %v", calls)
	}
	if got := own.policies["a"].Policy.Proxy; got.Host != "proxy" || got.Protocol != networkpolicy.ProxyProtocolSOCKS5 {
		t.Fatalf("proxy %+v", got)
	}

	m, own, _, _ = setupTwoTorrentEngines(t)
	own.policyErr = errors.New("proxy address is wrong")
	if j := add(t, m); j.Status != StatusFailed || !strings.Contains(j.Error, "proxy address is wrong") {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	if calls := own.noted(); !slices.Equal(calls, []string{"policy a"}) {
		t.Fatalf("the torrent must not be added without its network settings: %v", calls)
	}

	m, own, _, _ = setupTwoTorrentEngines(t)
	own.caps.ProxyProtocols = []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP}
	if j := add(t, m); j.Status != StatusFailed || !strings.Contains(j.Error, "Torrents work only with HTTP and SOCKS5 proxies") || len(own.noted()) != 0 {
		t.Fatalf("got %s %q, calls %v", j.Status, j.Error, own.noted())
	}
}

// After a restart the engine has the torrent already, stopped. Only one whose files are not known goes on.
func TestMetadataLookupGoesOnAfterARestart(t *testing.T) {
	ctx := context.Background()
	hash := strings.TrimPrefix(testMagnet, "magnet:?xt=urn:btih:")
	for _, known := range []bool{false, true} {
		m, own, _, _ := setupTwoTorrentEngines(t)
		own.isStopped = true
		own.getOwnershipFunc = func(string) (*TorrentOwnership, error) {
			return &TorrentOwnership{Category: "godownloader", Tags: []string{"a"}}, nil
		}
		own.getFilesFunc = func(string) ([]TorrentFile, error) {
			if !known && !slices.Contains(own.noted(), "resume "+hash) {
				return nil, nil
			}
			return []TorrentFile{{Path: "f", Size: 1}}, nil
		}
		_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", Status: StatusAnalyzing, Source: testMagnet})
		m.acquireTorrentMetadata("a", testMagnet, "")
		if j, _ := m.repo.GetByID(ctx, "a"); j.Status != StatusAwaitingSelection {
			t.Fatalf("known %v: %s %q", known, j.Status, j.Error)
		}
		want := []string{"policy a", "resume " + hash}
		if known {
			want = []string{"policy a", "adopt " + hash + " a"}
		}
		if calls := own.noted(); !slices.Equal(calls, want) {
			t.Fatalf("known %v: calls %v", known, calls)
		}
	}
}

func TestRecoveryStartsTorrentsOfTheBuiltInEngineAgain(t *testing.T) {
	ctx := context.Background()
	recovered := func(t *testing.T, status JobStatus, change func(*ownTorrentEngine)) (*Job, *ownTorrentEngine) {
		m, own, _, _ := setupTwoTorrentEngines(t)
		own.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
			if slices.Contains(own.noted(), "resume hash") {
				return &EngineStatus{Status: status}, nil
			}
			return &EngineStatus{Status: StatusPaused, RawState: "stoppedDL"}, nil
		}
		if change != nil {
			change(own)
		}
		_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", EngineID: "hash", Status: status, SeedAfterComplete: true, Source: testMagnet})
		_ = m.torrentRepo.CreateTorrentJob(ctx, &TorrentJobRecord{JobID: "a", InfoHash: "hash", SeedAfterComplete: true})
		m.recover(ctx)
		j, _ := m.repo.GetByID(ctx, "a")
		return j, own
	}

	for _, status := range []JobStatus{StatusDownloading, StatusSeeding} {
		j, own := recovered(t, status, nil)
		if calls := own.noted(); j.Status != status || !slices.Equal(calls, []string{"policy a", "resume hash"}) {
			t.Fatalf("%s: got %s %q, calls %v", status, j.Status, j.Error, calls)
		}
	}
	for _, status := range []JobStatus{StatusPaused, StatusAwaitingSelection} {
		if j, own := recovered(t, status, nil); j.Status != status || len(own.noted()) != 0 {
			t.Fatalf("%s must stay stopped: got %s, calls %v", status, j.Status, own.noted())
		}
	}

	j, own := recovered(t, StatusDownloading, func(e *ownTorrentEngine) { e.policyErr = errors.New("no proxy") })
	if calls := own.noted(); j.Status != StatusPaused || !strings.Contains(j.Error, "no proxy") || !slices.Equal(calls, []string{"policy a"}) {
		t.Fatalf("without network settings the torrent must not connect: %s %q, calls %v", j.Status, j.Error, calls)
	}
	if j, _ := recovered(t, StatusDownloading, func(e *ownTorrentEngine) { e.resumeErr = errors.New("torrent not found") }); j.Status != StatusFailed || !strings.Contains(j.Error, "torrent not found") {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	if j, _ := recovered(t, StatusDownloading, func(e *ownTorrentEngine) { e.resumeErr = errors.New("connect its drive") }); j.Status != StatusPaused || !strings.Contains(j.Error, "connect its drive") {
		t.Fatalf("a drive that is not connected must pause the job: %s %q", j.Status, j.Error)
	}
}

// What a torrent has loaded stays when a retry fails before its download starts.
func TestFailedRetryKeepsTheData(t *testing.T) {
	ctx := context.Background()
	m, own, _, _ := setupTwoTorrentEngines(t)
	own.getOwnershipFunc = func(string) (*TorrentOwnership, error) {
		return &TorrentOwnership{Category: "godownloader", Tags: []string{"a"}}, nil
	}
	own.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
		return &EngineStatus{Status: StatusFailed, RawState: "error", Error: "drive"}, nil
	}
	own.getTorrentInfoFunc = func(string) (*TorrentInfo, error) { return nil, errors.New("drive") }
	_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", Status: StatusAnalyzing, Source: testMagnet})
	m.acquireTorrentMetadata("a", testMagnet, "")
	if j, _ := m.repo.GetByID(ctx, "a"); j.Status != StatusFailed {
		t.Fatalf("got %s %q", j.Status, j.Error)
	}
	for _, call := range own.noted() {
		if strings.HasPrefix(call, "remove") {
			t.Fatalf("the data was removed: %v", own.noted())
		}
	}
}

// The space that a torrent already uses is not needed again.
func TestRetryNeedsOnlyTheMissingSpace(t *testing.T) {
	ctx := context.Background()
	m, own, _, _ := setupTwoTorrentEngines(t)
	drive := &regressionMockStorage{}
	m.storageService = drive
	own.getFilesFunc = func(string) ([]TorrentFile, error) {
		return []TorrentFile{{Index: 0, Path: "a", Size: 1000, Progress: 90, Selected: true}, {Index: 1, Path: "b", Size: 500, Progress: 100, Selected: true}}, nil
	}
	_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", EngineID: "h", Status: StatusAwaitingSelection})
	drive.preflightErrToReturn = errors.New("stop here")
	_, _ = m.StartTorrentWithPolicy(ctx, "a", []TorrentFileSelection{{Index: 0, Priority: PriorityNormal}, {Index: 1, Priority: PrioritySkip}},
		networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone})
	if drive.lastPreflightTotal != 1000 || drive.lastPreflightComp != 900 {
		t.Fatalf("total %d, loaded %d", drive.lastPreflightTotal, drive.lastPreflightComp)
	}
}

func TestDeleteTouchesOnlyTheTorrentOfTheJob(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name           string
		status         JobStatus
		loaded         int64
		owner          string // job that the torrent in the engine belongs to
		other          JobStatus
		withFiles      bool
		calls          []string
		fileMustRemain bool
	}{
		{"torrent of another job", StatusFailed, 0, "b", StatusDownloading, false, nil, true},
		{"torrent and files of another job", StatusFailed, 10, "b", StatusDownloading, true, nil, true},
		{"finished files of another job", StatusCancelled, 10, "", StatusCompleted, true, []string{"remove h"}, true},
		{"own torrent, the engine deletes", StatusFailed, 0, "a", "", true, []string{"remove h with files"}, true},
		{"own torrent, files also of another job", StatusFailed, 10, "a", StatusDownloading, true, []string{"remove h"}, true},
		{"own torrent, files stay", StatusFailed, 10, "a", "", false, []string{"remove h"}, true},
		{"never written", StatusCancelled, 0, "", "", true, []string{"remove h"}, true},
		{"finished file of a cancelled torrent", StatusCancelled, 10, "", "", true, []string{"remove h"}, false},
		{"completed", StatusCompleted, 4, "", "", true, []string{"remove h"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, own, _, _ := setupTwoTorrentEngines(t)
			own.getOwnershipFunc = func(string) (*TorrentOwnership, error) {
				if c.owner == "" {
					return nil, nil
				}
				return &TorrentOwnership{Category: "godownloader", Tags: []string{c.owner}}, nil
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "film.mkv")
			if err := os.WriteFile(path, []byte("film"), 0o644); err != nil {
				t.Fatal(err)
			}
			repo := m.torrentRepo.(*fakeTorrentRepository)
			add := func(id string, status JobStatus) {
				_ = m.repo.Create(ctx, &Job{ID: id, Type: TypeTorrent, Engine: "torrent", EngineID: "h", Status: status, DestinationDir: dir, CompletedBytes: c.loaded})
				repo.torrentJobs[id] = &TorrentJobRecord{JobID: id, InfoHash: "h"}
				repo.torrentFiles[id] = []TorrentFileRecord{{JobID: id, Path: "film.mkv", Size: 4, Selected: true}}
			}
			add("a", c.status)
			if c.other != "" {
				add("b", c.other)
			}
			if err := m.Delete(ctx, "a", DeleteJobOptions{DeleteFiles: c.withFiles}); err != nil {
				t.Fatal(err)
			}
			if calls := own.noted(); !slices.Equal(calls, c.calls) {
				t.Errorf("calls %v, want %v", calls, c.calls)
			}
			if _, err := os.Stat(path); (err == nil) != c.fileMustRemain {
				t.Errorf("the file: %v", err)
			}
		})
	}
}

func TestDeleteWaitsUntilTheOwnerIsKnown(t *testing.T) {
	ctx := context.Background()
	m, own, _, _ := setupTwoTorrentEngines(t)
	own.getOwnershipFunc = func(string) (*TorrentOwnership, error) { return nil, errors.New("no answer") }
	_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", EngineID: "h", Status: StatusFailed})
	if err := m.Delete(ctx, "a", DeleteJobOptions{}); err == nil || len(own.noted()) != 0 {
		t.Fatalf("got %v, calls %v", err, own.noted())
	}
	if j, _ := m.repo.GetByID(ctx, "a"); j == nil {
		t.Fatal("the job is gone")
	}
}

func TestRetryRemembersWhatTheTorrentHas(t *testing.T) {
	own, other := &Job{Type: TypeTorrent, Engine: "torrent", CompletedBytes: 5}, &Job{Type: TypeTorrent, Engine: "qbittorrent", CompletedBytes: 5}
	resetForRetry(own)
	resetForRetry(other)
	if own.CompletedBytes != 5 || other.CompletedBytes != 0 {
		t.Fatalf("built-in %d, qBittorrent %d", own.CompletedBytes, other.CompletedBytes)
	}
}

// The torrents in qBittorrent stay there when the built-in engine is chosen for new ones.
func TestExistingTorrentsKeepQBittorrent(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, status JobStatus) (*Manager, *ownTorrentEngine, *[]string) {
		m, own, qbit, _ := setupTwoTorrentEngines(t)
		calls := &[]string{}
		qbit.resumeFunc = func(_ context.Context, j *Job) error { *calls = append(*calls, "resume "+j.EngineID); return nil }
		qbit.cancelFunc = func(_ context.Context, j *Job) error { *calls = append(*calls, "cancel "+j.EngineID); return nil }
		qbit.removeTorrentFunc = func(hash string, _ bool) error { *calls = append(*calls, "remove "+hash); return nil }
		qbit.getOwnershipFunc = func(string) (*TorrentOwnership, error) {
			return &TorrentOwnership{Category: "godownloader", Tags: []string{"old"}}, nil
		}
		_ = m.repo.Create(ctx, &Job{ID: "old", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "hash", Status: status, Source: testMagnet, SeedAfterComplete: true})
		_ = m.torrentRepo.CreateTorrentJob(ctx, &TorrentJobRecord{JobID: "old", InfoHash: "hash"})
		return m, own, calls
	}
	check := func(t *testing.T, own *ownTorrentEngine, calls *[]string, want string) {
		t.Helper()
		if len(own.noted()) != 0 {
			t.Fatalf("the built-in engine was asked for a torrent of qBittorrent: %v", own.noted())
		}
		if want != "" && !slices.Contains(*calls, want) {
			t.Fatalf("calls to qBittorrent %v, want %q", *calls, want)
		}
	}

	t.Run("resume", func(t *testing.T) {
		m, own, calls := setup(t, StatusPaused)
		if j, err := m.Resume(ctx, "old"); err != nil || j.Status != StatusDownloading {
			t.Fatalf("%+v (%v)", j, err)
		}
		check(t, own, calls, "resume hash")
	})
	t.Run("cancel", func(t *testing.T) {
		m, own, calls := setup(t, StatusDownloading)
		if _, err := m.Cancel(ctx, "old"); err != nil {
			t.Fatal(err)
		}
		check(t, own, calls, "cancel hash")
	})
	t.Run("cancel before the start", func(t *testing.T) {
		m, own, calls := setup(t, StatusAwaitingSelection)
		m.removeOwnedTorrentAfterCancel(ctx, &Job{ID: "old", Engine: "qbittorrent", EngineID: "hash"})
		check(t, own, calls, "remove hash")
	})
	t.Run("delete", func(t *testing.T) {
		m, own, calls := setup(t, StatusFailed)
		if err := m.Delete(ctx, "old", DeleteJobOptions{}); err != nil {
			t.Fatal(err)
		}
		check(t, own, calls, "remove hash")
	})
	t.Run("recovery", func(t *testing.T) {
		m, own, calls := setup(t, StatusDownloading)
		m.recover(ctx)
		if j, _ := m.repo.GetByID(ctx, "old"); j.Status != StatusDownloading {
			t.Fatalf("got %s %q", j.Status, j.Error)
		}
		check(t, own, calls, "")
		if len(*calls) != 0 {
			t.Fatalf("qBittorrent runs by itself, nothing to do: %v", *calls)
		}
	})
}

func TestResumeGivesTheBuiltInEngineThePolicyFirst(t *testing.T) {
	ctx := context.Background()
	m, own, _, _ := setupTwoTorrentEngines(t)
	_ = m.repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", EngineID: "hash", Status: StatusPaused, Source: testMagnet})
	if _, err := m.Resume(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if calls := own.noted(); !slices.Equal(calls, []string{"policy a", "resume hash"}) {
		t.Fatalf("calls %v", calls)
	}
	m.Stop()
	if calls := own.noted(); calls[len(calls)-1] != "shutdown" {
		t.Fatalf("not shut down with the app: %v", calls)
	}
}

func TestQBittorrentMattersOnlyToSomeoneWhoUsesIt(t *testing.T) {
	ctx := context.Background()
	m, _, _, registry := setupTwoTorrentEngines(t)
	delete(registry.engines, "qbittorrent") // not installed
	m.SetSettingsService(newSettingsSvc(t, 0))
	targets := func() []string {
		var out []string
		for _, r := range m.ReconcileNetworkPoliciesWithResults(ctx) {
			if r.Target == "qbittorrent" || r.Target == "Built-in torrent engine" {
				out = append(out, r.Target+" "+r.Status)
			}
		}
		return out
	}
	if got := targets(); m.UsesQBittorrent(ctx) || !slices.Equal(got, []string{"Built-in torrent engine applied"}) {
		t.Fatalf("got %v", got)
	}
	_ = m.repo.Create(ctx, &Job{ID: "old", Type: TypeTorrent, Engine: "qbittorrent", Status: StatusPaused})
	if got := targets(); !m.UsesQBittorrent(ctx) || !slices.Equal(got, []string{"Built-in torrent engine applied", "qbittorrent unavailable"}) {
		t.Fatalf("an unfinished torrent is in qBittorrent: %v", got)
	}
	_ = m.repo.Update(ctx, &Job{ID: "old", Type: TypeTorrent, Engine: "qbittorrent", Status: StatusCompleted})
	if got := targets(); m.UsesQBittorrent(ctx) || len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	var choice settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(`{"network":{"torrentEngine":"qbittorrent"}}`), &choice); err != nil {
		t.Fatal(err)
	}
	if _, err := m.settings.UpdatePowerSettings(ctx, &choice); err != nil {
		t.Fatal(err)
	}
	if got := targets(); !m.UsesQBittorrent(ctx) || !slices.Equal(got, []string{"qbittorrent unavailable"}) {
		t.Fatalf("the saved choice counts at once: %v", got)
	}
}

// A torrent can finish at the moment the user pauses or cancels it. The engine has stopped or removed it by then.
func TestTorrentFinishesWhileTheUserStopsIt(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, status JobStatus) (*Manager, *ownTorrentEngine, *Job) {
		m, own, _, _ := setupTwoTorrentEngines(t)
		j := &Job{ID: "a", Type: TypeTorrent, Engine: "torrent", EngineID: "hash", Status: status, SeedAfterComplete: true, Source: testMagnet,
			SeedingPolicy: networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeUnlimited}}
		_ = m.repo.Create(ctx, j)
		_ = m.torrentRepo.CreateTorrentJob(ctx, &TorrentJobRecord{JobID: "a", InfoHash: "hash", SeedAfterComplete: true, SeedingPolicy: j.SeedingPolicy})
		m.addActive(j)
		return m, own, j
	}
	stopped := &EngineStatus{Status: StatusCompleted, Progress: 100}
	resumes := func(own *ownTorrentEngine) (n int) {
		for _, call := range own.noted() {
			if call == "resume hash" {
				n++
			}
		}
		return n
	}

	// Paused, or the limit was raised just after it was reached: the job says Seeding, so the torrent has to go on.
	for _, status := range []JobStatus{StatusDownloading, StatusSeeding} {
		m, own, j := setup(t, status)
		snapshot := *j
		m.UpdateJobFromEngine(ctx, &snapshot, stopped, false)
		for deadline := time.Now().Add(10 * time.Second); resumes(own) == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the torrent stays stopped", status)
			}
		}
		again, _ := m.repo.GetByID(ctx, "a")
		m.UpdateJobFromEngine(ctx, again, stopped, false)
		time.Sleep(50 * time.Millisecond)
		if got, _ := m.repo.GetByID(ctx, "a"); got.Status != StatusSeeding || resumes(own) != 1 {
			t.Fatalf("%s: got %s, started %d times", status, got.Status, resumes(own))
		}
		if calls := own.noted(); !slices.Equal(calls, []string{"policy a", "resume hash"}) {
			t.Fatalf("the torrent must get the present network settings before it connects: %v", calls)
		}
	}
	m, own, j := setup(t, StatusSeeding)
	own.policyErr = errors.New("no proxy")
	snapshot := *j
	m.UpdateJobFromEngine(ctx, &snapshot, stopped, false)
	for deadline := time.Now().Add(10 * time.Second); len(own.noted()) == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if calls := own.noted(); !slices.Equal(calls, []string{"policy a"}) {
		t.Fatalf("without network settings the torrent must not connect: %v", calls)
	}

	// The user ended the seeding before the engine was asked.
	m, own, j = setup(t, StatusSeeding)
	lock := m.terminalLock("a")
	lock.Lock()
	snapshot = *j
	m.UpdateJobFromEngine(ctx, &snapshot, stopped, false)
	ended := *j
	ended.Status = StatusCompleted
	_ = m.repo.Update(ctx, &ended)
	lock.Unlock()
	time.Sleep(50 * time.Millisecond)
	if n := resumes(own); n != 0 {
		t.Fatalf("a torrent that ended was started %d times", n)
	}

	m, _, _ = setup(t, StatusDownloading)
	m.repo.(*fakeJobRepository).beforeUpdateIfStatus = func(j *Job, _ JobStatus) {
		if j.Status == StatusCancelled { // the monitor was quicker
			seeding := *j
			seeding.Status = StatusSeeding
			_ = m.repo.Update(ctx, &seeding)
		}
	}
	got, err := m.Cancel(ctx, "a")
	if err != nil || got.Status != StatusCompleted {
		t.Fatalf("got %+v (%v)", got, err)
	}
	if stored, _ := m.repo.GetByID(ctx, "a"); stored.Status != StatusCompleted || stored.EngineCleanupPending {
		t.Fatalf("stored %+v", stored)
	}
}
