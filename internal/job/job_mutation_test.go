package job

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
)

// What the user changes on a running download has to survive the parts of the program that write the same job every
// second (monitor), every five seconds (reconciler) and at the end of the download.

// liveEngine is a fakeEngine with per-job limits that can be used from several goroutines. onLimit runs inside the
// call that sets a limit, before it takes effect.
type liveEngine struct {
	*fakeEngine
	mu      sync.Mutex
	limits  map[string]int64
	onLimit func(id string, limit int64)
}

func (e *liveEngine) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{PerJobDownloadLimit: true, Pause: true, Resume: true}
}
func (e *liveEngine) GetDownloadLimit(context.Context, *Job) (int64, error) { return 0, nil }
func (e *liveEngine) SetDownloadLimit(_ context.Context, j *Job, limit int64) error {
	e.mu.Lock()
	hook := e.onLimit
	e.mu.Unlock()
	if hook != nil {
		hook(j.ID, limit)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.limits[j.ID] = limit
	return nil
}
func (e *liveEngine) limit(id string) int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.limits[id]
}

func newLiveEnv(t *testing.T) (*raceEnv, *liveEngine) {
	t.Helper()
	env := newRaceEnv(t)
	eng := &liveEngine{fakeEngine: env.eng, limits: make(map[string]int64)}
	env.m.engines.(*fakeEngineRegistry).engines["aria2"] = eng
	return env, eng
}

func (e *raceEnv) stored(t *testing.T, id string) *Job {
	t.Helper()
	j, err := e.repo.GetByID(context.Background(), id)
	if err != nil || j == nil {
		t.Fatalf("stored job %s: %v %v", id, j, err)
	}
	return j
}

func (e *raceEnv) setLimit(t *testing.T, id string, limit int64) {
	t.Helper()
	if _, err := e.m.UpdateNetworkLimits(context.Background(), id, NetworkLimitUpdate{DownloadLimitBytesPerSecond: &limit}); err != nil {
		t.Errorf("set limit: %v", err)
	}
}

func finished(t *testing.T) *EngineStatus {
	t.Helper()
	return &EngineStatus{Status: StatusCompleted, Progress: 100, CompletedBytes: 5, TotalBytes: 5,
		OutputPath: writeFile(t, filepath.Join(t.TempDir(), "f.bin"), "12345")}
}

func assertUserError(t *testing.T, err error, want *AppError) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %q", err, want.Message)
	}
}

// The monitor took its copy of the job before the user changed limit and priority, and writes it afterwards.
func TestLiveChangeSurvivesTheMonitor(t *testing.T) {
	ctx := context.Background()
	for name, observe := range map[string]func(*raceEnv, *Monitor, *Job){
		"progress": func(env *raceEnv, _ *Monitor, j *Job) { env.m.UpdateJobFromEngine(ctx, j, progress(50), true) },
		"finish":   func(env *raceEnv, _ *Monitor, j *Job) { env.m.UpdateJobFromEngine(ctx, j, finished(t), true) },
		"outage":   func(_ *raceEnv, mon *Monitor, j *Job) { mon.recordEngineOutage(ctx, j, errors.New("refused")) },
		"failure": func(_ *raceEnv, mon *Monitor, j *Job) {
			mon.consecutiveFailures[j.ID] = maxConsecutiveFailures
			mon.recordFailure(ctx, j, "gone")
		},
	} {
		t.Run(name, func(t *testing.T) {
			env, _ := newLiveEnv(t)
			snapshot := env.running(t, "live")
			env.setLimit(t, "live", 1000)
			if _, err := env.m.SetJobPriority(ctx, "live", JobPriorityHigh); err != nil {
				t.Fatal(err)
			}
			observe(env, NewMonitor(env.m, time.Second), snapshot)
			got := []*Job{env.stored(t, "live")}
			if active := env.m.GetActiveJobs()["live"]; active != nil {
				got = append(got, active)
			}
			for _, j := range got {
				if j.NetworkPolicy.DownloadLimitBytesPerSecond != 1000 || j.EffectiveDownloadLimitBytesPerSecond != 1000 || j.Priority != JobPriorityHigh {
					t.Fatalf("%s: limit %d/%d, priority %s", j.Status, j.NetworkPolicy.DownloadLimitBytesPerSecond, j.EffectiveDownloadLimitBytesPerSecond, j.Priority)
				}
			}
		})
	}
}

// 0.9.2: the reconciler read the running job, the job finished, and the reconciler wrote the old copy back. The
// download then showed "downloading, 62 %" for good although its file was in the destination.
func TestReconcilerDoesNotBringBackAFinishedJob(t *testing.T) {
	ctx := context.Background()
	env, eng := newLiveEnv(t)
	env.running(t, "done")
	env.m.appliedLimits = map[string]int64{} // the reconciler has something to send
	eng.onLimit = func(id string, _ int64) {
		eng.onLimit = nil
		env.m.UpdateJobFromEngine(ctx, env.snapshot(t, id), finished(t), false)
	}
	env.m.ReconcileNetworkPolicies(ctx)
	if got := env.stored(t, "done"); got.Status != StatusCompleted || got.Progress != 100 {
		t.Fatalf("finished job was put back to %s, %v %%", got.Status, got.Progress)
	}
}

