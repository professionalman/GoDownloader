package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"downloader/internal/config"
	"downloader/internal/job"
)

// The support bundle reports built-in-engine downloads under their own name, lists the engine, and states which
// engine new direct downloads use.
func TestSupportSnapshot_ReportsBuiltInEngine(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New()
	cfg.DownloadDir, cfg.DataDir = dir, dir
	cfg.DirectEngine = "native"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := New(ctx, cfg, WithDBPath(filepath.Join(dir, "s.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Shutdown(ctx)
	for i, eng := range []string{"native_http", "native_http", "aria2"} {
		j := &job.Job{ID: "job_" + string(rune('a'+i)), Source: "https://x/y", Status: job.StatusCompleted, Engine: eng, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := a.repo.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := NewSupportSnapshotProvider(a).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.DatabaseSummary.JobCountsByEngine; got["native_http"] != 2 || got["aria2"] != 1 || got["other"] != 0 {
		t.Fatalf("job counts by engine %v", got)
	}
	found := false
	for _, e := range snap.Engines {
		if e.Name == "native_http" {
			found = e.Registered && e.OwnershipMode == "builtin" && e.CachedToolStatus == "builtin"
		}
	}
	if !found {
		t.Fatalf("built-in engine missing from engines: %+v", snap.Engines)
	}
	if n := snap.Settings.Network; n.DirectEngineSetting != "default" || n.DirectEngineInUse != "native_http" {
		t.Fatalf("direct engine fields %+v", n)
	}
}
