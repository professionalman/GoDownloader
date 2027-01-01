package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/osfile"
)

// Multi-connection downloads. A file whose server supports ranges and proves its identity (strong ETag or
// Last-Modified) is fetched by several connections, each writing its own ranges positionally into the same staging
// file. Which connection fetches what is decided by the range plan (plan.go). The plan is saved in
// http_checkpoint_segments, only ever for bytes that were flushed first. Every range is requested with If-Range; a
// sign that the server no longer serves the same file restarts the whole download, and a server that ignores ranges
// sends the download back to one connection.
//
// Extra connections are a bonus, never a condition: as long as one connection receives data, a refused or broken one
// only waits and tries again later. When the last one fails, the run ends and the retry rules of the whole download
// decide (Engine.run).

const (
	defaultMinSplit = 20 << 20 // like aria2's min-split-size default
	minSplitFloor   = 1 << 20
	maxConnections  = 16

	// refusalWaitMax is the longest pause of an extra connection the server keeps refusing.
	refusalWaitMax = 10 * time.Minute
	// reconnectWait is the pause of a connection that worked before. Servers with a limit may still count the request
	// it has just finished.
	reconnectWait = time.Second
	// idlePoll is how often a connection without work looks for some.
	idlePoll = 250 * time.Millisecond
	// limitedFor is how long after a wait for a speed limit that limit counts as what holds the download back.
	limitedFor = 2 * time.Second
)

// errRangesIgnored means the server answered a range request with the whole file: ranges cannot be used.
var errRangesIgnored = errors.New("the server ignored a range request")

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

// planSegments divides total bytes into the ranges that are requested right at the start: at most n, each of at least
// minSplit bytes. Connections beyond that join when the first ones turn out to need long (rangePlan.propose), so a
// small file from a slow server is fast as well and one from a fast server costs a single request.
func planSegments(total int64, n int, minSplit int64) []*segment {
	n = int(max(1, min(int64(n), total/minSplit)))
	size := total / int64(n)
	segs := make([]*segment, n)
	for i := range segs {
		start, end := int64(i)*size, int64(i+1)*size-1
		if i == n-1 {
			end = total - 1
		}
		segs[i] = newSegment(start, start, end)
	}
	return segs
}

// segmentsFromCheckpoint rebuilds the ranges of a checkpoint. A range whose recorded write head lies beyond the
// staging file's size restarts at its own start (its bytes cannot be on disk).
func segmentsFromCheckpoint(rows []job.HTTPCheckpointSegment, total, fileSize int64) []*segment {
	segs := make([]*segment, 0, len(rows))
	next := int64(0)
	for i, r := range rows {
		if r.SegmentIndex != i || r.StartOffset != next || r.EndOffset < r.StartOffset || r.CurrentOffset < r.StartOffset || r.CurrentOffset > r.EndOffset+1 {
			return nil // not a contiguous, non-overlapping cover of the file: do not trust it
		}
		cur := r.CurrentOffset
		if cur > fileSize {
			cur = r.StartOffset
		}
		segs = append(segs, newSegment(r.StartOffset, cur, r.EndOffset))
		next = r.EndOffset + 1
	}
	if len(segs) == 0 || next != total {
		return nil
	}
	return segs
}

// startSegments begins a fresh download with up to n connections. first is the open response of the initial request,
// which carries the whole file: the first connection reads on from it.
func (e *Engine) startSegments(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, segs []*segment, n int, first io.ReadCloser) (bool, error) {
	if err := e.ensureSpace(t.dir, cp.ContentLength); err != nil {
		return false, err
	}
	f, err := os.OpenFile(cp.StagingPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return false, fileError("created", err)
	}
	return e.runSegments(ctx, t, s, cp, f, segs, n, first)
}

