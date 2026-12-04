package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// HTTP-2: multi-connection downloads. A file whose server supports ranges and proves its identity (strong ETag or
// Last-Modified) is split into fixed, non-overlapping ranges, one connection each, written positionally into the
// same staging file. Every range's progress is a row in http_checkpoint_segments, recorded only for bytes that were
// flushed first. Each range resumes on its own with If-Range; any sign that the server no longer serves the same file
// restarts the whole download, and a server that ignores ranges sends the download back to one connection.

const (
	defaultMinSplit = 20 << 20 // like aria2's min-split-size default
	minSplitFloor   = 1 << 20
	maxConnections  = 16
)

// errRangesIgnored means the server answered a range request with the whole file: ranges cannot be used.
var errRangesIgnored = errors.New("the server ignored a range request")

// segment is one fixed byte range [start, end] (inclusive) and its write head.
type segment struct {
	index int
	start int64
	end   int64
	cur   atomic.Int64 // next byte to write; bytes [start, cur) are written (not necessarily flushed)
}

func (s *segment) done() bool { return s.cur.Load() > s.end }

// connectionsFor is the number of connections one download may use: min(split, connections per server), 1..16.
func connectionsFor(p *networkpolicy.DirectConnectionPolicy) (int, int64) {
	if p == nil {
		return 1, defaultMinSplit
	}
	n := p.Split
	if p.MaxConnectionsPerServer > 0 && p.MaxConnectionsPerServer < n {
		n = p.MaxConnectionsPerServer
	}
	if n < 1 {
		n = 1
	}
	if n > maxConnections {
		n = maxConnections
	}
	minSplit := p.MinSplitSizeBytes
	if minSplit <= 0 {
		minSplit = defaultMinSplit
	}
	if minSplit < minSplitFloor {
		minSplit = minSplitFloor
	}
	return n, minSplit
}

// planSegments splits total bytes into at most n ranges of at least minSplit bytes. Fewer than two ranges means
// "use one connection".
func planSegments(total int64, n int, minSplit int64) []*segment {
	if total <= 0 || n < 2 {
		return nil
	}
	if max := total / minSplit; int64(n) > max {
		n = int(max)
	}
	if n < 2 {
		return nil
	}
	size := total / int64(n)
	segs := make([]*segment, n)
	for i := range segs {
		s := &segment{index: i, start: int64(i) * size, end: int64(i+1)*size - 1}
		if i == n-1 {
			s.end = total - 1
		}
		s.cur.Store(s.start)
		segs[i] = s
	}
	return segs
}

// segmentsFromCheckpoint rebuilds the ranges of a multi-connection checkpoint. A range whose recorded write head lies
// beyond the staging file's size restarts at its own start (its bytes cannot be on disk).
func segmentsFromCheckpoint(rows []job.HTTPCheckpointSegment, total, fileSize int64) []*segment {
	if len(rows) < 2 {
		return nil
	}
	segs := make([]*segment, 0, len(rows))
	next := int64(0)
	for i, r := range rows {
		if r.SegmentIndex != i || r.StartOffset != next || r.EndOffset < r.StartOffset || r.CurrentOffset < r.StartOffset || r.CurrentOffset > r.EndOffset+1 {
			return nil // not a contiguous, non-overlapping cover of the file: do not trust it
		}
		s := &segment{index: i, start: r.StartOffset, end: r.EndOffset}
		cur := r.CurrentOffset
		if cur > fileSize {
			cur = r.StartOffset
		}
		s.cur.Store(cur)
		segs = append(segs, s)
		next = r.EndOffset + 1
	}
	if next != total {
		return nil
	}
	return segs
}

func doneBytes(segs []*segment) int64 {
	var n int64
	for _, s := range segs {
		n += s.cur.Load() - s.start
	}
	return n
}

func segmentRows(jobID string, segs []*segment, heads []int64, at time.Time) []job.HTTPCheckpointSegment {
	rows := make([]job.HTTPCheckpointSegment, len(segs))
	for i, s := range segs {
		rows[i] = job.HTTPCheckpointSegment{
			JobID: jobID, SegmentIndex: s.index, StartOffset: s.start, CurrentOffset: heads[i], EndOffset: s.end,
			VerifiedBytes: heads[i] - s.start, Completed: heads[i] > s.end, UpdatedAt: at,
		}
	}
	return rows
}

