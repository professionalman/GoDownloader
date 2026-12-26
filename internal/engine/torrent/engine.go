// Package torrent is the built-in torrent engine. It keeps its torrents itself, like a separate torrent program would,
// but connects none of them after a start before the manager has told it the network settings and resumes it.
package torrent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lib "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

const (
	EngineName = "torrent"
	category   = "godownloader"

	closingTime = 10 * time.Second
)

// The manager looks for "not found" in the text.
var errNotFound = errors.New("torrent not found")

var (
	_ job.ITorrentEngine           = (*Engine)(nil)
	_ job.ITorrentRawStateProvider = (*Engine)(nil)
	_ job.IDownloadLimitController = (*Engine)(nil)
	_ job.IUploadLimitController   = (*Engine)(nil)
	_ job.ITrackerController       = (*Engine)(nil)
	_ job.ISeedingPolicyController = (*Engine)(nil)
	_ job.IShutdownableEngine      = (*Engine)(nil)
	_ job.ICleanupableEngine       = (*Engine)(nil)
)

type Engine struct {
	dir             string
	interval        time.Duration
	checkpointBytes int64
	adjust          func(*lib.ClientConfig) // for tests
	local           bool                    // see connection
	closed          atomic.Bool

	mu       sync.Mutex
	items    map[string]*item
	policies map[string]*networkpolicy.RuntimePolicy // by job

	names   sync.Mutex
	claimed map[string]string // file or folder in a destination folder -> hash of the torrent it belongs to
}

// New opens the engine, which keeps its own files in dir.
func New(dir string) (*Engine, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("the folder of the torrent engine cannot be created: %w", err)
	}
	e := &Engine{
		dir: dir, interval: time.Second, checkpointBytes: checkpointBytes,
		items: map[string]*item{}, policies: map[string]*networkpolicy.RuntimePolicy{}, claimed: map[string]string{},
	}
	records, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range records {
		it, err := e.loadItem(path)
		if err != nil {
			log.Printf("torrent engine: %s is left out: %v", filepath.Base(path), err)
			continue
		}
		it.recount()
		e.items[it.rec.Hash] = it
	}
	return e, nil
}

func (e *Engine) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{
		Pause: true, Resume: true, Cancel: true, Retry: true,
		GlobalDownloadLimit: true, PerJobDownloadLimit: true, PerJobUploadLimit: true,
		FileSelection: true, Trackers: true, SeedingPolicy: true, Proxy: true,
		ProxyProtocols: []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolSOCKS5},
	}
}

func (e *Engine) find(hash string) (*item, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it := e.items[strings.ToLower(hash)]
	if it == nil {
		return nil, errNotFound
	}
	return it, nil
}

func (e *Engine) forget(it *item) {
	e.mu.Lock()
	delete(e.items, it.rec.Hash)
	e.mu.Unlock()
	e.names.Lock()
	if key := claim(it.rec.SavePath, it.rec.top()); e.claimed[key] == it.rec.Hash {
		delete(e.claimed, key)
	}
	e.names.Unlock()
}

func (e *Engine) policy(jobID string) *networkpolicy.RuntimePolicy {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.policies[jobID]
}

// SetTorrentPolicy tells the engine the network settings of a job. A torrent that runs with another proxy connects anew.
func (e *Engine) SetTorrentPolicy(_ context.Context, jobID string, policy *networkpolicy.RuntimePolicy) error {
	conn, connErr := connectionFor(policy)
	e.mu.Lock()
	e.policies[jobID] = policy
	items := make([]*item, 0, len(e.items))
	for _, it := range e.items {
		items = append(items, it)
	}
	e.mu.Unlock()
	for _, it := range items {
		if err := it.reconnect(jobID, conn, connErr != nil); err != nil {
			return err
		}
	}
	return connErr
}

func (it *item) reconnect(jobID string, conn connection, broken bool) error {
	it.mu.Lock()
	affected := it.rec.JobID == jobID && it.run != nil && (broken || !it.run.conn.same(conn))
	it.mu.Unlock()
	if !affected {
		return nil
	}
	it.op.Lock()
	defer it.op.Unlock()
	it.mu.Lock()
	running := it.run != nil && !it.run.over.Load()
	it.mu.Unlock()
	it.shut()
	it.mu.Lock()
	running = running && !it.rec.Stopped // it can have stopped by itself meanwhile
	it.mu.Unlock()
	if !running || broken {
		return nil
	}
	return it.open()
}

