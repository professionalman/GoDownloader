package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

const (
	unknownLength = -1
	readBuffer    = 256 << 10
	maxRestarts   = 3
)

// transfer is the in-memory state of one Job's download.
type transfer struct {
	jobID   string
	source  string
	dir     string
	runtime *networkpolicy.RuntimePolicy
	limit   *limiter

	mu         sync.Mutex
	state      job.JobStatus
	errMsg     string
	total      int64
	done       int64
	speed      int64
	fileName   string
	outputPath string
	cancel     context.CancelFunc
	finished   chan struct{}

	sampleAt    time.Time
	sampleBytes int64

	// rangesIgnored is set when the server advertised ranges but answered a range request with the whole file:
	// this transfer then uses one connection only.
	rangesIgnored atomic.Bool
}

func newTransfer(j *job.Job, dir string) *transfer {
	runtime := j.RuntimeNetworkPolicy()
	if runtime == nil {
		runtime = &networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy}
	}
	return &transfer{
		jobID:   j.ID,
		source:  j.Source,
		dir:     dir,
		runtime: runtime,
		limit:   newLimiter(runtime.Policy.DownloadLimitBytesPerSecond),
		state:   job.StatusQueued,
		total:   unknownLength,
	}
}

func (t *transfer) running() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished == nil {
		return false
	}
	select {
	case <-t.finished:
		return false
	default:
		return true
	}
}

func (t *transfer) status() *job.EngineStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := &job.EngineStatus{
		Status:              t.state,
		CompletedBytes:      t.done,
		SpeedBytesPerSecond: t.speed,
		Error:               t.errMsg,
		FileName:            t.fileName,
	}
	if t.total >= 0 {
		st.TotalBytes = t.total
		if t.total > 0 {
			st.Progress = float64(t.done) / float64(t.total) * 100
		} else if t.state == job.StatusCompleted {
			st.Progress = 100
		}
		if t.speed > 0 && t.total > t.done {
			st.ETASeconds = (t.total - t.done) / t.speed
		}
	}
	if t.state == job.StatusCompleted {
		st.OutputPath = t.outputPath
		st.Progress = 100
		st.SpeedBytesPerSecond = 0
	}
	return st
}

func (t *transfer) setIdentity(total int64, name string) {
	t.mu.Lock()
	t.total = total
	t.fileName = name
	t.mu.Unlock()
}

// resetDone sets progress (start of an attempt, possibly lower than before) and restarts the speed sample.
func (t *transfer) resetDone(n int64) {
	t.mu.Lock()
	t.done = n
	t.sampleAt, t.sampleBytes = time.Now(), n
	t.mu.Unlock()
}

// advanceDone records progress reported concurrently by several connections; it never moves backwards.
func (t *transfer) advanceDone(n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n >= t.done {
		t.setDoneLocked(n, time.Now())
	}
}

func trimPart(stagingPath string) string {
	return strings.TrimSuffix(filepath.Base(stagingPath), partSuffix)
}

// setDone records progress and keeps a ~1 s speed sample.
func (t *transfer) setDone(n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setDoneLocked(n, time.Now())
}

func (t *transfer) setDoneLocked(n int64, now time.Time) {
	if t.sampleAt.IsZero() || n < t.sampleBytes {
		t.sampleAt, t.sampleBytes = now, n
	}
	if dt := now.Sub(t.sampleAt); dt >= 500*time.Millisecond {
		inst := int64(float64(n-t.sampleBytes) / dt.Seconds())
		if t.speed == 0 {
			t.speed = inst
		} else {
			t.speed = (t.speed*2 + inst) / 3
		}
		t.sampleAt, t.sampleBytes = now, n
	}
	t.done = n
}

func (t *transfer) fail(err error) {
	msg := err.Error()
	var te *transferError
	if errors.As(err, &te) {
		msg = te.Msg
	}
	t.mu.Lock()
	t.state = job.StatusFailed
	t.errMsg = msg
	t.speed = 0
	t.mu.Unlock()
	log.Printf("native_http: job %s failed: %v", t.jobID, err)
}

