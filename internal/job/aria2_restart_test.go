package job

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
	appsettings "downloader/internal/settings"
)

// restartedAria2 is an aria2 that can be closed, and that can have forgotten its downloads and limits.
type restartedAria2 struct {
	*fakeEngine
	jobLimitErr error
	jobLimits   []int64
	globals     []int64
	globalErr   error
}

func (e *restartedAria2) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{Pause: true, Resume: true, Cancel: true, GlobalDownloadLimit: true, PerJobDownloadLimit: true}
}
func (e *restartedAria2) SetDownloadLimit(_ context.Context, _ *Job, limit int64) error {
	e.jobLimits = append(e.jobLimits, limit)
	return e.jobLimitErr
}
func (e *restartedAria2) GetDownloadLimit(context.Context, *Job) (int64, error) { return 0, nil }
func (e *restartedAria2) SetGlobalDownloadLimit(_ context.Context, limit int64) error {
	e.globals = append(e.globals, limit)
	return e.globalErr
}
func (e *restartedAria2) GetGlobalDownloadLimit(context.Context) (int64, error) { return 0, nil }

func newRestartedAria2(t *testing.T, status JobStatus) (*Manager, *restartedAria2, *Job) {
	t.Helper()
	m, fake, _, cleanup, _ := setupManagerTest(t)
	t.Cleanup(cleanup)
	e := &restartedAria2{fakeEngine: fake}
	m.engines.(*fakeEngineRegistry).engines["aria2"] = e
	j := &Job{ID: "a", Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: status, SpeedBytesPerSecond: 5}
	if err := m.repo.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return m, e, j
}

var errAria2Closed = &testUnavailableErr{}

func TestCancelWhileAria2IsClosed(t *testing.T) {
	for status, works := range map[JobStatus]bool{StatusPaused: true, StatusDownloading: false} {
		m, e, _ := newRestartedAria2(t, status)
		e.cancelFunc = func(context.Context, *Job) error { return errAria2Closed }
		_, err := m.Cancel(context.Background(), "a")
		stored, _ := m.repo.GetByID(context.Background(), "a")
		if works != (err == nil) || works != (stored.Status == StatusCancelled) {
			t.Errorf("%s: now %s, %v", status, stored.Status, err)
		}
	}
	// Any other error means that aria2 still has the download.
	m, e, _ := newRestartedAria2(t, StatusPaused)
	e.cancelFunc = func(context.Context, *Job) error { return errors.New("refused") }
	if _, err := m.Cancel(context.Background(), "a"); err == nil {
		t.Error("cancelled although aria2 refused")
	}
}

func TestLimitOfAPausedDownloadIsKeptWithoutTheEngine(t *testing.T) {
	limit := int64(2048)
	for status, works := range map[JobStatus]bool{StatusPaused: true, StatusDownloading: false} {
		m, e, _ := newRestartedAria2(t, status)
		e.jobLimitErr = errors.New("aria2 error 1: GID g is not found")
		_, err := m.UpdateNetworkLimits(context.Background(), "a", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &limit})
		stored, _ := m.repo.GetByID(context.Background(), "a")
		if works != (err == nil) || works != (stored.NetworkPolicy.DownloadLimitBytesPerSecond == limit) {
			t.Errorf("%s: stored %d, %v", status, stored.NetworkPolicy.DownloadLimitBytesPerSecond, err)
		}
		// It must still be sent when the download continues.
		e.jobLimitErr, e.jobLimits = nil, nil
		if works {
			if err := m.applyJobLimits(context.Background(), stored, e, false); err != nil || len(e.jobLimits) != 1 || e.jobLimits[0] != limit {
				t.Errorf("limits sent %v, %v", e.jobLimits, err)
			}
		}
	}
}

// GoDownloader can start before aria2, for example after a restart of Windows.
func TestRecoveryWaitsForAClosedEngine(t *testing.T) {
	ctx := context.Background()
	m, e, _ := newRestartedAria2(t, StatusDownloading)
	e.statusFunc = func(context.Context, *Job) (*EngineStatus, error) { return nil, errAria2Closed }
	m.Recover(ctx)
	stored, _ := m.repo.GetByID(ctx, "a")
	if stored.Status != StatusDownloading || !strings.HasPrefix(stored.Error, activeOutagePrefix) || stored.SpeedBytesPerSecond != 0 {
		t.Fatalf("%s %q", stored.Status, stored.Error)
	}
	if active := m.GetActiveJobs(); active["a"] == nil {
		t.Fatalf("nobody watches the download: %v", active)
	}
}

func TestGlobalLimitIsSentAgainAfterARestartOfAria2(t *testing.T) {
	ctx := context.Background()
	m, e, j := newRestartedAria2(t, StatusDownloading)
	m.settings = appsettings.NewSettingsService(&applicationResultSettingsRepository{values: map[string]string{}}, t.TempDir(), t.TempDir())
	mon := NewMonitor(m, time.Second)
	for i, happens := range []func(){
		func() {}, // the first time
		func() { mon.recordEngineOutage(ctx, j, errAria2Closed) },
		func() { mon.recordFailure(ctx, j, "aria2 error 1: GID g is not found") },
		func() { m.forgetGlobalLimit("other") },
	} {
		happens()
		_ = m.applyGlobalLimit(ctx, "aria2", e)
		_ = m.applyGlobalLimit(ctx, "aria2", e)
		if want := min(i+1, 3); len(e.globals) != want {
			t.Fatalf("step %d: sent %d times, want %d", i, len(e.globals), want)
		}
	}
}

// Saving the settings asks a closed aria2 once. The rounds after it do not ask again for the sake of a paused download.
func TestSavingDoesNotMakeAClosedAria2BeAsked(t *testing.T) {
	ctx := context.Background()
	m, e, _ := newRestartedAria2(t, StatusPaused)
	m.settings = appsettings.NewSettingsService(&applicationResultSettingsRepository{values: map[string]string{}}, t.TempDir(), t.TempDir())
	m.ReconcileNetworkPolicies(ctx)
	e.globalErr = errAria2Closed
	m.ReconcileNetworkPoliciesWithResults(ctx)
	m.ReconcileNetworkPolicies(ctx)
	if len(e.globals) != 2 { // the first round and the save
		t.Fatalf("aria2 was asked %d times", len(e.globals))
	}
	e.globalErr = nil
	m.ReconcileNetworkPoliciesWithResults(ctx)
	if len(e.globals) != 3 {
		t.Fatalf("a save no longer asks aria2: %d", len(e.globals))
	}
}

func TestTextWhenAria2ForgotTheDownload(t *testing.T) {
	ctx := context.Background()
	m, _, j := newRestartedAria2(t, StatusDownloading)
	m.addActive(j)
	mon := NewMonitor(m, time.Second)
	for range maxConsecutiveFailures {
		mon.recordFailure(ctx, j, "aria2 tellStatus failed: aria2 error 1: GID g is not found")
	}
	if stored, _ := m.repo.GetByID(ctx, "a"); stored.Status != StatusFailed || !strings.Contains(stored.Error, "Retry") {
		t.Fatalf("%s %q", stored.Status, stored.Error)
	}
}