func (e *Engine) add(it *item) error {
	e.mu.Lock()
	if e.items[it.rec.Hash] != nil {
		e.mu.Unlock()
		return &job.EngineAPIError{Operation: "add torrent", StatusCode: http.StatusConflict, Detail: "already added"}
	}
	e.items[it.rec.Hash] = it
	e.mu.Unlock()
	it.mu.Lock()
	err := it.save()
	it.mu.Unlock()
	if err != nil {
		_ = it.remove(false)
	}
	return err
}

func (e *Engine) AddMagnet(_ context.Context, magnet, savePath, jobID string) (string, error) {
	hash, err := job.ExtractMagnetHash(magnet)
	if err != nil {
		return "", err
	}
	it := &item{e: e, rec: record{Hash: strings.ToLower(hash), JobID: jobID, Magnet: magnet, SavePath: savePath}}
	if err := e.add(it); err != nil {
		return "", err
	}
	if err := it.start(); err != nil {
		return "", errors.Join(err, it.remove(false))
	}
	return it.rec.Hash, nil
}

func (e *Engine) AddTorrentFile(_ context.Context, filePath, savePath, jobID string) (string, error) {
	identity, err := job.ExtractTorrentIdentityFromFile(filePath)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	mi, err := metainfo.Load(strings.NewReader(string(data)))
	if err != nil {
		return "", fmt.Errorf("the torrent file is damaged: %w", err)
	}
	it := &item{e: e, rec: record{
		Hash: strings.ToLower(identity.QBitTorrentID), JobID: jobID, SavePath: savePath, Stopped: true,
	}}
	if e.known(it.rec.Hash) {
		return "", &job.EngineAPIError{Operation: "add torrent", StatusCode: http.StatusConflict, Detail: "already added"}
	}
	if err := it.setMetainfo(mi); err != nil {
		return "", err
	}
	if err := writeFile(e.infoPath(it.rec.Hash), data); err != nil {
		return "", err
	}
	if err := e.add(it); err != nil {
		return "", err
	}
	return it.rec.Hash, nil
}

func (e *Engine) known(hash string) bool {
	_, err := e.find(hash)
	return err == nil
}