// resumeSegments continues a download from its checkpoint with up to n connections.
func (e *Engine) resumeSegments(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, segs []*segment, n int) (bool, error) {
	done := newRangePlan(segs, cp.ContentLength).done()
	t.setIdentity(cp.ContentLength, trimPart(cp.StagingPath))
	t.resetDone(done)
	if err := e.ensureSpace(t.dir, cp.ContentLength-done-unwrittenAllocation(cp.StagingPath, done)); err != nil {
		return false, err
	}
	f, err := os.OpenFile(cp.StagingPath, os.O_RDWR, 0o644)
	if err != nil {
		return false, fileError("opened", err)
	}
	return e.runSegments(ctx, t, s, cp, f, segs, n, nil)
}

// segmentRun is one run of a multi-connection download.
type segmentRun struct {
	e      *Engine
	t      *transfer
	s      *requestSettings
	cp     *job.HTTPCheckpoint // changed only by save
	f      *os.File
	plan   *rangePlan
	host   string
	cancel context.CancelFunc

	limitedAt atomic.Int64 // when a speed limit last held a connection back (Unix nanoseconds)

	mu     sync.Mutex
	remote job.HTTPCheckpoint // address the ranges are requested from, and the file as that server describes it
	open   int                // connections in use
	good   int                // connections whose latest request the server answered with data
	ranges bool               // the server has answered a range request with that range
	single bool               // the server ignores ranges: only the connection that reads the whole file goes on
	err    error              // why the run ended before the file was complete
}

// runSegments downloads everything the plan is missing with up to n connections and owns f (it is closed on every
// path). first, when non-nil, is the open response of the initial request; it carries the whole file.
func (e *Engine) runSegments(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, f *os.File, segs []*segment, n int, first io.ReadCloser) (bool, error) {
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &segmentRun{
		e: e, t: t, s: s, cp: cp, f: f, cancel: cancel,
		plan:   newRangePlan(segs, cp.ContentLength),
		host:   hostname(cp.EffectiveURL),
		remote: *cp,
	}
	before := r.plan.done()
	t.resetDone(before)
	// First the plan, then the full size: a checkpoint that claims more than was written is recognised by a file that is
	// too short (segmentsFromCheckpoint).
	notSaved := r.save()
	if fi, err := f.Stat(); err != nil || fi.Size() != cp.ContentLength {
		if notSaved != nil {
			if old, _, err := e.store.GetHTTPCheckpoint(ctx, t.jobID); err != nil || (old != nil && old.VerifiedBytes > before) {
				return false, retryable("The progress of the download could not be saved.", notSaved)
			}
		}
		// Without this, the first write near the end of the file makes Windows fill everything before it with zeros.
		if err := osfile.MarkSparse(f); err != nil {
			log.Printf("native_http: job %s: the staging file is not sparse: %v", t.jobID, err)
			if first != nil {
				n = 1 // one connection writes the file from start to end
			}
		}
		if err := f.Truncate(cp.ContentLength); err != nil {
			return false, fileError("written", err)
		}
	}
	log.Printf("native_http: job %s uses up to %d connections", t.jobID, n)

	saverDone := make(chan struct{})
	go func() {
		defer close(saverDone)
		ticker := time.NewTicker(e.checkpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.save()
			}
		}
	}()

	var firstSeg *segment
	if first != nil {
		firstSeg = r.plan.accept(0, byteRange{segs[0].start, segs[0].end}, 0, time.Now())
		e.conns.acquire(r.host, true)
		r.open, r.good = 1, 1
	}
	var wg sync.WaitGroup
	for id := range n {
		w := &worker{r: r, id: id}
		if id == 0 && first != nil {
			w.standing = true
			wg.Go(func() { w.run(ctx, first, firstSeg) })
		} else {
			wg.Go(func() { w.run(ctx, nil, nil) })
		}
	}
	wg.Wait()
	cancel()
	<-saverDone

	progressed := r.plan.done() > before
	if !r.plan.complete() {
		r.save()
		r.mu.Lock()
		err := r.err
		r.mu.Unlock()
		switch {
		case err == nil: // stopped from outside: pause, cancel or shutdown
			return progressed, context.Canceled
		case t.keepPart && (errors.Is(err, errRangesIgnored) || errors.Is(err, errRestart)):
			return progressed, e.restart(context.Background(), t, cp)
		case errors.Is(err, errRangesIgnored):
			// Forget the ranges: their bytes cannot be trusted as one stream position.
			log.Printf("native_http: job %s: the server ignores range requests; continuing with one connection", t.jobID)
			t.rangesIgnored.Store(true)
			e.resetCheckpoint(context.Background(), cp)
			return progressed, errRestart
		case errors.Is(err, errRestart):
			e.resetCheckpoint(context.Background(), cp)
		}
		return progressed, err
	}
	if err := f.Sync(); err != nil {
		return progressed, fileError("saved", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return progressed, fileError("saved", err)
	}
	cp.VerifiedBytes = cp.ContentLength
	e.saveCheckpoint(context.Background(), cp)
	return progressed, e.finish(t, cp)
}

