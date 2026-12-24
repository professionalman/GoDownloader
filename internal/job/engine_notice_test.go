package job

import (
	"context"
	"path/filepath"
	"testing"
)

// The built-in engine reports why an active download is waiting; the job shows that reason exactly as long as it holds.
func TestWaitingReasonOfTheBuiltInEngine(t *testing.T) {
	ctx := context.Background()
	const reason = "No network connection. GoDownloader continues as soon as it is back."
	native := string(EngineFamilyNativeHTTP)

	waiting := func(t *testing.T) *uje {
		t.Helper()
		u := newUJE(t)
		u.m.engines.(*fakeEngineRegistry).engines[native] = &fakeEngine{}
		snap := u.put(&Job{ID: "j", Type: TypeDownload, Engine: native, EngineID: "g", Status: StatusDownloading})
		u.m.UpdateJobFromEngine(ctx, snap, &EngineStatus{Status: StatusDownloading, Notice: reason}, false)
		return u
	}
	observe := func(u *uje, status EngineStatus) {
		snap := *u.stored("j")
		u.m.UpdateJobFromEngine(ctx, &snap, &status, false)
	}

	t.Run("is stored at once and disappears when the download goes on", func(t *testing.T) {
		u := waiting(t)
		if got := u.stored("j"); got.Status != StatusDownloading || got.Error != reason {
			t.Fatalf("stored job: %s %q", got.Status, got.Error)
		}
		if got := u.m.GetActiveJobs()["j"]; got == nil || got.Error != reason {
			t.Fatalf("active job: %+v", got)
		}
		if n := countEvents(u.bus, EventJobUpdated, "j"); n != 1 {
			t.Fatalf("%d updates announced, want 1", n)
		}
		observe(u, EngineStatus{Status: StatusDownloading, SpeedBytesPerSecond: 10})
		if got := u.stored("j"); got.Error != "" {
			t.Fatalf("the reason stayed after the download went on: %q", got.Error)
		}
	})

	t.Run("does not outlive the active download", func(t *testing.T) {
		u := waiting(t)
		observe(u, EngineStatus{Status: StatusPaused})
		if got := u.stored("j"); got.Status != StatusPaused || got.Error != "" {
			t.Fatalf("paused by the engine: %s %q", got.Status, got.Error)
		}

		u = waiting(t)
		observe(u, EngineStatus{Status: StatusFailed, Error: "boom"})
		if got := u.stored("j"); got.Status != StatusFailed || got.Error != "boom" {
			t.Fatalf("failed: %s %q", got.Status, got.Error)
		}

		u = waiting(t)
		out := writeFile(t, filepath.Join(t.TempDir(), "f.bin"), "12345")
		observe(u, EngineStatus{Status: StatusCompleted, OutputPath: out})
		if got := u.stored("j"); got.Status != StatusCompleted || got.Error != "" {
			t.Fatalf("completed: %s %q", got.Status, got.Error)
		}
	})

	t.Run("ends when the user pauses or cancels", func(t *testing.T) {
		u := waiting(t)
		if got, err := u.m.Pause(ctx, "j"); err != nil || got.Error != "" || u.stored("j").Error != "" {
			t.Fatalf("pause: %+v %v", got, err)
		}
		u = waiting(t)
		if got, err := u.m.Cancel(ctx, "j"); err != nil || got.Error != "" || u.stored("j").Error != "" {
			t.Fatalf("cancel: %+v %v", got, err)
		}
	})

	t.Run("leaves the outage reason of other engines alone", func(t *testing.T) {
		u := newUJE(t)
		snap := u.put(&Job{ID: "j", Type: TypeDownload, Engine: "aria2", EngineID: "g", Status: StatusDownloading, Error: "Connection to aria2 lost"})
		u.m.UpdateJobFromEngine(ctx, snap, &EngineStatus{Status: StatusDownloading}, true)
		if got := u.stored("j"); got.Error != "Connection to aria2 lost" {
			t.Fatalf("error = %q", got.Error)
		}
	})
}