func (e *Engine) GetTorrentOwnership(_ context.Context, hash string) (*job.TorrentOwnership, error) {
	it, err := e.find(hash)
	if err != nil {
		return nil, nil
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return &job.TorrentOwnership{Hash: it.rec.Hash, Category: category, Tags: []string{it.rec.JobID}}, nil
}

// AdoptTorrent hands a torrent of an earlier attempt over to a job.
func (e *Engine) AdoptTorrent(_ context.Context, hash, jobID string) error {
	it, err := e.find(hash)
	if err != nil {
		return err
	}
	it.mu.Lock()
	if it.removed {
		it.mu.Unlock()
		return errNotFound
	}
	it.rec.JobID = jobID
	it.rec.Failure = ""
	lookUp := it.info == nil && it.run == nil
	err = it.save()
	it.mu.Unlock()
	if err == nil && lookUp {
		err = it.start() // the manager waits for the list of files
	}
	return err
}

func (e *Engine) GetFiles(_ context.Context, hash string) ([]job.TorrentFile, error) {
	it, err := e.find(hash)
	if err != nil {
		return nil, err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	var live []*lib.File
	if it.run != nil && it.run.store != nil {
		live = it.run.torrent.Files()
	}
	files := make([]job.TorrentFile, len(it.files))
	for i, f := range it.files {
		done := f.length
		if !it.complete || it.rec.Priorities[i] == job.PrioritySkip {
			if live != nil {
				done = live[f.index].BytesCompleted()
			} else if done = it.have(f); it.rec.Priorities[i] != job.PrioritySkip {
				done = it.onDrive(f)
			}
		}
		files[i] = job.TorrentFile{
			Index: i, Path: f.rel, Size: f.length, Progress: percent(done, f.length),
			Priority: it.rec.Priorities[i], Selected: it.rec.Priorities[i] != job.PrioritySkip,
		}
	}
	return files, nil
}

func percent(done, total int64) float64 {
	if total <= 0 {
		return 100
	}
	return min(100, float64(done)*100/float64(total))
}

func (e *Engine) SetFilePriorities(_ context.Context, hash string, selections []job.TorrentFileSelection) error {
	it, err := e.find(hash)
	if err != nil {
		return err
	}
	return it.choose(selections)
}

func (e *Engine) StartDownload(_ context.Context, hash string) error {
	it, err := e.find(hash)
	if err != nil {
		return err
	}
	return it.start()
}

func (e *Engine) StopDownload(_ context.Context, hash string) error {
	it, err := e.find(hash)
	if err != nil {
		return err
	}
	return it.stop()
}

// RemoveTorrent forgets a torrent. A torrent the engine does not know is fine: nothing is left to do.
func (e *Engine) RemoveTorrent(_ context.Context, hash string, deleteFiles bool) error {
	it, err := e.find(hash)
	if err != nil {
		return nil
	}
	return it.remove(deleteFiles)
}

func (e *Engine) GetTorrentInfo(_ context.Context, hash string) (*job.TorrentInfo, error) {
	it, err := e.find(hash)
	if err != nil {
		return nil, err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	info := &job.TorrentInfo{
		Name: it.name(), InfoHash: it.rec.Hash, Uploaded: it.rec.Uploaded, Ratio: it.ratio(),
		SeedingTimeSeconds: int64(it.rec.SeedingTime),
	}
	for _, f := range it.files {
		info.TotalSize += f.length
	}
	if r := it.run; r != nil {
		info.Seeders, info.Leechers, info.UploadSpeed = r.seeders, r.leechers, int64(r.upRate)
	}
	return info, nil
}

// name is empty until the content of the torrent is known.
func (it *item) name() string {
	if it.info == nil {
		return ""
	}
	if name := strings.TrimSpace(it.info.BestName()); name != "" && !strings.EqualFold(name, it.rec.Hash) {
		return name
	}
	return "Torrent " + it.rec.Hash[:8]
}

func (e *Engine) GetRawState(_ context.Context, hash string) (string, error) {
	it, err := e.find(hash)
	if err != nil {
		return "", err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.state(), nil
}

func (e *Engine) HealthCheck(context.Context) error {
	if e.closed.Load() {
		return errors.New("the torrent engine is closed")
	}
	return nil
}

func (e *Engine) Start(ctx context.Context, j *job.Job, _ string) (string, error) {
	if j.EngineID == "" {
		return "", errors.New("the torrent has not been added yet")
	}
	return j.EngineID, e.StartDownload(ctx, j.EngineID)
}

func (e *Engine) Pause(ctx context.Context, j *job.Job) error {
	if j.EngineID == "" {
		return nil
	}
	return e.StopDownload(ctx, j.EngineID)
}

func (e *Engine) Resume(ctx context.Context, j *job.Job) error {
	if j.EngineID == "" {
		return nil
	}
	return e.StartDownload(ctx, j.EngineID)
}

func (e *Engine) Cancel(ctx context.Context, j *job.Job) error {
	if j.EngineID == "" {
		return nil
	}
	return e.RemoveTorrent(ctx, j.EngineID, false)
}

func (e *Engine) Status(_ context.Context, j *job.Job) (*job.EngineStatus, error) {
	it, err := e.find(j.EngineID)
	if err != nil {
		return nil, err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	state, total := it.state(), it.size()
	s := &job.EngineStatus{
		Status: statusOf(state), RawState: state, Error: it.rec.Failure, FileName: it.name(),
		TotalBytes: total, CompletedBytes: it.done, Uploaded: it.rec.Uploaded, Ratio: it.ratio(),
		SeedingTimeSeconds: int64(it.rec.SeedingTime),
	}
	if it.info != nil {
		s.Progress = percent(it.done, total)
		private := it.info.Private != nil && *it.info.Private
		s.TorrentPrivate = &private
		if !it.complete {
			s.Progress = min(s.Progress, 99.9) // the last files still get their names
		}
	}
	if r := it.run; r != nil && !it.rec.Stopped {
		s.Seeders, s.Leechers, s.UploadSpeed = r.seeders, r.leechers, int64(r.upRate)
		if state == stateDownloading {
			s.SpeedBytesPerSecond = int64(r.downRate)
			if r.downRate >= 1 {
				s.ETASeconds = int64(float64(total-it.done) / r.downRate)
			}
		}
	}
	return s, nil
}

func statusOf(state string) job.JobStatus {
	switch state {
	case stateMetadata:
		return job.StatusAnalyzing
	case stateDownloading:
		return job.StatusDownloading
	case statePaused:
		return job.StatusPaused
	case stateSeeding:
		return job.StatusSeeding
	case stateFinished:
		return job.StatusCompleted
	default:
		return job.StatusFailed
	}
}

func (e *Engine) SetDownloadLimit(_ context.Context, j *job.Job, bytesPerSecond int64) error {
	return e.setLimits(j.EngineID, func(it *item) {
		it.rec.DownloadLimit = bytesPerSecond
		if it.run != nil {
			setLimit(it.run.down, bytesPerSecond)
		}
	})
}

func (e *Engine) SetUploadLimit(_ context.Context, j *job.Job, bytesPerSecond int64) error {
	return e.setLimits(j.EngineID, func(it *item) {
		it.rec.UploadLimit = bytesPerSecond
		if it.run != nil {
			setLimit(it.run.up, bytesPerSecond)
		}
	})
}

func (e *Engine) setLimits(hash string, set func(*item)) error {
	it, err := e.find(hash)
	if err != nil {
		return err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.removed {
		return errNotFound
	}
	set(it)
	return it.save()
}

func (e *Engine) GetDownloadLimit(_ context.Context, j *job.Job) (int64, error) {
	it, err := e.find(j.EngineID)
	if err != nil {
		return 0, err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.rec.DownloadLimit, nil
}

func (e *Engine) GetUploadLimit(_ context.Context, j *job.Job) (int64, error) {
	it, err := e.find(j.EngineID)
	if err != nil {
		return 0, err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.rec.UploadLimit, nil
}

func (e *Engine) ApplySeedingPolicy(_ context.Context, j *job.Job, policy networkpolicy.SeedingPolicy) error {
	return e.setLimits(j.EngineID, func(it *item) {
		it.rec.RatioLimit, it.rec.SeedingLimit = nil, nil
		switch policy.Mode {
		case networkpolicy.SeedingModeRatio:
			it.rec.RatioLimit = policy.RatioLimit
		case networkpolicy.SeedingModeDuration:
			it.rec.SeedingLimit = policy.TimeLimitSeconds
		case networkpolicy.SeedingModeRatioOrDuration:
			it.rec.RatioLimit, it.rec.SeedingLimit = policy.RatioLimit, policy.TimeLimitSeconds
		}
	})
}

func (e *Engine) GetTrackers(_ context.Context, j *job.Job) ([]networkpolicy.Tracker, error) {
	it, err := e.find(j.EngineID)
	if err != nil {
		return nil, err
	}
	spec, err := it.spec(connection{}) // also those a proxy keeps from being used
	if err != nil {
		return nil, err
	}
	trackers := []networkpolicy.Tracker{}
	for _, tier := range spec.Trackers {
		for _, address := range tier {
			if !slices.ContainsFunc(trackers, func(t networkpolicy.Tracker) bool { return t.URL == address }) {
				trackers = append(trackers, networkpolicy.Tracker{URL: address})
			}
		}
	}
	return trackers, nil
}

func (e *Engine) AddTrackers(_ context.Context, j *job.Job, trackers []string) error {
	return e.setLimits(j.EngineID, func(it *item) {
		var added []string
		for _, address := range trackers {
			if !slices.Contains(it.rec.Trackers, address) {
				added = append(added, address)
			}
		}
		it.rec.Trackers = append(it.rec.Trackers, added...)
		if it.run != nil {
			it.run.addTrackers(added)
		}
	})
}

func (e *Engine) GetTorrentPrivacy(_ context.Context, j *job.Job) (bool, error) {
	it, err := e.find(j.EngineID)
	if err != nil {
		return false, err
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.info != nil && it.info.Private != nil && *it.info.Private, nil
}

// Cleanup forgets the network settings of a job that is over.
func (e *Engine) Cleanup(jobID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.policies, jobID)
}

// Shutdown disconnects all torrents and saves them. They continue when the manager resumes them after the next start.
func (e *Engine) Shutdown() {
	e.closed.Store(true)
	e.mu.Lock()
	var all sync.WaitGroup
	for _, it := range e.items {
		all.Add(1)
		go func() {
			defer all.Done()
			it.op.Lock()
			defer it.op.Unlock()
			it.shut()
		}()
	}
	e.mu.Unlock()
	saved := make(chan struct{})
	go func() { all.Wait(); close(saved) }()
	select {
	case <-saved:
	case <-time.After(closingTime):
		log.Printf("torrent engine: some torrents did not stop in time; they continue from their last saved state")
	}
}
