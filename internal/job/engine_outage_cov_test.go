package job

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestCov_RecordEngineOutagePersistFailure: when the "connection lost" reason cannot be persisted, the monitor still
// starts the outage clock (so the 30-minute bound runs) but publishes nothing and leaves the stored job unchanged.
func TestCov_RecordEngineOutagePersistFailure(t *testing.T) {
	ctx := context.Background()
	m, _, bus, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	j := &Job{ID: "a", Engine: "aria2", EngineID: "g", Status: StatusDownloading, SpeedBytesPerSecond: 7}
	if err := repo.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	m.addActive(j)
	repo.updateErr = errors.New("db locked")

	mon := NewMonitor(m, time.Second)
	live := *j
	mon.recordEngineOutage(ctx, &live, errors.New("connection refused"))

	if _, ok := mon.outageSince["a"]; !ok {
		t.Fatal("outage start must be recorded even when persisting the reason fails")
	}
	if n := countEvents(bus, EventJobUpdated, "a"); n != 0 {
		t.Fatalf("no update may be published after a failed write, got %d", n)
	}
	repo.updateErr = nil
	stored, _ := repo.GetByID(ctx, "a")
	if stored.Status != StatusDownloading || stored.Error != "" || stored.SpeedBytesPerSecond != 7 {
		t.Fatalf("stored job must be unchanged, got %+v", stored)
	}
}