// The reconciler read the job before the user changed its limit: the new limit stays, in the job and in the engine.
func TestReconcilerKeepsALimitChangedMeanwhile(t *testing.T) {
	ctx := context.Background()
	env, eng := newLiveEnv(t)
	env.running(t, "live")
	env.setLimit(t, "live", 100)
	env.m.appliedLimits = map[string]int64{}
	eng.onLimit = func(id string, _ int64) {
		eng.onLimit = nil
		env.setLimit(t, id, 200)
	}
	env.m.ReconcileNetworkPolicies(ctx)
	if got := env.stored(t, "live"); got.EffectiveDownloadLimitBytesPerSecond != 200 || eng.limit("live") != 200 {
		t.Fatalf("stored limit %d, engine limit %d, want 200", got.EffectiveDownloadLimitBytesPerSecond, eng.limit("live"))
	}
}

// Nothing to change means nothing is written: updatedAt moved every five seconds before.
func TestReconcilerLeavesAnUnchangedJobAlone(t *testing.T) {
	env, _ := newLiveEnv(t)
	env.running(t, "live")
	env.m.ReconcileNetworkPolicies(context.Background())
	before := env.stored(t, "live").UpdatedAt
	writes := 0
	env.repo.beforeUpdateIfStatus = func(*Job, JobStatus) { writes++ }
	env.m.ReconcileNetworkPolicies(context.Background())
	if after := env.stored(t, "live").UpdatedAt; writes != 0 || !after.Equal(before) {
		t.Fatalf("%d writes, updatedAt %s -> %s", writes, before, after)
	}
}

// A limit or priority set while the engine starts counts for the running download.
func TestChangeDuringTheStartCounts(t *testing.T) {
	env, eng := newLiveEnv(t)
	qj := env.queued(t, "start", StatusQueued, QueueActionStart)
	env.eng.startFunc = func(ctx context.Context, j *Job, _ string) (string, error) {
		env.setLimit(t, j.ID, 300)
		if _, err := env.m.SetJobPriority(ctx, j.ID, JobPriorityHigh); err != nil {
			t.Error(err)
		}
		return "gid", nil
	}
	if err := env.m.dispatchQueuedJob(context.Background(), qj); err != nil {
		t.Fatal(err)
	}
	for _, j := range []*Job{env.stored(t, "start"), env.snapshot(t, "start")} {
		if j.Status != StatusDownloading || j.EffectiveDownloadLimitBytesPerSecond != 300 || j.Priority != JobPriorityHigh {
			t.Fatalf("%s, limit %d, priority %s", j.Status, j.EffectiveDownloadLimitBytesPerSecond, j.Priority)
		}
	}
	if eng.limit("start") != 300 {
		t.Fatalf("engine limit = %d, want 300", eng.limit("start"))
	}
}

// Paused after the scheduler chose the job, before its engine started.
func TestPausedJobIsNotStarted(t *testing.T) {
	env, _ := newLiveEnv(t)
	qj := env.queued(t, "chosen", StatusQueued, QueueActionStart)
	if _, err := env.m.Pause(context.Background(), "chosen"); err != nil {
		t.Fatal(err)
	}
	env.eng.startFunc = func(context.Context, *Job, string) (string, error) {
		t.Error("the engine was started for a paused job")
		return "gid", nil
	}
	assertHandled(t, env.m.dispatchQueuedJob(context.Background(), qj))
	if got := env.status(t, "chosen"); got != StatusPaused {
		t.Fatalf("status = %s", got)
	}
}

// Paused between the write that marks the job as running and its registration for the monitor.
func TestPauseRightAfterTheStartStays(t *testing.T) {
	env, _ := newLiveEnv(t)
	qj := env.queued(t, "early", StatusQueued, QueueActionStart)
	env.eng.startFunc = func(context.Context, *Job, string) (string, error) { return "gid", nil }
	env.queue.onDelete = func(id string) {
		env.queue.onDelete = nil
		if _, err := env.m.Pause(context.Background(), id); err != nil {
			t.Errorf("pause: %v", err)
		}
	}
	if err := env.m.dispatchQueuedJob(context.Background(), qj); err != nil {
		t.Fatal(err)
	}
	if env.status(t, "early") != StatusPaused || env.active("early") || env.leaseHeld("early") {
		t.Fatalf("status %s, active %v, slot held %v", env.status(t, "early"), env.active("early"), env.leaseHeld("early"))
	}
}