func (t *transfer) complete(outputPath string, size int64) {
	t.mu.Lock()
	t.state = job.StatusCompleted
	t.outputPath = outputPath
	t.fileName = filepath.Base(outputPath)
	t.done = size
	t.total = size
	t.speed = 0
	t.errMsg = ""
	t.mu.Unlock()
	log.Printf("native_http: job %s completed (%d bytes)", t.jobID, size)
}

// run drives attempts until the transfer completes, fails for good, or ctx ends (pause, cancel, shutdown).
func (e *Engine) run(ctx context.Context, t *transfer) {
	settings, err := newRequestSettings(t.runtime)
	if err != nil {
		t.fail(permanent("The download's network settings are invalid.", err))
		return
	}
	// Each transfer has its own client: release its kept-alive connections when the transfer ends (completed,
	// failed, paused, cancelled) instead of leaving sockets open until the idle timeout.
	defer settings.client.CloseIdleConnections()
	policy := t.runtime.Policy.RetryPolicy
	maxAttempts := policy.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = e.defaultMaxAttempts
	}
	wait := e.defaultRetryWait
	if policy.RetryWaitSeconds > 0 {
		wait = time.Duration(policy.RetryWaitSeconds) * time.Second
	}

	failures, restarts := 0, 0
	for {
		progressed, err := e.attempt(ctx, t, settings)
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRestart) {
			restarts++
			if restarts > maxRestarts {
				t.fail(permanent("The server keeps changing the file, so the download cannot continue.", nil))
				return
			}
			log.Printf("native_http: job %s restarts from the beginning (the server no longer serves the same file)", t.jobID)
			continue
		}
		var te *transferError
		if errors.As(err, &te) && !te.Retryable {
			t.fail(err)
			return
		}
		if progressed {
			failures = 0 // a failure after progress is a fresh problem, not a repeat
		}
		failures++
		if failures >= maxAttempts {
			t.fail(err)
			return
		}
		log.Printf("native_http: job %s attempt failed (%v); retrying in %s (%d/%d)", t.jobID, err, wait, failures, maxAttempts)
		t.mu.Lock()
		t.speed = 0
		t.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// attempt makes one HTTP request and writes what it receives. It reports whether any new byte was written.