// save records the plan durably: read it, flush the file, then store it. Bytes written after the plan was read are not
// claimed, so the checkpoint never covers unflushed data.
func (r *segmentRun) save() error {
	r.mu.Lock()
	waiting := r.t.keepPart && !r.ranges
	r.mu.Unlock()
	if waiting {
		return nil // the server of a new link has not continued yet (see sameFile)
	}
	now := time.Now()
	rows, written := r.plan.checkpoint(r.cp.JobID, now)
	if err := r.f.Sync(); err != nil {
		log.Printf("native_http: job %s flush failed: %v", r.cp.JobID, err)
		return err
	}
	r.mu.Lock()
	r.cp.EffectiveURL, r.cp.LastModified = r.remote.EffectiveURL, r.remote.LastModified
	if r.single {
		r.cp.RangeSupported = false
	}
	r.mu.Unlock()
	r.cp.VerifiedBytes = written
	r.cp.UpdatedAt = now
	err := r.e.store.SaveHTTPCheckpoint(context.Background(), r.cp, rows)
	if err != nil {
		log.Printf("native_http: job %s checkpoint not saved: %v", r.cp.JobID, err)
	}
	return err
}

// stop ends the run early; the first reason counts.
func (r *segmentRun) stop(err error) {
	r.mu.Lock()
	if r.err == nil {
		r.err = err
	}
	r.mu.Unlock()
	r.cancel()
}

// connect reserves a network connection for worker id. After a resume the first worker goes alone until the server has
// answered it: a link that expired or a file that changed shows with one request instead of one per connection.
func (r *segmentRun) connect(id int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id != 0 && r.good == 0 {
		return false
	}
	// Every download may use one connection, whatever the others are doing.
	if !r.e.conns.acquire(r.host, r.open == 0) {
		return false
	}
	r.open++
	return true
}

func (r *segmentRun) hangUp() {
	r.mu.Lock()
	r.open--
	r.mu.Unlock()
	r.e.conns.release(r.host)
}

// limited reports whether a speed limit, and not the server, currently decides how fast the download is. More
// connections would not help then.
func (r *segmentRun) limited() bool {
	return time.Since(time.Unix(0, r.limitedAt.Load())) < limitedFor
}

// worker is one connection of a run: it asks for a range, receives it and asks for the next.
type worker struct {
	r        *segmentRun
	id       int
	rate     float64 // speed reached with the previous range (0 = not known)
	standing bool    // counted in r.good
	worked   bool    // received data since it was last refused
	refusals int     // in a row
}

