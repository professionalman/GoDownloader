package job

import (
	"context"
	"log"
)

// removeOwnedTorrentAfterCancel removes the torrent GoDownloader added to the engine of a job (to fetch metadata) when
// the job was cancelled before its download started (while its metadata was fetched or it awaited file selection). C2b, Stage C: that
// cancel used to leave the torrent behind in the user's shared qBittorrent.
//
// TOR-EXT ownership rule: only a torrent proven to be this job's - category "godownloader" AND the job-ID tag - is
// removed, and never with its files. An external, unowned or ambiguous torrent is left untouched. Failures are logged;
// the cancellation itself has already been committed.
func (m *Manager) removeOwnedTorrentAfterCancel(ctx context.Context, j *Job) {
	hash := j.EngineID
	if hash == "" && m.torrentRepo != nil {
		if rec, err := m.torrentRepo.GetTorrentJob(ctx, j.ID); err == nil && rec != nil {
			hash = rec.InfoHash
		}
	}
	if hash == "" {
		return
	}
	eng, ok := m.engines.Get(torrentEngineOf(j))
	if !ok {
		return
	}
	torrentEng, ok := eng.(ITorrentEngine)
	if !ok {
		return
	}
	ownership, err := torrentEng.GetTorrentOwnership(ctx, hash)
	if err != nil {
		log.Printf("cancel: job %s: could not check torrent %s in %s, left as is: %v", j.ID, hash, engineDisplayName(torrentEngineOf(j)), err)
		return
	}
	if ownership == nil {
		return // already gone
	}
	if !torrentOwnedByJob(ownership, j.ID) {
		log.Printf("cancel: job %s: torrent %s is not proven to be this job's (category %q), left untouched", j.ID, hash, ownership.Category)
		return
	}
	if err := torrentEng.RemoveTorrent(ctx, hash, false); err != nil {
		log.Printf("cancel: job %s: removing its torrent %s from %s failed: %v", j.ID, hash, engineDisplayName(torrentEngineOf(j)), err)
		return
	}
	log.Printf("cancel: job %s: removed its torrent %s from %s (files kept)", j.ID, hash, engineDisplayName(torrentEngineOf(j)))
}

// torrentOwnedByJob reports durable GoDownloader ownership of a torrent by jobID (category + job tag).
func torrentOwnedByJob(o *TorrentOwnership, jobID string) bool {
	if o == nil || o.Category != "godownloader" {
		return false
	}
	for _, tag := range o.Tags {
		if tag == jobID {
			return true
		}
	}
	return false
}
