package torrent

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lib "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"

	"downloader/internal/job"
	"downloader/internal/osfile"
)

const (
	checkpointInterval = 30 * time.Second // at most this much is loaded again after a crash
	finishAttempts     = 10               // a virus scanner can hold a new file for some seconds
)

// The states have the names qBittorrent uses, because the manager knows those.
const (
	stateMetadata    = "metaDL"
	stateDownloading = "downloading"
	statePaused      = "stoppedDL"
	stateSeeding     = "uploading"
	stateFinished    = "stoppedUP"
	stateError       = "error"
)

// item is a torrent the engine knows, running or not.
type item struct {
	e *Engine

	op sync.Mutex // held while the torrent is started, stopped or changed; taken before mu

	mu       sync.Mutex
	rec      record
	mi       *metainfo.MetaInfo // nil until the content of a magnet link is known
	info     *metainfo.Info
	files    []fileEntry
	run      *run
	complete bool           // every chosen file has its final name
	done     int64          // bytes of the chosen files
	peers    []lib.PeerInfo // from the last run, for a quick start
	removed  bool
}

// run is a torrent that is connected.
type run struct {
	conn     connection
	client   *lib.Client
	torrent  *lib.Torrent
	store    *store // nil while the content of a magnet link is looked up
	down, up *rate.Limiter

	quit    chan struct{}
	stopped chan struct{}
	over    atomic.Bool // ended by itself; only the client has to be closed

	// Guarded by item.mu:
	last              time.Time
	received, sent    int64
	downRate, upRate  float64
	seeders, leechers int

	saved    time.Time // the rest is used by the loop only
	attempts int
}

func (it *item) state() string {
	switch {
	case it.rec.Failure != "":
		return stateError
	case it.info == nil && !it.rec.Stopped:
		return stateMetadata
	case it.complete && it.rec.Stopped:
		return stateFinished
	case it.complete:
		return stateSeeding
	case it.rec.Stopped:
		return statePaused
	default:
		return stateDownloading
	}
}

func (it *item) wanted() []bool {
	wanted := make([]bool, len(it.files))
	for i, p := range it.rec.Priorities {
		wanted[i] = p != job.PrioritySkip
	}
	return wanted
}

// size is the size of the chosen files. It needs mu.
func (it *item) size() (total int64) {
	for i, f := range it.files {
		if it.rec.Priorities[i] != job.PrioritySkip {
			total += f.length
		}
	}
	return total
}

// have counts the bytes of a file in complete pieces.
func (it *item) have(f fileEntry) (n int64) {
	size := it.info.PieceLength
	for p := f.offset / size; p*size < f.offset+f.length; p++ {
		if bitmap(it.rec.Pieces).has(int(p)) {
			n += min((p+1)*size, f.offset+f.length) - max(p*size, f.offset)
		}
	}
	return n
}

// recount works out the progress of a torrent that does not run. It needs mu.
func (it *item) recount() {
	it.done, it.complete = 0, it.info != nil && it.rec.Started
	for i, f := range it.files {
		if it.rec.Priorities[i] == job.PrioritySkip {
			continue
		}
		it.done += it.have(f)
		if it.complete && sizeOf(filepath.Join(it.rec.SavePath, filepath.FromSlash(f.rel))) != f.length {
			it.complete = false
		}
	}
	it.complete = it.complete && it.done == it.size()
}

func (it *item) start() error {
	it.op.Lock()
	defer it.op.Unlock()
	it.mu.Lock()
	if it.removed {
		it.mu.Unlock()
		return errNotFound
	}
	it.rec.Stopped, it.rec.Failure = false, ""
	err := it.save()
	r := it.run
	it.mu.Unlock()
	if err != nil {
		return fmt.Errorf("the torrent cannot be started: %w", err)
	}
	if r != nil {
		if !r.over.Load() {
			return nil
		}
		it.shut()
	}
	return it.open()
}

func (it *item) stop() error {
	it.op.Lock()
	defer it.op.Unlock()
	it.mu.Lock()
	it.rec.Stopped = true
	err := it.save()
	it.mu.Unlock()
	it.shut()
	return err
}

// open connects the torrent. It needs op. When it fails the torrent is stopped.
func (it *item) open() error {
	err := it.connect()
	if err != nil {
		it.mu.Lock()
		it.rec.Stopped = true
		err = errors.Join(err, it.save())
		it.mu.Unlock()
	}
	return err
}

