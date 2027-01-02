package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
)

// trackerEngine implements ITrackerController on top of fakeTorrentEngine.
type trackerEngine struct {
	*fakeTorrentEngine
	private    bool
	privacyErr error
	getErr     error
	addErr     error
	trackers   []networkpolicy.Tracker
	added      [][]string
}

func (e *trackerEngine) GetTrackers(context.Context, *Job) ([]networkpolicy.Tracker, error) {
	if e.getErr != nil {
		return nil, e.getErr
	}
	return append([]networkpolicy.Tracker(nil), e.trackers...), nil
}
func (e *trackerEngine) AddTrackers(_ context.Context, _ *Job, urls []string) error {
	if e.addErr != nil {
		return e.addErr
	}
	e.added = append(e.added, urls)
	for _, u := range urls {
		e.trackers = append(e.trackers, networkpolicy.Tracker{URL: u})
	}
	return nil
}
func (e *trackerEngine) GetTorrentPrivacy(context.Context, *Job) (bool, error) {
	return e.private, e.privacyErr
}

// ownTrackerEngine is a built-in one: it must know which trackers the user trusts, also when the torrent has them already.
type ownTrackerEngine struct{ *trackerEngine }

func (e *ownTrackerEngine) SetTorrentPolicy(context.Context, string, *networkpolicy.RuntimePolicy) error {
	return nil
}

func TestBuiltInEngineLearnsTheTrackersOfTheUser(t *testing.T) {
	m, _, _, cleanup, fte := setupManagerTest(t)
	defer cleanup()
	eng := &ownTrackerEngine{&trackerEngine{fakeTorrentEngine: fte, trackers: []networkpolicy.Tracker{{URL: "udp://a.example:80"}}}}
	m.engines.(*fakeEngineRegistry).engines["torrent"] = eng
	_ = m.repo.Create(context.Background(), &Job{ID: "t", Type: TypeTorrent, Engine: "torrent", EngineID: "h", Status: StatusDownloading})
	if _, err := m.AddTorrentTrackers(context.Background(), "t", []string{"udp://a.example:80"}); err != nil || len(eng.added) != 1 {
		t.Fatalf("err=%v added=%v", err, eng.added)
	}
}

func requireAppCode(t *testing.T, err error, code string) {
	t.Helper()
	var appErr *AppError
	if !errors.As(err, &appErr) || appErr.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestCov_AddTorrentTrackers(t *testing.T) {
	m, _, _, cleanup, fte := setupManagerTest(t)
	defer cleanup()
	ctx := context.Background()
	repo := m.repo.(*fakeJobRepository)
	reg := m.engines.(*fakeEngineRegistry)
	eng := &trackerEngine{fakeTorrentEngine: fte, trackers: []networkpolicy.Tracker{{URL: "udp://a.example:80"}}}
	reg.engines["qbittorrent"] = eng
	_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusDownloading})
	_ = repo.Create(ctx, &Job{ID: "d", Type: TypeDownload, Engine: "aria2", Status: StatusDownloading})

	if _, err := m.AddTorrentTrackers(ctx, "missing", nil); err == nil {
		t.Fatal("missing job must fail")
	}
	_, err := m.AddTorrentTrackers(ctx, "d", []string{"udp://x.example:1"})
	requireAppCode(t, err, ErrInvalidJobState)
	_, err = m.AddTorrentTrackers(ctx, "t", []string{"ftp://bad.example"})
	requireAppCode(t, err, ErrInvalidTrackerURL)

	got, err := m.AddTorrentTrackers(ctx, "t", []string{"udp://a.example:80", "https://b.example/announce"})
	if err != nil {
		t.Fatal(err)
	}
	if len(eng.added) != 1 || len(eng.added[0]) != 1 || eng.added[0][0] != "https://b.example/announce" || len(got) != 2 {
		t.Fatalf("only the missing tracker must be added: added=%v got=%v", eng.added, got)
	}
	// All already present: no AddTrackers call.
	if _, err := m.AddTorrentTrackers(ctx, "t", []string{"udp://a.example:80"}); err != nil || len(eng.added) != 1 {
		t.Fatalf("no add expected, err=%v added=%v", err, eng.added)
	}

	failures := []struct {
		name  string
		setup func()
		code  string
	}{
		{"add fails", func() { eng.addErr = errors.New("x") }, ErrNetworkSettingApplicationFailed},
		{"get fails", func() { eng.getErr = errors.New("x") }, ErrNetworkSettingApplicationFailed},
		{"private", func() { eng.private = true }, ErrPrivateTorrentTrackerRejected},
		{"privacy err", func() { eng.privacyErr = errors.New("x") }, ErrNetworkSettingApplicationFailed},
	}
	for _, f := range failures {
		eng.addErr, eng.getErr, eng.private, eng.privacyErr = nil, nil, false, nil
		f.setup()
		_, err := m.AddTorrentTrackers(ctx, "t", []string{"udp://new.example:9"})
		if f.name == "add fails" {
			requireAppCode(t, err, f.code)
			continue
		}
		requireAppCode(t, err, f.code)
	}

	// Engine without tracker support and missing engine.
	reg.engines["qbittorrent"] = fte
	_, err = m.AddTorrentTrackers(ctx, "t", []string{"udp://new.example:9"})
	requireAppCode(t, err, ErrCapabilityNotSupported)
	delete(reg.engines, "qbittorrent")
	_, err = m.AddTorrentTrackers(ctx, "t", []string{"udp://new.example:9"})
	requireAppCode(t, err, ErrEngineError)

	// Snapshot path validates the job's stored custom trackers.
	reg.engines["qbittorrent"] = eng
	eng.addErr, eng.getErr, eng.private, eng.privacyErr = nil, nil, false, nil
	_, err = m.applyTorrentTrackerSnapshot(ctx, &Job{ID: "t", Engine: "qbittorrent", CustomTrackers: []string{"bad url"}})
	requireAppCode(t, err, ErrInvalidTrackerURL)
	if got, err := m.applyTorrentTrackerSnapshot(ctx, &Job{ID: "t", Engine: "qbittorrent", CustomTrackers: []string{"wss://c.example/x"}}); err != nil || got[len(got)-1].URL != "wss://c.example/x" {
		t.Fatalf("snapshot apply failed: %v %v", got, err)
	}
	requireAppCode(t, unsupportedTorrentControl("trackers"), ErrCapabilityNotSupported)
}

