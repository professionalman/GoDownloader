package job

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCov_MonitorRunStopsOnContextCancel(t *testing.T) {
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	var nilMon *Monitor
	if nilMon.Running() {
		t.Fatal("nil monitor is never running")
	}
	mon := NewMonitor(m, time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	mon.Start(ctx)
	waitForCondition(t, "monitor running", mon.Running)
	cancel()
	mon.wg.Wait()
	if mon.Running() {
		t.Fatal("monitor must stop on context cancel")
	}
	mon.Stop() // idempotent after exit
}

func TestCov_MonitorTickSkipsAndThrottles(t *testing.T) {
	m, eng, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	ctx := context.Background()
	polls := map[string]int{}
	eng.statusFunc = func(_ context.Context, j *Job) (*EngineStatus, error) {
		polls[j.ID]++
		return &EngineStatus{Status: StatusDownloading}, nil
	}
	repo := m.repo.(*fakeJobRepository)
	for _, j := range []*Job{
		{ID: "noeng", Engine: "aria2", Status: StatusDownloading},
		{ID: "media", Engine: "aria2", Type: TypeMedia, EngineID: "m", Status: StatusDownloading},
		{ID: "dl", Engine: "aria2", EngineID: "d", Status: StatusDownloading},
	} {
		_ = repo.Create(ctx, j)
		m.addActive(j)
	}
	mon := NewMonitor(m, time.Second)
	mon.SetCleanupSweepInterval(0)
	mon.tick(ctx)
	mon.tick(ctx) // immediately again: neither job is due yet
	if polls["noeng"] != 0 || polls["media"] != 1 || polls["dl"] != 1 {
		t.Fatalf("unexpected polls %v", polls)
	}
	// shouldPersist is throttled inside persistInterval.
	if !mon.shouldPersist("x", nil) || mon.shouldPersist("x", nil) {
		t.Fatal("second persist within the interval must be skipped")
	}
}

func TestCov_MonitorRecordFailureBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("engine unavailable marks failed after threshold", func(t *testing.T) {
		m, _, bus, cleanup, _ := setupManagerTest(t)
		defer cleanup()
		repo := m.repo.(*fakeJobRepository)
		j := &Job{ID: "a", Engine: "ghost", EngineID: "e", Status: StatusDownloading}
		_ = repo.Create(ctx, j)
		m.addActive(j)
		mon := NewMonitor(m, time.Second)
		mon.SetCleanupSweepInterval(0)
		for i := 0; i < maxConsecutiveFailures; i++ {
			mon.mu.Lock()
			delete(mon.lastPolled, "a") // make the job due on every tick
			mon.mu.Unlock()
			mon.tick(ctx)
		}
		got, _ := repo.GetByID(ctx, "a")
		if got.Status != StatusFailed || countEvents(bus, EventJobFailed, "a") != 1 {
			t.Fatalf("expected FAILED with one event, got %s", got.Status)
		}
		if _, active := m.GetActiveJobs()["a"]; active {
			t.Fatal("failed job must leave the active set")
		}
	})

	t.Run("terminal in db purges tracking", func(t *testing.T) {
		m, _, bus, cleanup, _ := setupManagerTest(t)
		defer cleanup()
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "a", Status: StatusCancelled})
		j := &Job{ID: "a", Status: StatusDownloading}
		m.addActive(j)
		mon := NewMonitor(m, time.Second)
		mon.consecutiveFailures["a"] = maxConsecutiveFailures - 1
		mon.recordFailure(ctx, j, "boom")
		if _, active := m.GetActiveJobs()["a"]; active || countEvents(bus, EventJobFailed, "a") != 0 {
			t.Fatal("stale active entry must be purged without a failed event")
		}
		if len(mon.consecutiveFailures) != 0 {
			t.Fatal("tracking must be cleaned")
		}
	})

	t.Run("persist error keeps job", func(t *testing.T) {
		m, _, bus, cleanup, _ := setupManagerTest(t)
		defer cleanup()
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "a", Status: StatusDownloading})
		repo.updateErr = errors.New("db")
		j := &Job{ID: "a", Status: StatusDownloading}
		m.addActive(j)
		mon := NewMonitor(m, time.Second)
		mon.consecutiveFailures["a"] = maxConsecutiveFailures - 1
		mon.recordFailure(ctx, j, "boom")
		if _, active := m.GetActiveJobs()["a"]; !active || countEvents(bus, EventJobFailed, "a") != 0 {
			t.Fatal("persist failure must keep the job active and publish nothing")
		}
	})

	t.Run("lost race to pause", func(t *testing.T) {
		m, _, bus, cleanup, _ := setupManagerTest(t)
		defer cleanup()
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "a", Status: StatusPaused})
		j := &Job{ID: "a", Status: StatusDownloading}
		m.addActive(j)
		mon := NewMonitor(m, time.Second)
		mon.consecutiveFailures["a"] = maxConsecutiveFailures - 1
		mon.recordFailure(ctx, j, "boom")
		got, _ := repo.GetByID(ctx, "a")
		if got.Status != StatusPaused || countEvents(bus, EventJobFailed, "a") != 0 || len(mon.consecutiveFailures) != 0 {
			t.Fatalf("a concurrent pause must win, got %s", got.Status)
		}
	})
}
