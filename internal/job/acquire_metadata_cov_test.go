package job

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCov_AcquireTorrentMetadataFailures(t *testing.T) {
	ctx := context.Background()
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
	setup := func(t *testing.T) (*Manager, *fakeJobRepository, *fakeTorrentRepository, *fakeEventBus, *fakeTorrentEngine) {
		m, _, bus, cleanup, te := setupManagerTest(t)
		t.Cleanup(cleanup)
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "a", Type: TypeTorrent, Engine: "qbittorrent", Status: StatusAnalyzing, Source: magnet})
		return m, repo, m.torrentRepo.(*fakeTorrentRepository), bus, te
	}
	failedWith := func(t *testing.T, repo *fakeJobRepository, bus *fakeEventBus, sub string) {
		t.Helper()
		got, _ := repo.GetByID(ctx, "a")
		if got.Status != StatusFailed || !strings.Contains(got.Error, sub) || countEvents(bus, EventJobFailed, "a") != 1 {
			t.Fatalf("expected FAILED containing %q, got %s %q", sub, got.Status, got.Error)
		}
	}

	t.Run("missing job is ignored", func(t *testing.T) {
		m, _, _, bus, _ := setup(t)
		m.acquireTorrentMetadata("ghost", magnet, "")
		if len(bus.events) != 0 {
			t.Fatal("no event expected")
		}
	})

	t.Run("engine missing", func(t *testing.T) {
		m, repo, _, bus, _ := setup(t)
		delete(m.engines.(*fakeEngineRegistry).engines, "qbittorrent")
		m.acquireTorrentMetadata("a", magnet, "")
		failedWith(t, repo, bus, "qBittorrent engine not available")
	})

	t.Run("torrent source without metainfo file", func(t *testing.T) {
		m, repo, _, bus, _ := setup(t)
		m.acquireTorrentMetadata("a", "torrent://x", "")
		failedWith(t, repo, bus, "metainfo file path missing")
	})

	t.Run("add magnet fails", func(t *testing.T) {
		m, repo, _, bus, te := setup(t)
		te.addMagnetFunc = func(string) (string, error) { return "", errors.New("qb 500") }
		m.acquireTorrentMetadata("a", magnet, "")
		failedWith(t, repo, bus, "Failed to add torrent: qb 500")
	})

	t.Run("active lookup fails and retry metadata cannot be saved", func(t *testing.T) {
		m, repo, tr, bus, _ := setup(t)
		tr.getActiveErr = errors.New("db read")
		tr.updateErr = errors.New("db write")
		m.acquireTorrentMetadata("a", magnet, "")
		failedWith(t, repo, bus, "failed to preserve torrent retry metadata")
	})

	t.Run("duplicate active job", func(t *testing.T) {
		m, repo, tr, bus, _ := setup(t)
		_ = repo.Create(ctx, &Job{ID: "other", Type: TypeTorrent, Status: StatusDownloading})
		tr.torrentJobs["other"] = &TorrentJobRecord{JobID: "other", InfoHash: "fake-hash"}
		tr.updateErr = errors.New("db write")
		m.acquireTorrentMetadata("a", magnet, "")
		failedWith(t, repo, bus, "already managed by job other")
		got, _ := repo.GetByID(ctx, "a")
		if !strings.Contains(got.Error, "failed to preserve retry metadata") {
			t.Fatalf("save failure must be reported: %q", got.Error)
		}
	})
}