func (e *Engine) attempt(ctx context.Context, t *transfer, s *requestSettings) (progressed bool, err error) {
	cp, rows, cpErr := e.store.GetHTTPCheckpoint(ctx, t.jobID)
	if cpErr != nil {
		log.Printf("native_http: job %s checkpoint unreadable, starting from the beginning: %v", t.jobID, cpErr)
		cp = nil
	}
	if cp != nil && (cp.StagingPath == "" || !insideDir(cp.StagingPath, t.dir)) {
		cp = nil // a checkpoint is only trusted for a staging file inside this Job's own directory
	}

	var offset int64
	if cp != nil {
		if fi, statErr := os.Stat(cp.StagingPath); statErr == nil {
			if cp.ContentLength >= 0 && cp.VerifiedBytes >= cp.ContentLength && fi.Size() >= cp.ContentLength && cp.ContentLength > 0 {
				// Crash or stop between the final flush and the rename: the file is already complete.
				return false, e.finish(t, cp)
			}
			multi := len(rows) > 1
			if multi && cp.RangeSupported && validatorFor(cp) != "" && cp.ContentLength > 0 {
				if segs := segmentsFromCheckpoint(rows, cp.ContentLength, fi.Size()); segs != nil {
					return e.resumeSegments(ctx, t, s, cp, segs)
				}
			}
			// A multi-range checkpoint's verified bytes are spread over the file, never a prefix: resuming one
			// stream from them would claim unwritten bytes. Only a single-range checkpoint resumes as one stream.
			if !multi && cp.RangeSupported && validatorFor(cp) != "" {
				offset = min(cp.VerifiedBytes, fi.Size())
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.source, nil)
	if err != nil {
		return false, permanent("The download address is invalid.", err)
	}
	for name, values := range s.headers {
		req.Header[name] = values
	}
	if s.userAgent != "" {
		req.Header.Set("User-Agent", s.userAgent)
	}
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		req.Header.Set("If-Range", validatorFor(cp))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, networkError(err)
	}
	defer resp.Body.Close()

	total := int64(unknownLength)
	resuming := false
	switch {
	case offset > 0 && resp.StatusCode == http.StatusPartialContent:
		start, size, ok := parseContentRange(resp.Header.Get("Content-Range"))
		etag := resp.Header.Get("ETag")
		if !ok || start != offset || (cp.ContentLength >= 0 && size != cp.ContentLength) || (etag != "" && cp.ETag != "" && etag != cp.ETag) {
			e.resetCheckpoint(ctx, cp)
			return false, errRestart
		}
		total, resuming = cp.ContentLength, true
	case offset > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		e.resetCheckpoint(ctx, cp)
		return false, errRestart
	case resp.StatusCode == http.StatusOK:
		// Fresh download, or a resume the server answered with the whole (possibly changed) file: start over.
		offset = 0
		total = resp.ContentLength
		if total < 0 {
			total = unknownLength
		}
	case offset == 0 && resp.StatusCode == http.StatusPartialContent:
		start, size, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != 0 {
			return false, permanent("The server sent an unexpected partial response.", nil)
		}
		total = size
	default:
		return false, httpStatusError(resp.StatusCode)
	}

	if !resuming {
		name := fileNameFor(resp.Header.Get("Content-Disposition"), resp.Request.URL)
		staging := filepath.Join(t.dir, name+partSuffix)
		if cp != nil && cp.StagingPath != staging {
			_ = os.Remove(cp.StagingPath) // the earlier staging file belongs to this Job and is now stale
		}
		cp = &job.HTTPCheckpoint{
			JobID:             t.jobID,
			CheckpointVersion: 1,
			EffectiveURL:      resp.Request.URL.String(),
			ETag:              resp.Header.Get("ETag"),
			LastModified:      resp.Header.Get("Last-Modified"),
			ContentLength:     total,
			RangeSupported:    strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes"),
			StagingPath:       staging,
		}
	}
	t.setIdentity(total, strings.TrimSuffix(filepath.Base(cp.StagingPath), partSuffix))

	// HTTP-2: a fresh download of a file that supports ranges and proves its identity may use several connections.
	if !resuming && resp.StatusCode == http.StatusOK && cp.RangeSupported && validatorFor(cp) != "" && total > 0 && !t.rangesIgnored.Load() {
		n, minSplit := connectionsFor(t.runtime.Policy.DirectConnections)
		if segs := planSegments(total, n, minSplit); segs != nil {
			return e.startSegments(ctx, t, s, cp, segs, resp.Body)
		}
	}

	f, err := os.OpenFile(cp.StagingPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return false, fileError("created", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	// Bytes beyond the checkpoint were never confirmed on disk; drop them so the file is exactly what is verified.
	if err := f.Truncate(offset); err != nil {
		return false, fileError("written", err)
	}
	cp.VerifiedBytes = offset
	e.saveCheckpoint(ctx, cp)
	t.setDone(offset)

	pos, saved, lastSave := offset, offset, time.Now()
	persist := func() {
		if pos == saved {
			return
		}
		if err := f.Sync(); err != nil {
			log.Printf("native_http: job %s flush failed: %v", t.jobID, err)
			return
		}
		cp.VerifiedBytes = pos
		e.saveCheckpoint(context.Background(), cp)
		saved, lastSave = pos, time.Now()
	}

	var stalled atomic.Bool
	watchdog := time.AfterFunc(s.stallTimeout, func() {
		stalled.Store(true)
		_ = resp.Body.Close()
	})
	defer watchdog.Stop()

	buf := make([]byte, readBuffer)
	for {
		n := e.global.chunk(t.limit.chunk(len(buf)))
		if err := t.limit.wait(ctx, n); err != nil {
			persist()
			return pos > offset, err
		}
		if err := e.global.wait(ctx, n); err != nil {
			persist()
			return pos > offset, err
		}
		k, rerr := resp.Body.Read(buf[:n])
		watchdog.Reset(s.stallTimeout)
		if k > 0 {
			if total >= 0 && pos+int64(k) > total {
				persist()
				e.resetCheckpoint(ctx, cp)
				return pos > offset, errRestart
			}
			if _, werr := f.WriteAt(buf[:k], pos); werr != nil {
				persist()
				return pos > offset, fileError("written", werr)
			}
			pos += int64(k)
			t.setDone(pos)
			if time.Since(lastSave) >= e.checkpointInterval || pos-saved >= e.checkpointBytes {
				persist()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			persist()
			if ctx.Err() != nil {
				return pos > offset, ctx.Err()
			}
			if stalled.Load() {
				return pos > offset, retryable("The connection stalled (no data received).", rerr)
			}
			return pos > offset, networkError(rerr)
		}
	}

	if total >= 0 && pos != total {
		persist()
		return pos > offset, retryable("The connection closed before the download finished.", nil)
	}
	if err := f.Sync(); err != nil {
		return pos > offset, fileError("saved", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return pos > offset, fileError("saved", err)
	}
	if cp.ContentLength < 0 {
		cp.ContentLength = pos
	}
	cp.VerifiedBytes = pos
	e.saveCheckpoint(context.Background(), cp)
	return pos > offset, e.finish(t, cp)
}

// finish renames the complete staging file to its final name inside the Job's directory.
func (e *Engine) finish(t *transfer, cp *job.HTTPCheckpoint) error {
	if fi, err := os.Stat(cp.StagingPath); err == nil && fi.Size() > cp.ContentLength {
		if err := os.Truncate(cp.StagingPath, cp.ContentLength); err != nil {
			return fileError("saved", err)
		}
	}
	final := strings.TrimSuffix(cp.StagingPath, partSuffix)
	if _, err := os.Stat(final); err == nil {
		_ = os.Remove(final) // inside the Job-owned work directory: a leftover of this Job's earlier attempt
	}
	if err := os.Rename(cp.StagingPath, final); err != nil {
		return fileError("renamed", err)
	}
	t.complete(final, cp.ContentLength)
	return nil
}

func (e *Engine) saveCheckpoint(ctx context.Context, cp *job.HTTPCheckpoint) {
	cp.UpdatedAt = time.Now()
	var segments []job.HTTPCheckpointSegment
	if cp.ContentLength > 0 {
		segments = []job.HTTPCheckpointSegment{{
			JobID: cp.JobID, SegmentIndex: 0, StartOffset: 0, CurrentOffset: cp.VerifiedBytes,
			EndOffset: cp.ContentLength - 1, VerifiedBytes: cp.VerifiedBytes,
			Completed: cp.VerifiedBytes >= cp.ContentLength, UpdatedAt: cp.UpdatedAt,
		}}
	}
	if err := e.store.SaveHTTPCheckpoint(ctx, cp, segments); err != nil {
		log.Printf("native_http: job %s checkpoint not saved: %v", cp.JobID, err)
	}
}

// resetCheckpoint forgets the verified bytes (the server no longer serves the same file).
func (e *Engine) resetCheckpoint(ctx context.Context, cp *job.HTTPCheckpoint) {
	if cp == nil {
		return
	}
	cp.VerifiedBytes = 0
	cp.ETag, cp.LastModified = "", ""
	cp.RangeSupported = false
	e.saveCheckpoint(ctx, cp)
}

// validatorFor returns the If-Range validator: a strong ETag, else Last-Modified, else "" (cannot resume safely).
func validatorFor(cp *job.HTTPCheckpoint) string {
	if cp == nil {
		return ""
	}
	if cp.ETag != "" && !strings.HasPrefix(cp.ETag, "W/") {
		return cp.ETag
	}
	return cp.LastModified
}

// parseContentRange parses "bytes <start>-<end>/<size>". size is unknownLength for "*".
func parseContentRange(v string) (start, size int64, ok bool) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "bytes ") {
		return 0, 0, false
	}
	rangePart, sizePart, found := strings.Cut(strings.TrimPrefix(v, "bytes "), "/")
	if !found {
		return 0, 0, false
	}
	startStr, endStr, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, 0, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	end, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, false
	}
	if strings.TrimSpace(sizePart) == "*" {
		return start, unknownLength, true
	}
	size, err := strconv.ParseInt(strings.TrimSpace(sizePart), 10, 64)
	if err != nil || size <= end {
		return 0, 0, false
	}
	return start, size, true
}

func insideDir(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}
