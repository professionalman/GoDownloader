// Package nativehttp is GoDownloader's built-in HTTP(S) download engine.
//
// HTTP-1 (experimental core): one connection per download, written positionally into a staging file
// ("<name>.part") inside the Job's own work directory, with a durable checkpoint (remote identity and verified
// bytes) in SQLite. A checkpoint only ever records bytes that were flushed to disk first, so a resume never trusts
// unsaved data. Resume asks for the remaining range with If-Range and accepts it only when the server proves it is
// the same file; otherwise the download restarts from the beginning. The finished file is renamed from .part and
// handed to GoDownloader's journaled finalization, exactly like aria2 output.
package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/storage"
)

// EngineName is the registry and Job engine name of the built-in HTTP engine.
const EngineName = string(job.EngineFamilyNativeHTTP)

// CheckpointStore persists HTTP checkpoints (implemented by the SQLite execution repository).
type CheckpointStore interface {
	SaveHTTPCheckpoint(ctx context.Context, cp *job.HTTPCheckpoint, segments []job.HTTPCheckpointSegment) error
	GetHTTPCheckpoint(ctx context.Context, jobID string) (*job.HTTPCheckpoint, []job.HTTPCheckpointSegment, error)
}

var (
	_ job.IEngine                        = (*Engine)(nil)
	_ job.IDownloadLimitController       = (*Engine)(nil)
	_ job.IGlobalDownloadLimitController = (*Engine)(nil)
	_ job.IShutdownableEngine            = (*Engine)(nil)
)

// Engine runs native HTTP transfers. It is safe for concurrent use.
type Engine struct {
	store  CheckpointStore
	global *limiter

	mu        sync.Mutex
	transfers map[string]*transfer

	checkpointInterval time.Duration
	checkpointBytes    int64
	defaultRetryWait   time.Duration
	defaultMaxAttempts int
	stopTimeout        time.Duration
	// freeBytes reports the free space of the volume holding a path (nil: not checked).
	freeBytes func(path string) (int64, error)
}

// New returns a native HTTP engine that keeps its checkpoints in store.
func New(store CheckpointStore) *Engine {
	return &Engine{
		store:              store,
		global:             newLimiter(0),
		transfers:          make(map[string]*transfer),
		checkpointInterval: time.Second,
		checkpointBytes:    8 << 20,
		defaultRetryWait:   5 * time.Second,
		defaultMaxAttempts: 5,
		stopTimeout:        30 * time.Second,
		freeBytes:          storage.NewOSFreeSpaceProvider().FreeBytes,
	}
}

// ensureSpace fails the download when the volume of dir cannot hold need more bytes (a fresh download needs its
// full size, a resumed one the rest). An unreadable free-space figure does not block the download.
func (e *Engine) ensureSpace(dir string, need int64) error {
	if e.freeBytes == nil || need <= 0 {
		return nil
	}
	free, err := e.freeBytes(dir)
	if err != nil || free >= need {
		return nil
	}
	return permanent(fmt.Sprintf("Not enough disk space is available (needs %s more, %s free).", humanBytes(need), humanBytes(free)), nil)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (e *Engine) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{
		Pause: true, Resume: true, Cancel: true, Retry: true,
		GlobalDownloadLimit: true, PerJobDownloadLimit: true,
		Proxy: true, UserAgent: true, CustomHeaders: true, RetryPolicy: true, TimeoutPolicy: true, Connections: true,
		ProxyProtocols: []networkpolicy.ProxyProtocol{
			networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolHTTPS, networkpolicy.ProxyProtocolSOCKS5,
		},
	}
}

// Start begins (or, with a valid checkpoint, resumes) the download of j into dir. The engine ID is the Job ID.
func (e *Engine) Start(_ context.Context, j *job.Job, dir string) (string, error) {
	if dir == "" {
		return "", errors.New("the built-in HTTP engine needs a download directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create download directory: %w", err)
	}
	t := newTransfer(j, dir)
	if _, err := newRequestSettings(t.runtime); err != nil {
		return "", fmt.Errorf("invalid network settings: %w", err)
	}
	e.mu.Lock()
	if cur := e.transfers[j.ID]; cur != nil && cur.running() {
		e.mu.Unlock()
		return j.ID, nil
	}
	e.transfers[j.ID] = t
	e.mu.Unlock()
	e.launch(t)
	return j.ID, nil
}

// Pause stops the transfer; its checkpoint and staging file are kept for Resume.
func (e *Engine) Pause(_ context.Context, j *job.Job) error {
	if t := e.get(j.ID); t != nil {
		e.stop(t, job.StatusPaused)
	}
	return nil
}

