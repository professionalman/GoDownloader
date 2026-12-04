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
