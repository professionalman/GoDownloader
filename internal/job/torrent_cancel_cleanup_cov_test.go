package job

import (
	"context"
	"errors"
	"testing"
)

// TestCov_RemoveOwnedTorrentAfterCancel pins the TOR-EXT ownership rule for the post-cancel cleanup: only a torrent
// proven to be the job's (category + job tag) is removed, always without its files, and every failure path leaves the
// torrent alone.
func TestCov_RemoveOwnedTorrentAfterCancel(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	owned := &TorrentOwnership{Category: "godownloader", Tags: []string{"j"}}

	type removal struct {
		hash        string
		deleteFiles bool
	}
	cases := []struct {
		name         string
		job          Job
		record       *TorrentJobRecord // persisted torrent record for job "j"
		repoGetErr   error
		nilRepo      bool
		engine       string // "", "missing", "plain"
		ownership    *TorrentOwnership
		ownershipErr error
		removeErr    error
		wantLookup   string // hash expected in the ownership lookup ("" = no lookup)
		wantRemove   bool
	}{
		{name: "engine id owned", job: Job{ID: "j", EngineID: hash}, ownership: owned, wantLookup: hash, wantRemove: true},
		{name: "hash from torrent record", job: Job{ID: "j"}, record: &TorrentJobRecord{JobID: "j", InfoHash: "rec-hash"},
			ownership: owned, wantLookup: "rec-hash", wantRemove: true},
		{name: "record lookup error", job: Job{ID: "j"}, repoGetErr: errors.New("db"), ownership: owned},
		{name: "no record", job: Job{ID: "j"}, ownership: owned},
		{name: "no torrent repo", job: Job{ID: "j"}, nilRepo: true, ownership: owned},
		{name: "engine missing", job: Job{ID: "j", EngineID: hash}, engine: "missing", ownership: owned},
		{name: "engine not a torrent engine", job: Job{ID: "j", EngineID: hash}, engine: "plain", ownership: owned},
		{name: "ownership check fails", job: Job{ID: "j", EngineID: hash}, ownershipErr: errors.New("qb down"), wantLookup: hash},
		{name: "already gone", job: Job{ID: "j", EngineID: hash}, ownership: nil, wantLookup: hash},
		{name: "foreign category", job: Job{ID: "j", EngineID: hash},
			ownership: &TorrentOwnership{Category: "movies", Tags: []string{"j"}}, wantLookup: hash},
		{name: "other job's tag", job: Job{ID: "j", EngineID: hash},
			ownership: &TorrentOwnership{Category: "godownloader", Tags: []string{"k"}}, wantLookup: hash},
		{name: "remove fails", job: Job{ID: "j", EngineID: hash}, ownership: owned, removeErr: errors.New("qb 500"),
			wantLookup: hash, wantRemove: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, plain, _, cleanup, te := setupManagerTest(t)
			defer cleanup()
			tr := m.torrentRepo.(*fakeTorrentRepository)
			if c.record != nil {
				tr.torrentJobs["j"] = c.record
			}
			tr.getErr = c.repoGetErr
			if c.nilRepo {
				m.torrentRepo = nil
			}
			reg := m.engines.(*fakeEngineRegistry)
			switch c.engine {
			case "missing":
				delete(reg.engines, "qbittorrent")
			case "plain":
				reg.engines["qbittorrent"] = plain
			}
			var lookups []string
			te.getOwnershipFunc = func(h string) (*TorrentOwnership, error) {
				lookups = append(lookups, h)
				return c.ownership, c.ownershipErr
			}
			var removed []removal
			te.removeTorrentFunc = func(h string, deleteFiles bool) error {
				removed = append(removed, removal{h, deleteFiles})
				return c.removeErr
			}

			j := c.job
			m.removeOwnedTorrentAfterCancel(context.Background(), &j)

			if c.wantLookup == "" {
				if len(lookups) != 0 {
					t.Fatalf("no ownership lookup expected, got %v", lookups)
				}
			} else if len(lookups) != 1 || lookups[0] != c.wantLookup {
				t.Fatalf("expected one lookup of %q, got %v", c.wantLookup, lookups)
			}
			if !c.wantRemove {
				if len(removed) != 0 {
					t.Fatalf("torrent must be left untouched, got removals %v", removed)
				}
				return
			}
			if len(removed) != 1 || removed[0].hash != c.wantLookup || removed[0].deleteFiles {
				t.Fatalf("expected one removal of %q keeping files, got %v", c.wantLookup, removed)
			}
		})
	}
}

