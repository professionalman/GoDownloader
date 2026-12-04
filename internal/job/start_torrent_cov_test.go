package job

import (
	"context"
	"errors"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
)

func TestCov_StartTorrentWithPolicyValidation(t *testing.T) {
	ctx := context.Background()
	none := networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}
	sel := []TorrentFileSelection{{Index: 0, Priority: PriorityNormal}}
	m, _, _, cleanup, te := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "d", Type: TypeDownload, Status: StatusAwaitingSelection})
	_ = repo.Create(ctx, &Job{ID: "q", Type: TypeTorrent, Status: StatusQueued})
	_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusAwaitingSelection})

	_, err := m.StartTorrentWithPolicy(ctx, "t", sel, networkpolicy.SeedingPolicy{Mode: "bogus"})
	requireAppCode(t, err, ErrInvalidSeedingPolicy)
	_, err = m.StartTorrentWithPolicy(ctx, "missing", sel, none)
	requireAppCode(t, err, ErrJobNotFound)
	_, err = m.StartTorrentWithPolicy(ctx, "d", sel, none)
	requireAppCode(t, err, ErrInvalidJobState)
	_, err = m.StartTorrentWithPolicy(ctx, "q", sel, none)
	requireAppCode(t, err, ErrInvalidJobState)

	te.getFilesFunc = func(string) ([]TorrentFile, error) { return nil, errors.New("rpc") }
	_, err = m.StartTorrentWithPolicy(ctx, "t", sel, none)
	requireAppCode(t, err, ErrEngineError)
	te.getFilesFunc = func(string) ([]TorrentFile, error) {
		return []TorrentFile{{Index: 0, Size: 10}, {Index: 1, Size: 20}}, nil
	}
	_, err = m.StartTorrentWithPolicy(ctx, "t", []TorrentFileSelection{{Index: 0, Priority: PriorityNormal}, {Index: 0, Priority: PriorityNormal}}, none)
	requireAppCode(t, err, ErrInvalidRequest)
	_, err = m.StartTorrentWithPolicy(ctx, "t", sel, none)
	requireAppCode(t, err, ErrInvalidRequest)

	reg := m.engines.(*fakeEngineRegistry)
	reg.engines["qbittorrent"] = &fakeEngine{}
	_, err = m.StartTorrentWithPolicy(ctx, "t", sel, none)
	requireAppCode(t, err, ErrEngineError)
	delete(reg.engines, "qbittorrent")
	_, err = m.StartTorrentWithPolicy(ctx, "t", sel, none)
	requireAppCode(t, err, ErrEngineError)
}

func TestCov_StartTorrentWithPolicyFallbackStart(t *testing.T) {
	ctx := context.Background()
	none := networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}
	sel := []TorrentFileSelection{{Index: 0, Priority: PriorityNormal}}
	setup := func(t *testing.T) (*Manager, *fakeJobRepository, *fakeEventBus, *fakeTorrentEngine) {
		m, _, bus, cleanup, te := setupManagerTest(t)
		t.Cleanup(cleanup)
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusAwaitingSelection})
		return m, repo, bus, te
	}

	t.Run("persist failure", func(t *testing.T) {
		m, _, _, _ := setup(t)
		m.torrentRepo.(*fakeTorrentRepository).updateErr = errors.New("db")
		_, err := m.StartTorrentWithPolicy(ctx, "t", sel, none)
		requireAppCode(t, err, ErrInternalError)
	})

	t.Run("start download failure", func(t *testing.T) {
		m, repo, bus, te := setup(t)
		te.startDownloadFunc = func(string) error { return errors.New("qb refused") }
		j, err := m.StartTorrentWithPolicy(ctx, "t", sel, none)
		if err != nil || j.Status != StatusFailed || !strings.Contains(j.Error, "qb refused") || countEvents(bus, EventJobFailed, "t") != 1 {
			t.Fatalf("start failure must fail the job: %+v %v", j, err)
		}
		if got, _ := repo.GetByID(ctx, "t"); got.Status != StatusFailed {
			t.Fatal("FAILED must be persisted")
		}
	})

	t.Run("confirm failure", func(t *testing.T) {
		m, _, bus, te := setup(t)
		te.statusFunc = func(context.Context, *Job) (*EngineStatus, error) {
			return &EngineStatus{Status: StatusFailed, Error: "disk error"}, nil
		}
		j, err := m.StartTorrentWithPolicy(ctx, "t", sel, none)
		if err != nil || j.Status != StatusFailed || !strings.Contains(j.Error, "disk error") || countEvents(bus, EventJobFailed, "t") != 1 {
			t.Fatalf("confirm failure must fail the job: %+v %v", j, err)
		}
	})

	t.Run("without torrent repository", func(t *testing.T) {
		m, repo, _, _ := setup(t)
		m.torrentRepo = nil
		q := newListQueue()
		m.SetQueueRepository(q)
		q.nextPosErr = errors.New("db")
		_, err := m.StartTorrentWithPolicy(ctx, "t", sel, none)
		requireAppCode(t, err, ErrInternalError)
		q.nextPosErr = nil
		repo.updateErr = errors.New("db")
		if _, err := m.StartTorrentWithPolicy(ctx, "t", sel, none); err == nil || len(q.entries) != 0 {
			t.Fatalf("update failure must drop the queue entry: %v %v", err, q.entries)
		}
		repo.updateErr = nil
		j, err := m.StartTorrentWithPolicy(ctx, "t", sel, networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeUnlimited})
		if err != nil || j.Status != StatusDownloading || !j.SeedAfterComplete || j.TotalBytes != 1024 {
			t.Fatalf("fallback start must succeed: %+v %v", j, err)
		}
	})
}

func TestCov_StopSeedingValidation(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()
	repo := m.repo.(*fakeJobRepository)
	_ = repo.Create(ctx, &Job{ID: "d", Type: TypeDownload, Status: StatusSeeding})
	_ = repo.Create(ctx, &Job{ID: "t", Type: TypeTorrent, Status: StatusDownloading})
	_, err := m.StopSeeding(ctx, "missing")
	requireAppCode(t, err, ErrJobNotFound)
	_, err = m.StopSeeding(ctx, "d")
	requireAppCode(t, err, ErrInvalidJobState)
	_, err = m.StopSeeding(ctx, "t")
	requireAppCode(t, err, ErrInvalidJobState)
}