// run works until the file is complete or the connection is not needed any more. body and seg, when given, are the
// response it starts with.
func (w *worker) run(ctx context.Context, body io.ReadCloser, seg *segment) {
	r := w.r
	bodyEnd := r.cp.ContentLength - 1
	for body != nil || ctx.Err() == nil { // a response it was given is always handed back (hangUp)
		began := time.Now()
		if body == nil {
			want, ok := w.nextRange(ctx)
			if !ok {
				return
			}
			began = time.Now()
			var err error
			body, bodyEnd, err = r.request(ctx, want)
			if err != nil {
				r.plan.withdraw(want)
				r.hangUp()
				if ctx.Err() != nil || !w.standBack(ctx, err, w.away(err)) {
					return
				}
				continue
			}
			if !w.standing {
				w.standing = true
				r.mu.Lock()
				r.good++
				r.mu.Unlock()
				r.plan.notify() // the server serves this file: the other connections may start
			}
			if seg = r.plan.accept(w.id, want, w.rate, time.Now()); seg == nil {
				// Another connection got to this range while the request was on its way.
				_ = body.Close()
				body = nil
				r.hangUp()
				if !sleep(ctx, idlePoll) {
					return
				}
				continue
			}
		}
		got, err := r.receive(ctx, w.id, body, bodyEnd, seg)
		body = nil
		r.hangUp()
		if elapsed := time.Since(began); got >= readBuffer || elapsed >= speedWindow/2 {
			w.rate = float64(got) / max(elapsed, time.Millisecond).Seconds()
		}
		if got > 0 {
			w.worked, w.refusals = true, 0
		}
		if err == nil || ctx.Err() != nil {
			continue
		}
		var wait time.Duration
		if got > 0 {
			err, wait = brokenConnection{err}, r.t.reconnectAfter(got)
		} else {
			wait = w.away(err)
		}
		if !w.standBack(ctx, err, wait) {
			return
		}
	}
}