func TestPauseMeetsTheEndOfTheDownload(t *testing.T) {
	ctx := context.Background()

	t.Run("finished in the engine, not yet noticed", func(t *testing.T) {
		env, _ := newLiveEnv(t)
		snapshot := env.running(t, "j")
		env.eng.statusFunc = func(context.Context, *Job) (*EngineStatus, error) { return finished(t), nil }
		_, err := env.m.Pause(ctx, "j")
		assertUserError(t, err, errPauseTooLate)
		if !env.active("j") || env.status(t, "j") != StatusDownloading {
			t.Fatalf("the monitor can no longer complete the job: active %v, %s", env.active("j"), env.status(t, "j"))
		}
		env.m.UpdateJobFromEngine(ctx, snapshot, finished(t), true)
		if env.status(t, "j") != StatusCompleted {
			t.Fatalf("status = %s", env.status(t, "j"))
		}
	})

	t.Run("completed while the engine paused", func(t *testing.T) {
		env, _ := newLiveEnv(t)
		snapshot := env.running(t, "j")
		env.eng.pauseFunc = func(ctx context.Context, _ *Job) error {
			env.m.UpdateJobFromEngine(ctx, snapshot, finished(t), true)
			return nil
		}
		got, err := env.m.Pause(ctx, "j")
		if err != nil || got.Status != StatusCompleted || env.status(t, "j") != StatusCompleted {
			t.Fatalf("pause = %+v, %v; stored %s", got, err, env.status(t, "j"))
		}
	})
}

// While the finished file is copied to another drive the job's state is locked. The user gets an answer in time and
// nothing is written into the job.
func TestUserChangesWhileTheFileIsSaved(t *testing.T) {
	ctx := context.Background()
	env, eng := newLiveEnv(t)
	env.running(t, "j")
	env.setLimit(t, "j", 100)
	lock := env.m.jobStateLock("j")
	lock.Lock()
	defer lock.Unlock()

	limit := int64(900)
	want := map[string]*AppError{"pause": errPauseTooLate, "priority": errJobBusy, "limit": errJobBusy}
	got := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, call := range map[string]func() error{
		"pause":    func() error { _, err := env.m.Pause(ctx, "j"); return err },
		"priority": func() error { _, err := env.m.SetJobPriority(ctx, "j", JobPriorityHigh); return err },
		"limit": func() error {
			_, err := env.m.UpdateNetworkLimits(ctx, "j", NetworkLimitUpdate{DownloadLimitBytesPerSecond: &limit})
			return err
		},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := call()
			mu.Lock()
			got[name] = err
			mu.Unlock()
		}()
	}
	wg.Wait()
	for name, err := range want {
		assertUserError(t, got[name], err)
	}
	j := env.stored(t, "j")
	if j.Status != StatusDownloading || j.Priority != JobPriorityNormal || j.NetworkPolicy.DownloadLimitBytesPerSecond != 100 || eng.limit("j") != 100 {
		t.Fatalf("job changed: %s %s %d, engine limit %d", j.Status, j.Priority, j.NetworkPolicy.DownloadLimitBytesPerSecond, eng.limit("j"))
	}
}

// Everything at once, for the race detector: no change of the user is lost while the job runs, and a finished job
// stays finished whatever arrives in the same moment.
func TestConcurrentWritersOfOneJob(t *testing.T) {
	ctx := context.Background()
	env, eng := newLiveEnv(t)
	each := func(n int, fns ...func(i int)) {
		var wg sync.WaitGroup
		for _, fn := range fns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 1; i <= n; i++ {
					fn(i)
				}
			}()
		}
		wg.Wait()
	}

	env.running(t, "live")
	priorities := []JobPriority{JobPriorityLow, JobPriorityNormal, JobPriorityHigh}
	each(150,
		func(i int) { env.m.UpdateJobFromEngine(ctx, env.snapshot(t, "live"), progress(float64(i)/2), true) },
		func(int) { env.m.ReconcileNetworkPolicies(ctx) },
		func(i int) { env.setLimit(t, "live", int64(i)) },
		func(i int) {
			if _, err := env.m.SetJobPriority(ctx, "live", priorities[i%3]); err != nil {
				t.Errorf("priority: %v", err)
			}
		},
	)
	env.m.ReconcileNetworkPolicies(ctx)
	if j := env.stored(t, "live"); j.NetworkPolicy.DownloadLimitBytesPerSecond != 150 || j.Priority != priorities[0] || eng.limit("live") != 150 {
		t.Fatalf("limit %d, priority %s, engine limit %d", j.NetworkPolicy.DownloadLimitBytesPerSecond, j.Priority, eng.limit("live"))
	}

	done := finished(t)
	for i := range 25 {
		id := fmt.Sprintf("end-%d", i)
		snapshot := env.running(t, id)
		limit := int64(i + 1)
		each(1,
			func(int) { env.m.UpdateJobFromEngine(ctx, snapshot, done, true) },
			func(int) { env.m.ReconcileNetworkPolicies(ctx) },
			func(int) {
				_, _ = env.m.UpdateNetworkLimits(ctx, id, NetworkLimitUpdate{DownloadLimitBytesPerSecond: &limit})
			},
			func(int) { _, _ = env.m.SetJobPriority(ctx, id, JobPriorityHigh) },
			func(int) { _, _ = env.m.Pause(ctx, id) },
		)
		// Pause and the end of the download can arrive in either order; the job is finished or paused, never running.
		if got := env.status(t, id); (got != StatusCompleted && got != StatusPaused) || env.active(id) {
			t.Fatalf("%s: status %s, active %v", id, got, env.active(id))
		}
	}
}