// saveSegments records the write heads durably: read the heads, flush the file, then save. Bytes written after the
// heads were read are not claimed, so the checkpoint never covers unflushed data.
func (e *Engine) saveSegments(cp *job.HTTPCheckpoint, segs []*segment, f *os.File) {
	heads := make([]int64, len(segs))
	var verified int64
	for i, s := range segs {
		heads[i] = s.cur.Load()
		verified += heads[i] - s.start
	}
	if err := f.Sync(); err != nil {
		log.Printf("native_http: job %s flush failed: %v", cp.JobID, err)
		return
	}
	cp.VerifiedBytes = verified
	cp.UpdatedAt = time.Now()
	if err := e.store.SaveHTTPCheckpoint(context.Background(), cp, segmentRows(cp.JobID, segs, heads, cp.UpdatedAt)); err != nil {
		log.Printf("native_http: job %s checkpoint not saved: %v", cp.JobID, err)
	}
}

// startSegments begins a fresh multi-connection download: the staging file is created at its full size, the ranges
// are recorded, and the open first response feeds range 0.
func (e *Engine) startSegments(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, segs []*segment, first io.ReadCloser) (bool, error) {
	f, err := os.OpenFile(cp.StagingPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return false, fileError("created", err)
	}
	if err := f.Truncate(cp.ContentLength); err != nil {
		_ = f.Close()
		return false, fileError("created", err)
	}
	e.saveSegments(cp, segs, f)
	log.Printf("native_http: job %s uses %d connections", t.jobID, len(segs))
	return e.runSegments(ctx, t, s, cp, segs, f, first)
}

// resumeSegments continues a multi-connection download from its checkpoint.
func (e *Engine) resumeSegments(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, segs []*segment) (bool, error) {
	f, err := os.OpenFile(cp.StagingPath, os.O_RDWR, 0o644)
	if err != nil {
		return false, fileError("opened", err)
	}
	if fi, err := f.Stat(); err == nil && fi.Size() != cp.ContentLength {
		if err := f.Truncate(cp.ContentLength); err != nil {
			_ = f.Close()
			return false, fileError("written", err)
		}
	}
	t.setIdentity(cp.ContentLength, trimPart(cp.StagingPath))
	t.resetDone(doneBytes(segs))
	return e.runSegments(ctx, t, s, cp, segs, f, nil)
}

// runSegments downloads every unfinished range concurrently and owns f (it is closed on every path). first, when
// non-nil, is the open response of the initial request (offset 0); it feeds range 0 so that request is not wasted.
func (e *Engine) runSegments(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, segs []*segment, f *os.File, first io.ReadCloser) (bool, error) {
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	startDone := doneBytes(segs)
	t.resetDone(startDone)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	saverDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(e.checkpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				close(saverDone)
				return
			case <-ticker.C:
				e.saveSegments(cp, segs, f)
			}
		}
	}()

	policy := t.runtime.Policy.RetryPolicy
	maxAttempts := policy.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = e.defaultMaxAttempts
	}
	wait := e.defaultRetryWait
	if policy.RetryWaitSeconds > 0 {
		wait = time.Duration(policy.RetryWaitSeconds) * time.Second
	}

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}
	for _, seg := range segs {
		if seg.done() {
			continue
		}
		var body io.ReadCloser
		if seg.index == 0 && first != nil && seg.cur.Load() == 0 {
			body = first
		}
		wg.Add(1)
		go func(seg *segment, body io.ReadCloser) {
			defer wg.Done()
			failures := 0
			for !seg.done() {
				before := seg.cur.Load()
				err := e.fetchRange(ctx, t, s, cp, seg, f, body, segs)
				body = nil // the initial response is used once
				if err == nil {
					continue
				}
				if ctx.Err() != nil {
					return
				}
				var te *transferError
				if errors.Is(err, errRestart) || errors.Is(err, errRangesIgnored) || (errors.As(err, &te) && !te.Retryable) {
					fail(err)
					return
				}
				if seg.cur.Load() > before {
					failures = 0
				}
				failures++
				if failures >= maxAttempts {
					fail(err)
					return
				}
				log.Printf("native_http: job %s range %d failed (%v); retrying in %s (%d/%d)", t.jobID, seg.index, err, wait, failures, maxAttempts)
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}(seg, body)
	}
	wg.Wait()
	cancel()
	<-saverDone
	e.saveSegments(cp, segs, f)

	progressed := doneBytes(segs) > startDone
	errMu.Lock()
	err := firstErr
	errMu.Unlock()
	if err == nil && ctx.Err() != nil {
		// cancelled from outside (pause, cancel, shutdown) or every range finished: tell them apart
		for _, seg := range segs {
			if !seg.done() {
				return progressed, context.Canceled
			}
		}
	}
	if err != nil {
		if errors.Is(err, errRangesIgnored) {
			// Fall back to one connection: forget the ranges (their bytes cannot be trusted as one stream position).
			log.Printf("native_http: job %s: the server ignores range requests; continuing with one connection", t.jobID)
			t.rangesIgnored.Store(true)
			cp.RangeSupported = false
			e.resetCheckpoint(context.Background(), cp)
			return progressed, errRestart
		}
		if errors.Is(err, errRestart) {
			e.resetCheckpoint(context.Background(), cp)
		}
		return progressed, err
	}
	closed = true
	if err := f.Close(); err != nil {
		return progressed, fileError("saved", err)
	}
	cp.VerifiedBytes = cp.ContentLength
	e.saveCheckpoint(context.Background(), cp)
	return progressed, e.finish(t, cp)
}