func TestCov_SeedingThresholdReason(t *testing.T) {
	r := 1.0
	s := int64(60)
	cases := []struct {
		mode    networkpolicy.SeedingMode
		ratio   float64
		seconds int64
		want    string
	}{
		{networkpolicy.SeedingModeRatio, 1.5, 0, "ratio"},
		{networkpolicy.SeedingModeRatio, 0.5, 100, ""},
		{networkpolicy.SeedingModeDuration, 0, 60, "duration"},
		{networkpolicy.SeedingModeDuration, 9, 10, ""},
		{networkpolicy.SeedingModeRatioOrDuration, 2, 0, "ratio"},
		{networkpolicy.SeedingModeRatioOrDuration, 0, 61, "duration"},
		{networkpolicy.SeedingModeRatioOrDuration, 0, 0, ""},
		{networkpolicy.SeedingModeUnlimited, 9, 999, ""},
	}
	for _, c := range cases {
		got := seedingThresholdReason(networkpolicy.SeedingPolicy{Mode: c.mode, RatioLimit: &r, TimeLimitSeconds: &s}, c.ratio, c.seconds)
		if got != c.want {
			t.Errorf("%s ratio=%v sec=%d: got %q want %q", c.mode, c.ratio, c.seconds, got, c.want)
		}
	}
}

func TestCov_SeedingStateHelpers(t *testing.T) {
	started := time.Now()
	var j Job
	synchronizeJobSeedingState(&j, &TorrentJobRecord{SeedAfterComplete: true, SeedingStartedAt: &started, SeedingStopReason: "ratio"})
	if j.SeedingPolicy.Mode != networkpolicy.SeedingModeUnlimited || !j.SeedAfterComplete || j.SeedingStartedAt == &started || !j.SeedingStartedAt.Equal(started) || j.SeedingStopReason != "ratio" {
		t.Fatalf("unexpected sync: %+v", j)
	}
	synchronizeJobSeedingState(&j, &TorrentJobRecord{})
	if j.SeedingPolicy.Mode != networkpolicy.SeedingModeNone || j.SeedingStartedAt != nil {
		t.Fatalf("expected none mode: %+v", j.SeedingPolicy)
	}
	if c := cloneJobSeedingState(nil); c.ID != "" {
		t.Fatal("nil clone must be zero")
	}
	src := &Job{ID: "x", CustomTrackers: []string{"a"}}
	c := cloneJobSeedingState(src)
	c.CustomTrackers[0] = "b"
	if src.CustomTrackers[0] != "a" {
		t.Fatal("clone must deep-copy trackers")
	}
}