// Cancel arrives while GoDownloader still adds the torrent or reads its metadata. The job stays cancelled and its
// torrent does not stay in qBittorrent, but nobody else's torrent is touched. Closing the app is no cancellation.
func TestCancelWhileTheTorrentIsPrepared(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	magnet := "magnet:?xt=urn:btih:" + hash
	owned := &TorrentOwnership{Category: "godownloader", Tags: []string{"j"}}
	cancel := func(t *testing.T, m *Manager) {
		if _, err := m.Cancel(context.Background(), "j"); err != nil {
			t.Errorf("cancel: %v", err)
		}
	}
	stop := func(_ *testing.T, m *Manager) { m.SignalStop() }
	for name, c := range map[string]struct {
		during     string
		act        func(*testing.T, *Manager)
		addErr     error
		ownership  *TorrentOwnership // of the torrent in qBittorrent after it was added
		wantStatus JobStatus
		wantRemove bool
	}{
		"while it is added":                   {"add", cancel, nil, owned, StatusCancelled, true},
		"while it is added, not visible yet":  {"add", cancel, errors.New("visibility could not be confirmed"), owned, StatusCancelled, true},
		"while it is added, of another job":   {"add", cancel, nil, &TorrentOwnership{Category: "godownloader", Tags: []string{"job_other"}}, StatusCancelled, false},
		"while its files are read":            {"files", cancel, nil, owned, StatusCancelled, true},
		"app closed while the torrent is new": {"add", stop, nil, owned, StatusAnalyzing, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _, cleanup, te := setupManagerTest(t)
			defer cleanup()
			if err := m.repo.Create(context.Background(), &Job{ID: "j", Type: TypeTorrent, Engine: "qbittorrent", Status: StatusAnalyzing, Source: magnet}); err != nil {
				t.Fatal(err)
			}
			added, acted, removals := false, false, 0
			te.getOwnershipFunc = func(string) (*TorrentOwnership, error) {
				if !added {
					return nil, nil
				}
				return c.ownership, nil
			}
			te.removeTorrentFunc = func(h string, deleteFiles bool) error {
				if h != hash || deleteFiles {
					t.Errorf("removed %s, with its files: %v", h, deleteFiles)
				}
				removals++
				return nil
			}
			te.addMagnetFunc = func(string) (string, error) {
				if c.during == "add" {
					c.act(t, m)
				}
				added = true
				if c.addErr != nil {
					return "", c.addErr
				}
				return hash, nil
			}
			te.getFilesFunc = func(string) ([]TorrentFile, error) {
				if c.during == "files" && !acted {
					acted = true
					c.act(t, m)
				}
				return []TorrentFile{{Path: "f.bin", Size: 1}}, nil
			}

			m.acquireTorrentMetadata("j", magnet, "")

			got, err := m.repo.GetByID(context.Background(), "j")
			if err != nil || got.Status != c.wantStatus {
				t.Fatalf("job = %+v, %v; want %s", got, err, c.wantStatus)
			}
			if (removals > 0) != c.wantRemove {
				t.Fatalf("%d removals, want removal %v", removals, c.wantRemove)
			}
		})
	}
}

// Cancelled before the work on the torrent began: nothing is added to qBittorrent.
func TestCancelledTorrentIsNotAdded(t *testing.T) {
	m, _, _, cleanup, te := setupManagerTest(t)
	defer cleanup()
	te.addMagnetFunc = func(string) (string, error) {
		t.Error("the torrent of a cancelled job was added")
		return "h", nil
	}
	_ = m.repo.Create(context.Background(), &Job{ID: "j", Type: TypeTorrent, Engine: "qbittorrent", Status: StatusCancelled})
	m.acquireTorrentMetadata("j", "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", "")
	if got, _ := m.repo.GetByID(context.Background(), "j"); got.Status != StatusCancelled {
		t.Fatalf("status = %s", got.Status)
	}
}

// Cancel arrives while the chosen files are set up in qBittorrent: the selection must not queue the job again.
func TestCancelWhileTheSelectionIsApplied(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, te := setupManagerTest(t)
	defer cleanup()
	if err := m.repo.Create(ctx, &Job{ID: "j", Type: TypeTorrent, Engine: "qbittorrent", EngineID: "h", Status: StatusAwaitingSelection, DestinationDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	te.setPrioritiesFunc = func(string) error {
		_, err := m.Cancel(ctx, "j")
		return err
	}
	_, err := m.StartTorrent(ctx, "j", []TorrentFileSelection{{Index: 0, Priority: PriorityNormal}}, false)
	assertUserError(t, err, errJobChanged)
	if got, _ := m.repo.GetByID(ctx, "j"); got.Status != StatusCancelled {
		t.Fatalf("status = %s", got.Status)
	}
}