func (it *item) connect() error {
	it.mu.Lock()
	rec, info := it.rec, it.info
	it.mu.Unlock()

	conn, err := connectionFor(it.e.policy(rec.JobID))
	if err != nil {
		return err
	}
	r := &run{
		conn: conn, down: rate.NewLimiter(rate.Inf, burst), up: rate.NewLimiter(rate.Inf, 1<<20),
		quit: make(chan struct{}), stopped: make(chan struct{}), last: time.Now(), saved: time.Now(),
	}
	setLimit(r.down, rec.DownloadLimit)
	setLimit(r.up, rec.UploadLimit)
	spec, err := it.spec(conn)
	if err != nil {
		return err
	}
	private := info != nil && info.Private != nil && *info.Private
	if info == nil {
		spec.Storage = nothing{}
	} else {
		if err := it.claimNames(); err != nil {
			return err
		}
		if r.store, err = newStore(rec.SavePath, it.e.restPath(rec.Hash), info, it.files, it.wanted(), rec.Pieces); err != nil {
			return err
		}
		spec.Storage = r.store
	}
	if it.e.closed.Load() {
		return errors.New("GoDownloader is closing")
	}
	cfg := conn.config(private, r.down, r.up)
	if it.e.adjust != nil {
		it.e.adjust(cfg)
	}
	if r.client, err = conn.open(cfg); err != nil {
		return err
	}
	if r.torrent, _, err = r.client.AddTorrentSpec(spec); err == nil && info != nil && r.torrent.Info() == nil {
		err = errors.New("the torrent is damaged")
	}
	if err != nil {
		r.client.Close()
		if r.store != nil {
			_, _ = r.store.close()
		}
		return err
	}
	r.torrent.SetOnWriteChunkError(func(err error) { it.fail(r, err) })
	if info != nil {
		files := r.torrent.Files()
		for i, f := range it.files {
			files[f.index].SetPriority(priorityOf(rec.Priorities[i]))
		}
	}
	if !private {
		r.torrent.AddPeers(it.peers)
	}
	it.mu.Lock()
	it.run = r
	it.mu.Unlock()
	go it.loop(r)
	return nil
}

func priorityOf(p job.TorrentFilePriority) lib.PiecePriority {
	switch p {
	case job.PrioritySkip:
		return lib.PiecePriorityNone
	case job.PriorityHigh:
		return lib.PiecePriorityHigh
	case job.PriorityMaximum:
		return lib.PiecePriorityReadahead
	default:
		return lib.PiecePriorityNormal
	}
}

// claimNames makes sure at the first start that the files of the torrent do not mix with something the user has. From
// then on everything under these names belongs to the torrent.
func (it *item) claimNames() error {
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.rec.Started {
		return nil
	}
	if err := os.MkdirAll(it.rec.SavePath, 0o755); err != nil {
		return fmt.Errorf("the destination folder cannot be used: %w", err)
	}
	top := it.rec.top()
	if takenIn(it.rec.SavePath, top) {
		return fmt.Errorf("the destination folder already contains %q. Rename or move it, then try again", top)
	}
	it.rec.Started = true
	return it.save()
}

// spec describes the torrent for the library.
func (it *item) spec(conn connection) (*lib.TorrentSpec, error) {
	it.mu.Lock()
	defer it.mu.Unlock()
	spec := &lib.TorrentSpec{}
	if it.rec.Magnet != "" {
		magnet, err := lib.TorrentSpecFromMagnetUri(it.rec.Magnet)
		if err != nil {
			return nil, fmt.Errorf("the magnet link is not valid: %w", err)
		}
		spec = magnet
		spec.Sources = nil // addresses to load a .torrent file from: a link must not make this PC call any address
	}
	if it.mi != nil {
		known, err := lib.TorrentSpecFromMetaInfoErr(it.mi)
		if err != nil {
			return nil, err
		}
		known.Trackers = append(known.Trackers, spec.Trackers...)
		known.Webseeds = append(known.Webseeds, spec.Webseeds...)
		known.PeerAddrs = spec.PeerAddrs
		if !it.info.HasV2() {
			known.PieceLayers = nil // the library gives a torrent without them an empty list, and then refuses it
		}
		spec = known
	}
	if len(it.rec.Trackers) > 0 {
		spec.Trackers = append(spec.Trackers, it.rec.Trackers)
	}
	spec.Trackers = conn.trackers(spec.Trackers)
	spec.Webseeds = webSeeds(spec.Webseeds)
	if conn.proxy != nil {
		spec.DhtNodes = nil
	}
	return spec, nil
}