func TestCov_UpdateSeedingPolicyErrors(t *testing.T) {
	ctx := context.Background()
	unlimited := networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeUnlimited}

	m, repo, torrentRepo, _, engine, j := setupSeedingPolicyJob(t, StatusDownloading)
	_, err := m.UpdateSeedingPolicy(ctx, j.ID, networkpolicy.SeedingPolicy{Mode: "bogus"})
	requireAppCode(t, err, ErrInvalidSeedingPolicy)
	_, err = m.UpdateSeedingPolicy(ctx, "missing", unlimited)
	requireAppCode(t, err, ErrJobNotFound)

	_ = repo.Create(ctx, &Job{ID: "plain", Type: TypeDownload, Status: StatusDownloading})
	_, err = m.UpdateSeedingPolicy(ctx, "plain", unlimited)
	requireAppCode(t, err, ErrInvalidJobState)
	_ = repo.Create(ctx, &Job{ID: "done", Type: TypeTorrent, Status: StatusCompleted})
	_, err = m.UpdateSeedingPolicy(ctx, "done", unlimited)
	requireAppCode(t, err, ErrInvalidJobState)
	_ = repo.Create(ctx, &Job{ID: "norec", Type: TypeTorrent, Status: StatusQueued})
	_, err = m.UpdateSeedingPolicy(ctx, "norec", unlimited)
	requireAppCode(t, err, ErrInternalError)

	engine.applyFailure = len(engine.applied) + 1
	_, err = m.UpdateSeedingPolicy(ctx, j.ID, unlimited)
	requireAppCode(t, err, ErrSeedingPolicyApplicationFailed)
	engine.applyFailure = 0

	reg := m.engines.(*fakeEngineRegistry)
	reg.engines["qbittorrent"] = engine.fakeTorrentEngine
	_, err = m.UpdateSeedingPolicy(ctx, j.ID, unlimited)
	requireAppCode(t, err, ErrCapabilityNotSupported)
	delete(reg.engines, "qbittorrent")
	_, err = m.UpdateSeedingPolicy(ctx, j.ID, unlimited)
	requireAppCode(t, err, ErrEngineError)

	m.torrentRepo = nil
	_, err = m.UpdateSeedingPolicy(ctx, j.ID, unlimited)
	requireAppCode(t, err, ErrInternalError)
	_ = torrentRepo
}

// limitEngine implements download + upload limit controllers with injectable failures.
type limitEngine struct {
	*fakeEngine
	caps      networkpolicy.EngineCapabilities
	downErr   error
	upErr     error
	globalErr error
	down, up  []int64
	global    []int64
}

func (e *limitEngine) Capabilities() networkpolicy.EngineCapabilities { return e.caps }
func (e *limitEngine) GetDownloadLimit(context.Context, *Job) (int64, error) {
	return 0, nil
}
func (e *limitEngine) SetDownloadLimit(_ context.Context, _ *Job, v int64) error {
	e.down = append(e.down, v)
	return e.downErr
}
func (e *limitEngine) GetUploadLimit(context.Context, *Job) (int64, error) { return 0, nil }
func (e *limitEngine) SetUploadLimit(_ context.Context, _ *Job, v int64) error {
	e.up = append(e.up, v)
	return e.upErr
}
func (e *limitEngine) GetGlobalDownloadLimit(context.Context) (int64, error) { return 0, nil }
func (e *limitEngine) SetGlobalDownloadLimit(_ context.Context, v int64) error {
	e.global = append(e.global, v)
	return e.globalErr
}