// Resume continues a paused (or, after a restart, unknown) transfer from its checkpoint.
func (e *Engine) Resume(_ context.Context, j *job.Job) error {
	e.mu.Lock()
	t := e.transfers[j.ID]
	if t != nil && t.running() {
		e.mu.Unlock()
		return nil
	}
	dir := j.WorkDir
	var previous *networkpolicy.RuntimePolicy
	if t != nil {
		dir = t.dir
		previous = t.runtime
	}
	if dir == "" {
		e.mu.Unlock()
		return fmt.Errorf("no download directory recorded for job %s", j.ID)
	}
	t = newTransfer(j, dir)
	if j.RuntimeNetworkPolicy() == nil && previous != nil {
		// No freshly prepared policy: keep the one the transfer ran with (it carries the proxy password and
		// sensitive header values; the stored Job policy does not).
		t.runtime = previous
		t.limit.setRate(previous.Policy.DownloadLimitBytesPerSecond)
	}
	e.transfers[j.ID] = t
	e.mu.Unlock()
	e.launch(t)
	return nil
}

// Cancel stops the transfer for good. The Job's work directory (staging file) is removed by the Job manager.
func (e *Engine) Cancel(_ context.Context, j *job.Job) error {
	e.mu.Lock()
	t := e.transfers[j.ID]
	delete(e.transfers, j.ID)
	e.mu.Unlock()
	if t != nil {
		e.stop(t, job.StatusCancelled)
	}
	return nil
}

// Status reports the transfer of j. After an application restart no transfer is in memory: a Job that was
// downloading is re-attached by resuming from its checkpoint, a paused Job reports its checkpointed progress.
func (e *Engine) Status(ctx context.Context, j *job.Job) (*job.EngineStatus, error) {
	if t := e.get(j.ID); t != nil {
		return t.status(), nil
	}
	switch j.Status {
	case job.StatusDownloading, job.StatusQueued:
		if j.WorkDir == "" {
			return nil, fmt.Errorf("built-in HTTP transfer for job %s cannot be resumed: no download directory recorded", j.ID)
		}
		if err := e.Resume(ctx, j); err != nil {
			return nil, err
		}
		log.Printf("native_http: re-attached job %s from its checkpoint", j.ID)
		return e.get(j.ID).status(), nil
	case job.StatusPaused:
		st := &job.EngineStatus{Status: job.StatusPaused, TotalBytes: j.TotalBytes, CompletedBytes: j.CompletedBytes}
		if cp, _, err := e.store.GetHTTPCheckpoint(ctx, j.ID); err == nil && cp != nil {
			st.CompletedBytes = cp.VerifiedBytes
			if cp.ContentLength > 0 {
				st.TotalBytes = cp.ContentLength
				st.Progress = float64(cp.VerifiedBytes) / float64(cp.ContentLength) * 100
			}
		}
		return st, nil
	case job.StatusCancelled:
		return &job.EngineStatus{Status: job.StatusCancelled}, nil
	}
	return nil, fmt.Errorf("no built-in HTTP transfer is running for job %s", j.ID)
}

func (e *Engine) SetDownloadLimit(_ context.Context, j *job.Job, bytesPerSecond int64) error {
	t := e.get(j.ID)
	if t == nil {
		return fmt.Errorf("no built-in HTTP transfer for job %s", j.ID)
	}
	t.limit.setRate(bytesPerSecond)
	return nil
}

func (e *Engine) GetDownloadLimit(_ context.Context, j *job.Job) (int64, error) {
	t := e.get(j.ID)
	if t == nil {
		return 0, fmt.Errorf("no built-in HTTP transfer for job %s", j.ID)
	}
	return t.limit.getRate(), nil
}

func (e *Engine) SetGlobalDownloadLimit(_ context.Context, bytesPerSecond int64) error {
	e.global.setRate(bytesPerSecond)
	return nil
}

func (e *Engine) GetGlobalDownloadLimit(_ context.Context) (int64, error) {
	return e.global.getRate(), nil
}

// Shutdown stops every running transfer after saving its checkpoint. The Jobs stay DOWNLOADING in the database, so
// the next start re-attaches them (Status).
func (e *Engine) Shutdown() {
	e.mu.Lock()
	running := make([]*transfer, 0, len(e.transfers))
	for _, t := range e.transfers {
		if t.running() {
			running = append(running, t)
		}
	}
	e.mu.Unlock()
	var wg sync.WaitGroup
	for _, t := range running {
		wg.Add(1)
		go func(t *transfer) {
			defer wg.Done()
			e.stop(t, job.StatusDownloading)
		}(t)
	}
	wg.Wait()
}

func (e *Engine) get(id string) *transfer {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.transfers[id]
}

func (e *Engine) launch(t *transfer) {
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	t.mu.Lock()
	t.state = job.StatusDownloading
	t.errMsg = ""
	t.cancel = cancel
	t.finished = finished
	t.mu.Unlock()
	go func() {
		defer close(finished)
		defer cancel()
		e.run(ctx, t)
	}()
}

// stop cancels t, waits for it to save its checkpoint and close its file, and records state (a completed or failed
// transfer keeps its outcome).
func (e *Engine) stop(t *transfer, state job.JobStatus) {
	t.mu.Lock()
	cancel, finished := t.cancel, t.finished
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if finished != nil {
		select {
		case <-finished:
		case <-time.After(e.stopTimeout):
			log.Printf("native_http: job %s did not stop within %s", t.jobID, e.stopTimeout)
		}
	}
	t.mu.Lock()
	if t.state != job.StatusCompleted && t.state != job.StatusFailed {
		t.state = state
	}
	t.speed = 0
	t.mu.Unlock()
}