// fetchRange downloads the rest of seg (from body when given, else with a Range request).
func (e *Engine) fetchRange(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, seg *segment, f *os.File, body io.ReadCloser, segs []*segment) error {
	if body == nil {
		cur := seg.cur.Load()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.source, nil)
		if err != nil {
			return permanent("The download address is invalid.", err)
		}
		for name, values := range s.headers {
			req.Header[name] = values
		}
		if s.userAgent != "" {
			req.Header.Set("User-Agent", s.userAgent)
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", cur, seg.end))
		req.Header.Set("If-Range", validatorFor(cp))
		resp, err := s.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return networkError(err)
		}
		switch resp.StatusCode {
		case http.StatusPartialContent:
			start, size, ok := parseContentRange(resp.Header.Get("Content-Range"))
			etag := resp.Header.Get("ETag")
			if !ok || start != cur || size != cp.ContentLength || (etag != "" && cp.ETag != "" && etag != cp.ETag) {
				resp.Body.Close()
				return errRestart
			}
		case http.StatusOK:
			resp.Body.Close()
			// With If-Range, a 200 means the file changed or the server ignores ranges. A changed ETag or
			// Last-Modified proves the former.
			if et := resp.Header.Get("ETag"); et != "" && cp.ETag != "" && et != cp.ETag {
				return errRestart
			}
			if lm := resp.Header.Get("Last-Modified"); lm != "" && cp.LastModified != "" && lm != cp.LastModified {
				return errRestart
			}
			return errRangesIgnored
		case http.StatusRequestedRangeNotSatisfiable:
			resp.Body.Close()
			return errRestart
		default:
			resp.Body.Close()
			return httpStatusError(resp.StatusCode)
		}
		body = resp.Body
	}
	defer body.Close()

	var stalled atomic.Bool
	watchdog := time.AfterFunc(s.stallTimeout, func() {
		stalled.Store(true)
		_ = body.Close()
	})
	defer watchdog.Stop()

	buf := make([]byte, readBuffer)
	for !seg.done() {
		remaining := seg.end + 1 - seg.cur.Load()
		n := e.global.chunk(t.limit.chunk(len(buf)))
		if int64(n) > remaining {
			n = int(remaining)
		}
		if err := t.limit.wait(ctx, n); err != nil {
			return err
		}
		if err := e.global.wait(ctx, n); err != nil {
			return err
		}
		k, rerr := body.Read(buf[:n])
		watchdog.Reset(s.stallTimeout)
		if k > 0 {
			pos := seg.cur.Load()
			if _, werr := f.WriteAt(buf[:k], pos); werr != nil {
				return fileError("written", werr)
			}
			seg.cur.Store(pos + int64(k))
			t.advanceDone(doneBytes(segs))
		}
		if rerr == io.EOF {
			if seg.done() {
				return nil
			}
			return retryable("The connection closed before the range finished.", nil)
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if stalled.Load() {
				return retryable("The connection stalled (no data received).", rerr)
			}
			return networkError(rerr)
		}
	}
	return nil
}