func TestCov_CapabilityQueries(t *testing.T) {
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	ctx := context.Background()
	reg := m.engines.(*fakeEngineRegistry)
	reg.engines["aria2"] = &limitEngine{fakeEngine: &fakeEngine{}, caps: networkpolicy.EngineCapabilities{Pause: true, Resume: true, Retry: true, PerJobDownloadLimit: true}}

	profiles := m.CapabilityProfiles()
	if _, ok := profiles[TypeDownload]; !ok {
		t.Fatal("download profile expected")
	}
	if _, ok := profiles[TypeTorrent]; !ok {
		t.Fatal("torrent profile expected")
	}
	if _, ok := profiles[TypeMedia]; ok {
		t.Fatal("no ytdlp engine registered: no media profile")
	}
	caps, _ := m.ResolveCapabilities([]string{"https://a.example/f", "magnet:?xt=urn:btih:abc"}, "")
	if !caps.Pause.Supported {
		t.Fatalf("intersection of pause-capable engines must support pause: %+v", caps.Pause)
	}

	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "p", Engine: "aria2", Status: StatusPaused})
	_ = repo.Create(ctx, &Job{ID: "f", Engine: "aria2", Status: StatusFailed})
	_ = repo.Create(ctx, &Job{ID: "g", Engine: "ghost", Status: StatusFailed})
	pc, err := m.JobCapabilities(ctx, "p")
	if err != nil || !pc.Resume.MutableNow || pc.Pause.MutableNow || pc.Retry.MutableNow {
		t.Fatalf("paused capabilities wrong: %+v %v", pc, err)
	}
	fc, err := m.JobCapabilities(ctx, "f")
	if err != nil || !fc.Retry.MutableNow || fc.Resume.MutableNow {
		t.Fatalf("failed capabilities wrong: %+v %v", fc, err)
	}
	_, err = m.JobCapabilities(ctx, "g")
	requireAppCode(t, err, ErrEngineError)
	_, err = m.JobCapabilities(ctx, "nope")
	requireAppCode(t, err, ErrJobNotFound)
}

func TestCov_NormalizeSourceListAndContains(t *testing.T) {
	if got, err := normalizeSourceList("a"); err != nil || len(got) != 1 {
		t.Fatal("string source")
	}
	if got, err := normalizeSourceList([]string{"a", "b"}); err != nil || len(got) != 2 {
		t.Fatal("slice source")
	}
	for _, bad := range []any{" ", []string{}, 42} {
		if _, err := normalizeSourceList(bad); err == nil {
			t.Errorf("expected error for %#v", bad)
		}
	}
	if !containsString([]string{"a", "b"}, "b") || containsString(nil, "a") {
		t.Fatal("containsString mismatch")
	}
}