// shut disconnects the torrent and keeps what it has. It needs op.
func (it *item) shut() {
	it.mu.Lock()
	r := it.run
	it.mu.Unlock()
	if r == nil {
		return
	}
	close(r.quit)
	<-r.stopped
	peers := r.torrent.KnownSwarm()
	r.client.Close()
	var have bitmap
	var err error
	if r.store != nil {
		have, err = r.store.close()
	}

	it.mu.Lock()
	defer it.mu.Unlock()
	it.run = nil
	it.peers = peers[:min(len(peers), 200)]
	if r.store != nil {
		if err == nil {
			it.rec.Pieces = have // otherwise the last checkpoint stays
		} else {
			log.Printf("torrent %s: its files could not be closed properly: %v", it.rec.Hash, err)
		}
		it.recount()
	}
	if err := it.save(); err != nil {
		log.Printf("torrent %s: its state could not be saved: %v", it.rec.Hash, err)
	}
}

// end disconnects a run that is over, unless the user was quicker.
func (it *item) end(r *run) {
	r.over.Store(true)
	go func() {
		it.op.Lock()
		defer it.op.Unlock()
		it.mu.Lock()
		current := it.run == r
		it.mu.Unlock()
		if current {
			it.shut()
		}
	}()
}

func (it *item) fail(r *run, err error) {
	message := err.Error()
	if osfile.IsDiskFull(err) {
		message = "There is not enough space on the drive."
	}
	it.mu.Lock()
	if it.run != r || it.rec.Failure != "" || r.over.Load() {
		it.mu.Unlock()
		return
	}
	it.rec.Failure, it.rec.Stopped = message, true
	it.mu.Unlock()
	log.Printf("torrent %s stopped: %v", it.rec.Hash, err)
	it.end(r)
}

func (it *item) loop(r *run) {
	defer close(r.stopped)
	ticker := time.NewTicker(it.e.interval)
	defer ticker.Stop()
	for !r.over.Load() {
		var known <-chan struct{}
		if r.store == nil {
			known = r.torrent.GotInfo()
		}
		select {
		case <-r.quit:
			it.measure(r)
			return
		case <-known:
			it.contentKnown(r)
			return
		case <-ticker.C:
			it.measure(r)
			if r.store != nil {
				it.advance(r)
			}
		}
	}
}

// contentKnown takes over the content of a magnet link. The user chooses the files next, so the torrent stops here.
func (it *item) contentKnown(r *run) {
	found := r.torrent.Metainfo()
	mi := &metainfo.MetaInfo{InfoBytes: found.InfoBytes, PieceLayers: found.PieceLayers}
	it.mu.Lock()
	err := it.belongs(found.InfoBytes)
	if err == nil {
		err = it.setMetainfo(mi)
	}
	if err == nil {
		var data strings.Builder
		if err = mi.Write(&data); err == nil {
			err = writeFile(it.e.infoPath(it.rec.Hash), []byte(data.String()))
		}
	}
	if err == nil {
		it.rec.Stopped = true
		err = it.save()
	}
	it.mu.Unlock()
	if err != nil {
		it.fail(r, err)
		return
	}
	it.end(r)
}

// belongs checks that a stranger did not send the content of another torrent. Versions of the library did not do that.
func (it *item) belongs(info []byte) error {
	v1, v2 := sha1.Sum(info), sha256.Sum256(info)
	if hash := it.rec.Hash; hash != hex.EncodeToString(v1[:]) && hash != hex.EncodeToString(v2[:20]) {
		return errors.New("the content does not belong to this magnet link")
	}
	return nil
}

func (it *item) measure(r *run) {
	stats := r.torrent.Stats()
	received, sent := stats.BytesReadUsefulData.Int64(), stats.BytesWrittenData.Int64()
	it.mu.Lock()
	defer it.mu.Unlock()
	now := time.Now()
	elapsed := now.Sub(r.last).Seconds()
	if elapsed <= 0 {
		return
	}
	// Some seconds together: data arrives in bursts.
	weight := min(1, elapsed/3)
	r.downRate += (float64(received-r.received)/elapsed - r.downRate) * weight
	r.upRate += (float64(sent-r.sent)/elapsed - r.upRate) * weight
	it.rec.Uploaded += sent - r.sent
	if it.complete && !it.rec.Stopped {
		it.rec.SeedingTime += elapsed
	}
	r.last, r.received, r.sent = now, received, sent
	r.seeders, r.leechers = stats.ConnectedSeeders, max(0, stats.ActivePeers-stats.ConnectedSeeders)
}