// nextRange waits until there is a range worth requesting and a connection to use for it. It returns false when the
// worker is not needed any more.
func (w *worker) nextRange(ctx context.Context) (byteRange, bool) {
	r := w.r
	for {
		freed := r.plan.freed()
		r.mu.Lock()
		single := r.single
		r.mu.Unlock()
		if single && w.id != 0 {
			return byteRange{}, false
		}
		if r.connect(w.id) {
			if want, ok := r.plan.propose(w.rate, !r.limited(), time.Now()); ok {
				return want, true
			}
			r.hangUp()
		}
		timer := time.NewTimer(idlePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return byteRange{}, false
		case <-freed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// away is how long to stay away after the server refused the worker with err.
func (w *worker) away(err error) time.Duration {
	var te *transferError
	asked := time.Duration(0)
	if errors.As(err, &te) {
		asked = te.RetryAfter
	}
	if w.worked {
		w.worked = false
		return max(reconnectWait, asked)
	}
	w.refusals++
	return max(asked, min(w.r.e.refusalWait<<min(w.refusals-1, 10), refusalWaitMax))
}

// standBack handles a refused request or a broken connection. While another connection is in good standing, this one
// waits and may try again (true). When it was the last one, or the problem is not the connection, the run ends (false).
func (w *worker) standBack(ctx context.Context, err error, wait time.Duration) bool {
	r := w.r
	var te *transferError
	if !errors.As(err, &te) || te.Local {
		r.stop(err) // the file changed, ranges are unusable, or the disk refused the data
		return false
	}
	r.mu.Lock()
	if w.standing {
		w.standing = false
		r.good--
	}
	last := r.good == 0
	r.mu.Unlock()
	if last {
		r.stop(err)
		return false
	}
	log.Printf("native_http: job %s connection %d: %v; the others continue, next try in %s", r.t.jobID, w.id+1, err, wait)
	return sleep(ctx, wait)
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// request asks the server for want and returns the response body and the last offset it carries.
func (r *segmentRun) request(ctx context.Context, want byteRange) (io.ReadCloser, int64, error) {
	r.mu.Lock()
	cp := r.remote
	r.mu.Unlock()
	resp, err := r.s.doGet(ctx, r.t.source, r.t.rangeAddress(&cp), fmt.Sprintf("bytes=%d-%d", want.from, want.to), validatorFor(&cp))
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, networkError(err)
	}
	var problem error
	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, end, size, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if ok && start == want.from && (size == cp.ContentLength || size == unknownLength) && !otherVersionPart(&cp, resp) {
			r.mu.Lock()
			r.ranges = true
			follow(&r.remote, resp) // an expired address was replaced through the original link
			r.mu.Unlock()
			return resp.Body, end, nil
		}
		problem = errRestart
	case http.StatusRequestedRangeNotSatisfiable:
		problem = errRestart
	case http.StatusOK:
		// With If-Range, the whole file means that it changed or that the server ignores ranges.
		contentType, err := contentTypeOf(resp, r.s.stallTimeout)
		switch {
		case err != nil:
			problem = err
		case unexpectedPage(contentType, resp.Header, r.t.source, trimPart(cp.StagingPath)):
			problem = pageError(r.t.source)
		case otherVersion(&cp, resp.Header):
			problem = errRestart
		default:
			problem = errRangesIgnored
		}
	default:
		problem = httpStatusError(resp.StatusCode, resp.Header)
	}
	resp.Body.Close()

	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case errors.Is(problem, errRestart) && r.good > 0:
		// Mirrors and the servers behind one address can disagree about a file without it having changed. What the other
		// connections receive is still good; if the file did change, the last one finds out.
		problem = retryable("The server answered a further request with a different version of the file.", nil)
	case errors.Is(problem, errRangesIgnored) && r.ranges:
		problem = retryable("The server did not honour a range request.", nil)
	case errors.Is(problem, errRangesIgnored) && r.good > 0:
		// The first connection still reads the whole file: it simply goes on alone.
		r.single = true
		r.t.rangesIgnored.Store(true)
		problem = retryable("The server ignores range requests.", nil)
	}
	return nil, 0, problem
}

// receive writes the response to seg and, while the response covers them, to the untouched segments after it.
func (r *segmentRun) receive(ctx context.Context, id int, body io.ReadCloser, bodyEnd int64, seg *segment) (got int64, err error) {
	defer func() {
		_ = body.Close()
		r.plan.release(id, seg)
	}()
	// The first response was requested before this run began, so the end of the run would not interrupt it.
	stop := context.AfterFunc(ctx, func() { _ = body.Close() })
	defer stop()
	var stalled atomic.Bool
	// The watchdog runs only while the connection is being read: waiting for the speed limit or for the disk is not
	// the server's fault.
	watchdog := time.AfterFunc(r.s.stallTimeout, func() {
		stalled.Store(true)
		_ = body.Close()
	})
	watchdog.Stop()
	defer watchdog.Stop()

	buf := make([]byte, readBuffer)
	at, _ := r.plan.room(id, seg) // offset of the next byte in body
	for {
		_, left := r.plan.room(id, seg)
		if left == 0 {
			next := r.plan.follow(id, seg, at, bodyEnd, time.Now())
			if next == nil {
				return got, nil
			}
			seg = next
			continue
		}
		if at > bodyEnd {
			return got, nil // the server announced less than it was asked for: the rest is requested next
		}
		n := int(min(int64(r.e.global.chunk(r.t.limit.chunk(len(buf)))), left, bodyEnd+1-at))
		waited, err := r.e.pace(ctx, r.t, n)
		if err != nil {
			return got, err
		}
		if waited {
			r.limitedAt.Store(time.Now().UnixNano())
		}
		watchdog.Reset(r.s.stallTimeout)
		k, rerr := body.Read(buf[:n])
		watchdog.Stop()
		if k > 0 {
			pos, still := r.plan.room(id, seg)
			if w := min(int64(k), still); w > 0 {
				if _, err := r.f.WriteAt(buf[:w], pos); err != nil {
					return got, fileError("written", err)
				}
				done := r.plan.commit(id, seg, w, time.Now())
				got += w
				r.t.advanceDone(done)
				if done == r.cp.ContentLength {
					r.cancel() // complete: end waiting and stuck connections
					return got, nil
				}
			}
			at += int64(k)
		}
		switch {
		case rerr == nil:
		case at > bodyEnd: // everything the server announced arrived
		case ctx.Err() != nil:
			return got, ctx.Err()
		case stalled.Load():
			return got, connectivity("The connection stalled (no data received).", rerr)
		case rerr == io.EOF:
			return got, retryable("The connection closed before the range finished.", nil)
		default:
			return got, networkError(rerr)
		}
	}
}

// pace waits until t may receive n more bytes. limited reports whether a speed limit made it wait.
func (e *Engine) pace(ctx context.Context, t *transfer, n int) (limited bool, err error) {
	own, err := t.limit.wait(ctx, n)
	if err != nil {
		return own, err
	}
	all, err := e.global.wait(ctx, n)
	return own || all, err
}

func hostname(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