func newSettingsSvc(t *testing.T, global int64) *settings.SettingsService {
	t.Helper()
	svc := settings.NewSettingsService(&applicationResultSettingsRepository{values: map[string]string{}}, t.TempDir(), t.TempDir())
	if global > 0 {
		var req settings.UpdateSettingsRequest
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"network":{"globalDownloadLimitBytesPerSecond":%d}}`, global)), &req); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.UpdatePowerSettings(context.Background(), &req); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func TestCov_UpdateNetworkLimitsBranches(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, caps networkpolicy.EngineCapabilities, status JobStatus) (*Manager, *fakeJobRepository, *limitEngine) {
		m, _, _, cleanup, _ := setupManagerTest(t)
		t.Cleanup(cleanup)
		eng := &limitEngine{fakeEngine: &fakeEngine{}, caps: caps}
		m.engines.(*fakeEngineRegistry).engines["aria2"] = eng
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "j", Engine: "aria2", EngineID: "gid", Status: status})
		return m, repo, eng
	}
	full := networkpolicy.EngineCapabilities{PerJobDownloadLimit: true, PerJobUploadLimit: true}
	v := int64(100)
	neg := int64(-1)

	m, _, _ := setup(t, full, StatusDownloading)
	_, err := m.UpdateNetworkLimits(ctx, "missing", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrJobNotFound)
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{})
	requireAppCode(t, err, ErrInvalidNetworkPolicy)
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &neg})
	requireAppCode(t, err, ErrInvalidNetworkPolicy)
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{UploadLimitBytesPerSecond: &neg})
	requireAppCode(t, err, ErrInvalidNetworkPolicy)

	// Upload limit applied live, then cached on a non-forced reapply.
	m, repo, eng := setup(t, full, StatusDownloading)
	m.SetSettingsService(newSettingsSvc(t, 50))
	j, err := m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &v, UploadLimitBytesPerSecond: &v})
	if err != nil {
		t.Fatal(err)
	}
	if j.EffectiveDownloadLimitBytesPerSecond != 50 || j.EffectiveUploadLimitBytesPerSecond != 100 || len(eng.up) != 1 || eng.up[0] != 100 {
		t.Fatalf("effective limits wrong: %+v up=%v", j, eng.up)
	}
	stored, _ := repo.GetByID(ctx, "j")
	if stored.NetworkPolicy.UploadLimitBytesPerSecond != 100 {
		t.Fatal("upload limit not persisted")
	}
	if err := m.applyJobLimits(ctx, stored, eng, false); err != nil || len(eng.up) != 1 {
		t.Fatalf("cached limit must not be re-applied: %v", eng.up)
	}

	// Engine missing / unsupported / startup-only / apply failure.
	delete(m.engines.(*fakeEngineRegistry).engines, "aria2")
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrEngineError)

	m, _, _ = setup(t, networkpolicy.EngineCapabilities{PerJobUploadLimit: true}, StatusDownloading)
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrCapabilityNotSupported)
	m, _, _ = setup(t, networkpolicy.EngineCapabilities{PerJobDownloadLimit: true}, StatusDownloading)
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{UploadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrCapabilityNotSupported)
	m, _, _ = setup(t, networkpolicy.EngineCapabilities{PerJobDownloadLimit: true, StartupOnly: map[string]bool{"downloadLimit": true}}, StatusPaused)
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrCapabilityNotSupported)

	m, _, eng = setup(t, full, StatusSeeding)
	eng.upErr = errors.New("rpc")
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{UploadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrNetworkSettingApplicationFailed)

	// Queued (inactive) job with failing persistence: no rollback, internal error.
	m, repo, eng = setup(t, full, StatusQueued)
	repo.updateErr = errors.New("db")
	_, err = m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &v})
	requireAppCode(t, err, ErrInternalError)
	if len(eng.down) != 0 {
		t.Fatal("inactive job must not touch the engine")
	}
}

func TestCov_PrepareNetworkDispatch(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	eng := &limitEngine{fakeEngine: &fakeEngine{}, caps: networkpolicy.EngineCapabilities{GlobalDownloadLimit: true}}

	// No settings service: runtime policy built from the job alone.
	j := &Job{ID: "a", Engine: "aria2", NetworkPolicy: networkpolicy.JobNetworkPolicy{DownloadLimitBytesPerSecond: 10, UploadLimitBytesPerSecond: 7}}
	if err := m.prepareNetworkDispatch(ctx, j, eng); err != nil {
		t.Fatal(err)
	}
	if j.EffectiveDownloadLimitBytesPerSecond != 10 || j.EffectiveUploadLimitBytesPerSecond != 7 || j.RuntimeNetworkPolicy() == nil {
		t.Fatalf("runtime policy not prepared: %+v", j)
	}
	// Existing runtime policy is reused.
	if err := m.prepareNetworkDispatch(ctx, j, eng); err != nil || len(eng.global) != 0 {
		t.Fatalf("no global apply without settings: %v", eng.global)
	}

	m.SetSettingsService(newSettingsSvc(t, 4096))
	eng.globalErr = errors.New("unreachable")
	requireAppCode(t, m.prepareNetworkDispatch(ctx, &Job{ID: "c", Engine: "aria2"}, eng), ErrNetworkSettingApplicationFailed)

	eng.globalErr = &testUnavailableErr{msg: "aria2 down"}
	err := m.prepareNetworkDispatch(ctx, &Job{ID: "d", Engine: "aria2"}, eng)
	if !IsEngineUnavailable(err) {
		t.Fatalf("engine outage must keep its error chain, got %v", err)
	}
	eng.globalErr = nil
	if err := m.prepareNetworkDispatch(ctx, &Job{ID: "e", Engine: "aria2"}, eng); err != nil || eng.global[len(eng.global)-1] != 4096 {
		t.Fatalf("global limit must be applied: %v %v", err, eng.global)
	}

	// Sensitive header without a secret store: the job starts without it.
	noSecret := &Job{ID: "b", Engine: "aria2", NetworkPolicy: networkpolicy.JobNetworkPolicy{HTTPHeaders: []networkpolicy.HTTPHeader{{Name: "Authorization", Sensitive: true}}}}
	if err := m.prepareNetworkDispatch(ctx, noSecret, eng); err != nil || len(noSecret.RuntimeNetworkPolicy().HeaderValues) != 0 {
		t.Fatalf("missing secret: %v %+v", err, noSecret.RuntimeNetworkPolicy())
	}
}

func TestCov_ReconcileNetworkPolicies(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	reg := m.engines.(*fakeEngineRegistry)
	eng := &limitEngine{fakeEngine: &fakeEngine{}, caps: networkpolicy.EngineCapabilities{PerJobDownloadLimit: true}}
	reg.engines["aria2"] = eng
	reg.engines["startup"] = &limitEngine{fakeEngine: &fakeEngine{}, caps: networkpolicy.EngineCapabilities{StartupOnly: map[string]bool{"downloadLimit": true}}}
	for _, j := range []*Job{
		{ID: "a1", Engine: "aria2", EngineID: "g1", Status: StatusDownloading, NetworkPolicy: networkpolicy.JobNetworkPolicy{DownloadLimitBytesPerSecond: 11}},
		{ID: "a2", Engine: "aria2", EngineID: "g2", Status: StatusPaused, NetworkPolicy: networkpolicy.JobNetworkPolicy{DownloadLimitBytesPerSecond: 22}},
		{ID: "s", Engine: "startup", EngineID: "g3", Status: StatusDownloading},
		{ID: "ghost", Engine: "ghost", Status: StatusDownloading},
		{ID: "done", Engine: "aria2", Status: StatusCompleted},
	} {
		_ = repo.Create(ctx, j)
	}
	eng.downErr = errors.New("rpc")
	m.ReconcileNetworkPolicies(ctx)
	for _, id := range []string{"a1", "a2"} {
		j, _ := repo.GetByID(ctx, id)
		if !j.NetworkReconcilePending {
			t.Fatalf("%s must be pending after apply failure", id)
		}
	}
	eng.downErr = nil
	m.ReconcileNetworkPolicies(ctx)
	for _, id := range []string{"a1", "a2"} {
		j, _ := repo.GetByID(ctx, id)
		if j.NetworkReconcilePending {
			t.Fatalf("%s must be reconciled", id)
		}
	}
	if s, _ := repo.GetByID(ctx, "s"); s.NetworkReconcilePending {
		t.Fatal("startup-only engines are skipped")
	}
}

func TestCov_ReconcileNetworkPoliciesWithResultsBranches(t *testing.T) {
	ctx := context.Background()
	status := func(results []settings.ApplicationResult) map[string]string {
		out := map[string]string{}
		for _, r := range results {
			out[r.Target] = r.Status
		}
		return out
	}

	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	got := status(m.ReconcileNetworkPoliciesWithResults(ctx))
	if got["aria2"] != "unavailable" || got["qbittorrent"] != "unavailable" || got["yt-dlp"] != "future_jobs_only" {
		t.Fatalf("no settings service: %v", got)
	}

	m.SetSettingsService(newSettingsSvc(t, 1000))
	reg := m.engines.(*fakeEngineRegistry)
	// aria2 lacks a global controller -> unsupported; qbittorrent lacks per-job limits -> unsupported; no ytdlp.
	got = status(m.ReconcileNetworkPoliciesWithResults(ctx))
	if got["aria2"] != "unsupported" || got["qbittorrent"] != "unsupported" || got["yt-dlp"] != "unavailable" {
		t.Fatalf("unsupported engines: %v", got)
	}

	aria := &limitEngine{fakeEngine: &fakeEngine{}, caps: networkpolicy.EngineCapabilities{GlobalDownloadLimit: true}, globalErr: errors.New("x")}
	reg.engines["aria2"] = aria
	qb := &limitEngine{fakeEngine: &fakeEngine{}, caps: networkpolicy.EngineCapabilities{PerJobDownloadLimit: true}, downErr: errors.New("rpc")}
	reg.engines["qbittorrent"] = qb
	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusSeeding})
	_ = repo.Create(ctx, &Job{ID: "t2", Type: TypeTorrent, Engine: "qbittorrent", Status: StatusSeeding})
	got = status(m.ReconcileNetworkPoliciesWithResults(ctx))
	if got["aria2"] != "pending" || got["qbittorrent"] != "pending" {
		t.Fatalf("failing engines must be pending: %v", got)
	}

	delete(reg.engines, "aria2")
	delete(reg.engines, "qbittorrent")
	got = status(m.ReconcileNetworkPoliciesWithResults(ctx))
	if got["aria2"] != "unavailable" || got["qbittorrent"] != "unavailable" {
		t.Fatalf("missing engines: %v", got)
	}
}

func TestCov_EffectiveDownloadLimit(t *testing.T) {
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	if got := networkpolicy.EffectiveLimit(m.globalDownloadLimit(context.Background()), 123); got != 123 {
		t.Fatalf("without settings got %d", got)
	}
	m.SetSettingsService(newSettingsSvc(t, 100))
	if got := networkpolicy.EffectiveLimit(m.globalDownloadLimit(context.Background()), 500); got != 100 {
		t.Fatalf("global cap must apply, got %d", got)
	}
}