// advance finishes files, saves the progress and ends the seeding at its limit.
func (it *item) advance(r *run) {
	ready := r.store.complete()
	if len(ready) > 0 || (r.store.hasChanged() && time.Since(r.saved) >= checkpointInterval) {
		if err := it.checkpoint(r); err != nil {
			it.fail(r, err)
			return
		}
	}
	for _, f := range ready {
		if err := r.store.finish(f); err != nil {
			if r.attempts++; r.attempts >= finishAttempts || osfile.IsDiskFull(err) {
				it.fail(r, fmt.Errorf("the finished file %s could not get its name: %w", filepath.Base(f.path), err))
				return
			}
			break
		}
		r.attempts = 0
	}

	done := it.loaded(r)
	it.mu.Lock()
	it.done = done
	finished := !it.complete && r.store.finished()
	if finished {
		it.complete, it.done = true, it.size()
	}
	enough := it.complete && it.enoughSeeded()
	if enough {
		it.rec.Stopped = true
	}
	var err error
	if finished || enough || time.Since(r.saved) >= 2*checkpointInterval {
		r.saved = time.Now()
		err = it.save()
	}
	it.mu.Unlock()
	if err != nil {
		it.fail(r, err)
	} else if enough {
		it.end(r)
	}
}

func (it *item) checkpoint(r *run) error {
	have, err := r.store.checkpoint()
	if err != nil {
		return err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	it.rec.Pieces, r.saved = have, time.Now()
	return it.save()
}

// loaded counts the bytes of the chosen files, including pieces that are not complete.
func (it *item) loaded(r *run) (n int64) {
	files := r.torrent.Files()
	for i, f := range it.files { // files and priorities do not change while the torrent runs
		if it.rec.Priorities[i] != job.PrioritySkip {
			n += files[f.index].BytesCompleted()
		}
	}
	return n
}

// enoughSeeded needs mu.
func (it *item) enoughSeeded() bool {
	if l := it.rec.RatioLimit; l != nil && it.ratio() >= *l {
		return true
	}
	return it.rec.SeedingLimit != nil && it.rec.SeedingTime >= float64(*it.rec.SeedingLimit)
}

func (it *item) ratio() float64 {
	if it.done <= 0 {
		return 0
	}
	return float64(it.rec.Uploaded) / float64(it.done)
}

func (it *item) choose(selections []job.TorrentFileSelection) error {
	it.op.Lock()
	defer it.op.Unlock()
	it.mu.Lock()
	if it.info == nil {
		it.mu.Unlock()
		return errors.New("the files of the torrent are not known yet")
	}
	priorities := slices.Clone(it.rec.Priorities)
	it.mu.Unlock()
	for _, s := range selections {
		if s.Index < 0 || s.Index >= len(priorities) || !job.ValidPriority(s.Priority) {
			return fmt.Errorf("there is no file %d with priority %q", s.Index, s.Priority)
		}
		priorities[s.Index] = s.Priority
	}
	if slices.Equal(priorities, it.rec.Priorities) {
		return nil
	}

	it.mu.Lock()
	running := it.run != nil && !it.run.over.Load()
	it.mu.Unlock()
	it.shut()
	it.mu.Lock()
	for i, f := range it.files {
		if (priorities[i] == job.PrioritySkip) != (it.rec.Priorities[i] == job.PrioritySkip) {
			// The data of this file moves to another place on the drive: load it again.
			for p := f.offset / it.info.PieceLength; p*it.info.PieceLength < f.offset+f.length; p++ {
				if bitmap(it.rec.Pieces).has(int(p)) {
					bitmap(it.rec.Pieces).set(int(p), false)
				}
			}
		}
	}
	it.rec.Priorities = priorities
	it.recount()
	err := it.save()
	it.mu.Unlock()
	if err != nil || !running {
		return err
	}
	return it.open()
}

// remove forgets the torrent. Finished files stay unless deleteFiles is set.
func (it *item) remove(deleteFiles bool) error {
	it.op.Lock()
	defer it.op.Unlock()
	it.shut()
	it.mu.Lock()
	defer it.mu.Unlock()
	it.removed = true
	if it.rec.Started {
		var err error
		for attempt := 0; attempt < 10; attempt++ {
			if err = removeUnfinished(it.rec.SavePath, it.files, deleteFiles); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond) // a virus scanner can hold a file for a moment
		}
		if err != nil {
			log.Printf("torrent %s: some unfinished files could not be deleted: %v", it.rec.Hash, err)
		}
	}
	it.e.forget(it)
	for _, path := range []string{it.e.restPath(it.rec.Hash) + partSuffix, it.e.infoPath(it.rec.Hash)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("torrent %s: %v", it.rec.Hash, err)
		}
	}
	if err := os.Remove(it.e.recordPath(it.rec.Hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
