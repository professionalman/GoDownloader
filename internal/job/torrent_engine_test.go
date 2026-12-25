package job

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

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

func (e *ownTorrentEngine) Cancel(_ context.Context, j *Job) error {
	e.note("cancel " + j.EngineID)
	return nil
}

func (e *ownTorrentEngine) RemoveTorrent(_ context.Context, infoHash string, _ bool) error {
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
			want = want[:1]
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
