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
	"downloader/internal/osfile"
	"downloader/internal/sharelink"
)

const (
	unknownLength = -1
	readBuffer    = 256 << 10
	maxRestarts   = 3
	// maxAttemptShare is how much of the outage limit one attempt can use up: the PC may have slept during it.
	maxAttemptShare = 2 * time.Minute
	// Many servers end every connection after a while. One that brought this much is opened again after atOnce.
	worthwhile = 1 << 20
	atOnce     = 100 * time.Millisecond
	// maxRetryWait is the longest pause between two attempts of the same download.
	maxRetryWait = time.Minute
	// networkPoll is how often a download without any network looks whether there is one again.
	networkPoll = 2 * time.Second
	// silentAfter is how long the last measured speed is shown when no more data arrives.
	silentAfter = 3 * time.Second

	offlineNotice      = "No network connection. GoDownloader continues as soon as it is back."
	reconnectingNotice = "The connection was lost. GoDownloader reconnects automatically."
	retryingNotice     = " GoDownloader tries again automatically."
	keptNotice         = " The part already downloaded is kept."
)

// transfer is the in-memory state of one Job's download.
type transfer struct {
	jobID   string
	source  string
	given   string // name of the file when the server tells none, "" when the address decides
	dir     string
	runtime *networkpolicy.RuntimePolicy
	limit   *limiter

	mu         sync.Mutex
	state      job.JobStatus
	errMsg     string
	notice     string // why a running download is waiting ("" = it is not)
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
	// startedOver is set when the server answered an attempt to continue with the whole file.
	startedOver atomic.Bool

	// Used by the goroutine that runs the transfer only.
	received  bool // some data arrived, now or before the application was restarted
	viaSource bool // the next request goes to the original link
	keepPart  bool // a new link was given for what is here (see restart)
}

func newTransfer(j *job.Job, dir string) *transfer {
	runtime := j.RuntimeNetworkPolicy()
	if runtime == nil {
		runtime = &networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy}
	}
	t := &transfer{
		jobID:   j.ID,
		source:  sharelink.Address(j.Source),
		given:   j.NetworkPolicy.FileName,
		dir:     dir,
		runtime: runtime,
		limit:   newLimiter(runtime.Policy.DownloadLimitBytesPerSecond),
		state:   job.StatusQueued,
		total:   unknownLength,
		done:    j.CompletedBytes, // what is known until the first attempt has looked at the file
	}
	if j.TotalBytes > 0 {
		t.total = j.TotalBytes
	}
	return t
}

func (t *transfer) running() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runningLocked()
}

func (t *transfer) runningLocked() bool {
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
	speed := t.speed
	if time.Since(t.sampleAt) > silentAfter {
		speed = 0
	}
	st := &job.EngineStatus{
		Status:              t.state,
		CompletedBytes:      t.done,
		SpeedBytesPerSecond: speed,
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
		if speed > 0 && t.total > t.done {
			st.ETASeconds = (t.total - t.done) / speed
		}
	}
	if t.state == job.StatusDownloading {
		st.Notice = t.notice
	}
	if t.state == job.StatusCompleted {
		st.OutputPath = t.outputPath
		st.Progress = 100
		st.SpeedBytesPerSecond = 0
	}
	if (t.state == job.StatusCompleted || t.state == job.StatusFailed) && t.runningLocked() {
		// The outcome is reported only when the transfer has really ended, so that whoever sees it can start again.
		st.Status, st.Error, st.OutputPath = job.StatusDownloading, "", ""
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

// waiting shows why nothing is being received at the moment.
func (t *transfer) waiting(notice string) {
	t.mu.Lock()
	t.notice = notice
	t.speed = 0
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

// rangeAddress is where a range is requested from: the address that sent the file, or "" for the original link.
func (t *transfer) rangeAddress(cp *job.HTTPCheckpoint) string {
	if t.viaSource {
		return ""
	}
	return cp.EffectiveURL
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
	if n > t.done {
		t.notice = "" // data arrives again
	}
	t.done = n
}

// canContinue reports whether the server has let this download continue so far.
func (t *transfer) canContinue(cp *job.HTTPCheckpoint) bool {
	return cp.RangeSupported && !t.startedOver.Load() && !t.rangesIgnored.Load()
}

// PauseLosesProgress reports that the download would begin again after a pause, because of its server.
func (e *Engine) PauseLosesProgress(j *job.Job) bool {
	t := e.get(j.ID)
	if t == nil || !t.running() {
		return false
	}
	cp, _, err := e.store.GetHTTPCheckpoint(context.Background(), j.ID)
	return err == nil && cp != nil && !t.canContinue(cp)
}

// fail ends t with err. The user is told when Retry can continue where the download stopped.
func (e *Engine) fail(t *transfer, err error) {
	msg := err.Error()
	var te *transferError
	if errors.As(err, &te) {
		msg = te.Msg
	}
	if cp, _, cpErr := e.store.GetHTTPCheckpoint(context.Background(), t.jobID); cpErr == nil && cp != nil &&
		cp.VerifiedBytes > 0 && (t.canContinue(cp) || cp.EffectiveURL == "") { // nothing is given up for a new link
		msg += keptNotice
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
	t.errMsg, t.notice = "", ""
	t.mu.Unlock()
	log.Printf("native_http: job %s completed (%d bytes)", t.jobID, size)
}

// attemptsAllowed is how often a download may fail in a row before it gives up.
func (e *Engine) attemptsAllowed(t *transfer) int {
	if n := t.runtime.Policy.RetryPolicy.MaxAttempts; n > 0 {
		return n
	}
	return e.defaultMaxAttempts
}

// retryWait is the pause after a first failure. It doubles with every further failure in a row.
func (e *Engine) retryWait(t *transfer) time.Duration {
	if s := t.runtime.Policy.RetryPolicy.RetryWaitSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return e.defaultRetryWait
}

// reconnectAfter is the pause of one of several connections that broke after it had brought got bytes.
func (t *transfer) reconnectAfter(got int64) time.Duration {
	if s := t.runtime.Policy.RetryPolicy.RetryWaitSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	if got >= worthwhile {
		return atOnce
	}
	return reconnectWait
}

func doubled(wait time.Duration, times int) time.Duration {
	return max(wait, min(wait<<min(times, 10), maxRetryWait))
}

// run drives attempts until the transfer completes, fails for good, or ctx ends (pause, cancel, shutdown).
//
// Three kinds of failure are told apart:
//   - The server is the problem: the download gives up after a number of failures in a row.
//   - The way to the server is the problem. Without any network the download waits until there is one, so that closing
//     a laptop, restarting a router or signing in to Windows before the Wi-Fi does not fail it. A download that already
//     received data also tries for outageLimit to reach a server that does not answer. A limit for the number of
//     attempts that the user chose applies here too.
//   - The server cannot continue a download, so every interruption throws the received bytes away. Those attempts are
//     counted although data arrived, so that a bad connection does not download the same bytes over and over.
//
// A connection that broke while the download made good progress is none of them: the next attempt begins at once.
func (e *Engine) run(ctx context.Context, t *transfer) {
	settings, err := newRequestSettings(t.runtime)
	if err != nil {
		e.fail(t, permanent("The download's network settings are invalid.", err))
		return
	}
	// Each transfer has its own client: release its kept-alive connections when the transfer ends (completed,
	// failed, paused, cancelled) instead of leaving sockets open until the idle timeout.
	defer settings.close()
	maxAttempts, firstWait := e.attemptsAllowed(t), e.retryWait(t)
	waitsForNetwork := t.runtime.Policy.RetryPolicy.MaxAttempts == 0

	hurry := maxAttempts > 1 && t.runtime.Policy.RetryPolicy.RetryWaitSeconds == 0
	failures, restarts, lost, outages := 0, 0, 0, 0
	var unreachable time.Duration
	var saved int64 // bytes that were safe when an attempt last began at once
	for {
		began := time.Now()
		got, kept, err := e.attempt(ctx, t, settings)
		tried := min(time.Since(began), maxAttemptShare)
		if err == nil || ctx.Err() != nil {
			return
		}
		if got {
			t.received = true
			t.viaSource = false
			failures, outages, unreachable, tried = 0, 0, 0, 0 // a failure after progress is a fresh problem, not a repeat
		}
		if errors.Is(err, errMore) {
			continue
		}
		if errors.Is(err, errRestart) {
			saved = 0
			restarts++
			if restarts > maxRestarts {
				e.fail(t, permanent("The server keeps changing the file, so the download cannot continue.", nil))
				return
			}
			log.Printf("native_http: job %s restarts from the beginning (the server no longer serves the same file)", t.jobID)
			continue
		}
		if got {
			if kept {
				lost = 0
			} else if lost++; lost >= maxAttempts {
				e.fail(t, permanent("The connection keeps breaking, and this server does not allow a download to be continued.", err))
				return
			}
		}
		var te *transferError
		if !errors.As(err, &te) {
			te = &transferError{Msg: err.Error(), Retryable: true}
		}
		if broke := (brokenConnection{}); hurry && kept && te.Retryable && errors.As(err, &broke) {
			if cp, _, err := e.store.GetHTTPCheckpoint(ctx, t.jobID); err == nil && cp != nil && cp.VerifiedBytes >= saved+worthwhile {
				saved = cp.VerifiedBytes
				log.Printf("native_http: job %s connects again after %d bytes (%v)", t.jobID, saved, te)
				if !sleep(ctx, atOnce) {
					return
				}
				continue
			}
		}
		var wait time.Duration
		offline := te.Connectivity && te.Retryable && e.offline()
		if waitsForNetwork && (offline || (te.Connectivity && t.received)) {
			wait = doubled(firstWait, outages)
			outages++
			if offline {
				t.waiting(offlineNotice)
			} else {
				if unreachable+tried >= e.outageLimit {
					e.fail(t, err)
					return
				}
				unreachable += tried + wait
				t.waiting(reconnectingNotice)
			}
		} else {
			failures++
			t.viaSource = failures > 1 // the recorded address may be broken for good; the link may lead to another one
			if te.RetryAfter > maxRetryAfter {
				e.fail(t, permanent(waitUntil(time.Now().Add(te.RetryAfter), time.Now()), err))
				return
			}
			if !te.Retryable || failures >= maxAttempts {
				e.fail(t, err)
				return
			}
			wait = max(doubled(firstWait, failures-1), te.RetryAfter)
			t.waiting(te.Msg + retryingNotice)
		}
		log.Printf("native_http: job %s attempt failed (%v); next try in %s", t.jobID, err, wait)
		back, ok := e.pause(ctx, wait, offline)
		if !ok {
			return
		}
		if back {
			outages = 0
		}
	}
}

// pause waits before the next attempt; ok is false when ctx ended. For a PC that is offline it ends as soon as there is
// a network again (back).
func (e *Engine) pause(ctx context.Context, wait time.Duration, offline bool) (back, ok bool) {
	for ; offline && wait > networkPoll; wait -= networkPoll {
		if !sleep(ctx, networkPoll) {
			return false, false
		}
		if !e.offline() {
			return true, true
		}
	}
	return false, sleep(ctx, wait)
}

// attempt runs the download until it completes or something goes wrong. got reports whether new data arrived, kept
// whether the next attempt can continue after it.
func (e *Engine) attempt(ctx context.Context, t *transfer, s *requestSettings) (got, kept bool, err error) {
	cp, rows, cpErr := e.store.GetHTTPCheckpoint(ctx, t.jobID)
	if cpErr != nil {
		return false, false, retryable("The progress of the download could not be read.", cpErr)
	}
	if cp != nil && (cp.StagingPath == "" || !insideDir(cp.StagingPath, t.dir)) {
		cp = nil // a checkpoint is only trusted for a staging file inside this Job's own directory
	}

	var offset int64
	continued := "" // name of the file a part of which is already there
	connections, minSplit := connectionsFor(t.runtime.Policy.DirectConnections)
	if cp != nil && len(rows) == 1 && cp.VerifiedBytes <= rows[0].EndOffset+1 {
		rows[0].CurrentOffset = cp.VerifiedBytes // it was not stored again while the server did not tell the length
	}
	if cp != nil {
		if done, err := e.finishDownloaded(t, cp); done || err != nil {
			return false, false, err
		}
		same, err := e.sameFile(ctx, t, s, cp, rows)
		if err != nil {
			return false, false, err
		}
		if fi, statErr := os.Stat(cp.StagingPath); same && statErr == nil && cp.VerifiedBytes > 0 {
			t.received = true
			if cp.ContentLength > 0 {
				segs := segmentsFromCheckpoint(rows, cp.ContentLength, fi.Size())
				if len(segs) > 1 || (len(segs) == 1 && connections > 1 && validatorFor(cp) != "" && !t.rangesIgnored.Load()) {
					if validatorFor(cp) == "" {
						connections = 1 // nothing tells whether a further request gets the same file; after a break it is compared
					}
					got, err := e.resumeSegments(ctx, t, s, cp, segs, connections)
					return got, true, err
				}
			}
			// A multi-range checkpoint's verified bytes are spread over the file, never a prefix: resuming one
			// stream from them would claim unwritten bytes. Only a single-range checkpoint resumes as one stream.
			if len(rows) < 2 {
				offset = min(cp.VerifiedBytes, fi.Size())
			}
		}
	}

	var resp *http.Response
	if offset > 0 {
		continued = trimPart(cp.StagingPath)
		t.setIdentity(cp.ContentLength, continued) // shown while the server cannot be reached
		t.resetDone(offset)
		resp, err = s.doGet(ctx, t.source, t.rangeAddress(cp), fmt.Sprintf("bytes=%d-", offset), validatorFor(cp))
	} else {
		resp, err = s.doGet(ctx, t.source, "", "", "")
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		return false, false, networkError(err)
	}
	defer resp.Body.Close()

	total := int64(unknownLength)
	until := int64(unknownLength) // offset up to which this response carries the file
	resuming := false
	switch {
	case offset > 0 && resp.StatusCode == http.StatusPartialContent:
		start, end, size, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset || (cp.ContentLength >= 0 && size >= 0 && size != cp.ContentLength) || otherVersionPart(cp, resp) {
			return false, false, e.restart(ctx, t, cp)
		}
		cp.ContentLength = max(cp.ContentLength, size)
		total, until, resuming = cp.ContentLength, end+1, true
		follow(cp, resp) // an expired address was replaced through the original link
	case offset > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		if size, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes */"); cp.ContentLength < 0 && (!ok || size == strconv.FormatInt(offset, 10)) {
			// The length was never announced, and there is nothing after what is already here.
			cp.ContentLength = offset
			t.setIdentity(offset, continued)
			e.saveCheckpoint(ctx, cp)
			return false, true, e.finish(t, cp)
		}
		return false, false, e.restart(ctx, t, cp)
	case resp.StatusCode == http.StatusOK:
		// Fresh download, or a resume the server answered with the whole (possibly changed) file: start over.
		total = max(resp.ContentLength, unknownLength)
		until = total
	case offset == 0 && resp.StatusCode == http.StatusPartialContent:
		start, end, size, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != 0 {
			return false, false, permanent("The server sent an unexpected partial response.", nil)
		}
		total, until = size, end+1
	default:
		return false, false, httpStatusError(resp.StatusCode, resp.Header)
	}

	acceptRanges := strings.ToLower(resp.Header.Get("Accept-Ranges"))
	if !resuming {
		contentType, err := contentTypeOf(resp, s.stallTimeout)
		if err != nil {
			return false, false, err
		}
		if unexpectedPage(contentType, resp.Header, t.source, continued) {
			return false, false, pageError(t.source) // what is already downloaded stays, for the next try
		}
		if offset > 0 && t.keepPart {
			return false, false, e.restart(ctx, t, cp)
		}
		if offset > 0 {
			offset = 0
			t.startedOver.Store(true)
			log.Printf("native_http: job %s starts over: the server sent the whole file instead of the rest", t.jobID)
		}
		name := fileNameFor(resp.Header, contentType, resp.Request.URL, t.source, t.given)
		staging := filepath.Join(t.dir, name+partSuffix)
		if cp != nil && cp.StagingPath != staging {
			_ = os.Remove(cp.StagingPath) // the earlier staging file belongs to this Job and is now stale
		}
		cp = &job.HTTPCheckpoint{
			JobID:             t.jobID,
			CheckpointVersion: 1,
			EffectiveURL:      resp.Request.URL.String(),
			ETag:              resp.Header.Get("ETag"),
			LastModified:      lastModified(resp.Header),
			ContentLength:     total,
			StagingPath:       staging,
		}
		// Servers may support ranges without announcing it. Asking is safe: If-Range makes a server that cannot
		// continue send the whole file, and the download starts over. Without an ETag and a date this takes one more
		// request (sameFile), so the server has to announce them.
		cp.RangeSupported = strings.Contains(acceptRanges, "bytes") || (validatorFor(cp) != "" && strings.TrimSpace(acceptRanges) != "none")
	}
	kept = resuming || t.canContinue(cp)
	t.setIdentity(total, trimPart(cp.StagingPath))

	// A fresh download of a file whose server announces ranges and proves its identity may use several connections.
	if connections > 1 && total >= minSplitFloor && !resuming && resp.StatusCode == http.StatusOK && strings.Contains(acceptRanges, "bytes") && validatorFor(cp) != "" && !t.rangesIgnored.Load() {
		got, err := e.startSegments(ctx, t, s, cp, planSegments(total, connections, minSplit), connections, resp.Body)
		return got, kept && !t.rangesIgnored.Load(), err
	}

	if total > 0 {
		if err := e.ensureSpace(t.dir, total-offset); err != nil {
			return false, false, err
		}
	}
	f, err := os.OpenFile(cp.StagingPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return false, false, fileError("created", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	// Bytes beyond the checkpoint were never confirmed on disk; drop them so the file is exactly what is verified.
	if err := f.Truncate(offset); err != nil {
		return false, false, fileError("written", err)
	}
	cp.VerifiedBytes = offset
	e.saveCheckpoint(ctx, cp)
	t.resetDone(offset)

	host := hostname(cp.EffectiveURL)
	e.conns.acquire(host, true)
	defer e.conns.release(host)
	pos, err := e.receiveAll(ctx, t, s, cp, f, resp.Body, offset, until, total)
	got = pos > offset
	if errors.Is(err, errMore) {
		// Going on at once is right only when the next request really starts further on.
		if saved, _, readErr := e.store.GetHTTPCheckpoint(ctx, t.jobID); !kept || readErr != nil || saved == nil || saved.VerifiedBytes <= offset {
			return got, false, retryable("The server sent only a part of the file.", nil)
		}
	}
	if err != nil {
		if got {
			err = brokenConnection{err}
		}
		return got, kept, err
	}
	if err := f.Sync(); err != nil {
		return got, kept, fileError("saved", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return got, kept, fileError("saved", err)
	}
	if cp.ContentLength < 0 {
		cp.ContentLength = pos
	}
	cp.VerifiedBytes = pos
	e.saveCheckpoint(context.Background(), cp)
	return got, kept, e.finish(t, cp)
}

// receiveAll writes one response, which carries the bytes [offset, until) of the file, and returns the position it
// reached. Meanwhile the checkpoint follows in the background, so that flushing the disk does not hold up the connection.
func (e *Engine) receiveAll(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, f *os.File, body io.ReadCloser, offset, until, total int64) (int64, error) {
	var pos atomic.Int64
	pos.Store(offset)
	save := func() {
		verified := pos.Load()
		if verified == cp.VerifiedBytes {
			return
		}
		if err := f.Sync(); err != nil {
			log.Printf("native_http: job %s flush failed: %v", t.jobID, err)
			return
		}
		cp.VerifiedBytes = verified
		e.saveCheckpoint(context.Background(), cp)
	}
	stop, saverDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(saverDone)
		ticker := time.NewTicker(e.checkpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				save()
			}
		}
	}()
	err := e.copyBody(ctx, t, s, f, body, &pos, until, total)
	close(stop)
	<-saverDone
	switch {
	case errors.Is(err, errRestart):
		if t.keepPart {
			save()
		}
		err = e.restart(ctx, t, cp)
	case err != nil:
		save()
	}
	return pos.Load(), err
}

func (e *Engine) copyBody(ctx context.Context, t *transfer, s *requestSettings, f *os.File, body io.ReadCloser, pos *atomic.Int64, until, total int64) error {
	var stalled atomic.Bool
	watchdog := time.AfterFunc(s.stallTimeout, func() {
		stalled.Store(true)
		_ = body.Close()
	})
	watchdog.Stop() // it runs only while the connection is being read
	defer watchdog.Stop()

	buf := make([]byte, readBuffer)
	for {
		n := e.global.chunk(t.limit.chunk(len(buf)))
		if _, err := e.pace(ctx, t, n); err != nil {
			return err
		}
		watchdog.Reset(s.stallTimeout)
		k, rerr := body.Read(buf[:n])
		watchdog.Stop()
		if k > 0 {
			at := pos.Load()
			if total >= 0 && at+int64(k) > total {
				return errRestart
			}
			if _, werr := f.WriteAt(buf[:k], at); werr != nil {
				return fileError("written", werr)
			}
			t.setDone(pos.Add(int64(k)))
		}
		switch {
		case rerr == nil:
		case rerr == io.EOF && (until < 0 || pos.Load() == total):
			return nil
		case rerr == io.EOF && pos.Load() == until:
			return errMore
		case rerr == io.EOF:
			return networkError(io.ErrUnexpectedEOF)
		case ctx.Err() != nil:
			return ctx.Err()
		case stalled.Load():
			return connectivity("The connection stalled (no data received).", rerr)
		default:
			return networkError(rerr)
		}
	}
}

// finishDownloaded completes a Job whose file was already downloaded in full: the last run ended after the final flush
// but before the file was renamed or, when it is already renamed, before it was moved to its destination.
func (e *Engine) finishDownloaded(t *transfer, cp *job.HTTPCheckpoint) (bool, error) {
	if cp.ContentLength <= 0 || cp.VerifiedBytes < cp.ContentLength {
		return false, nil
	}
	if fi, err := os.Stat(cp.StagingPath); err == nil {
		if fi.Size() < cp.ContentLength {
			return false, nil
		}
		return true, e.finish(t, cp)
	}
	final := strings.TrimSuffix(cp.StagingPath, partSuffix)
	if fi, err := os.Stat(final); err != nil || !fi.Mode().IsRegular() || fi.Size() != cp.ContentLength {
		return false, nil
	}
	log.Printf("native_http: job %s: the file is already downloaded", t.jobID)
	t.complete(final, cp.ContentLength)
	return true, nil
}

// finish renames the complete staging file to its final name inside the Job's directory.
func (e *Engine) finish(t *transfer, cp *job.HTTPCheckpoint) error {
	if fi, err := os.Stat(cp.StagingPath); err == nil && fi.Size() > cp.ContentLength {
		if err := os.Truncate(cp.StagingPath, cp.ContentLength); err != nil {
			return fileError("saved", err)
		}
	}
	if err := osfile.ClearSparse(cp.StagingPath); err != nil {
		log.Printf("native_http: job %s: the file stays marked as sparse: %v", t.jobID, err)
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

// validatorFor returns the If-Range validator: a strong ETag, else Last-Modified, else "" (see sameFile).
func validatorFor(cp *job.HTTPCheckpoint) string {
	if cp == nil {
		return ""
	}
	if cp.ETag != "" && !strings.HasPrefix(cp.ETag, "W/") {
		return cp.ETag
	}
	return cp.LastModified
}

// differentTag reports whether two ETags name different versions of a file. A missing one proves nothing, and servers may
// mark the same tag as weak in one answer and as strong in the next.
func differentTag(a, b string) bool {
	return a != "" && b != "" && strings.TrimPrefix(a, "W/") != strings.TrimPrefix(b, "W/")
}

// otherVersion reports whether the headers of an answer describe another version of the file than cp.
func otherVersion(cp *job.HTTPCheckpoint, h http.Header) bool {
	if etag := h.Get("ETag"); etag != "" && cp.ETag != "" {
		return differentTag(etag, cp.ETag)
	}
	modified := h.Get("Last-Modified")
	return modified != "" && cp.LastModified != "" && modified != cp.LastModified
}

// otherVersionPart is otherVersion for a partial answer. Mirrors have their own dates for the same file, so a date
// counts only when it comes from the address cp was made with.
func otherVersionPart(cp *job.HTTPCheckpoint, resp *http.Response) bool {
	return differentTag(resp.Header.Get("ETag"), cp.ETag) || (resp.Request.URL.String() == cp.EffectiveURL && otherVersion(cp, resp.Header))
}

// follow makes the address that sent resp the one further ranges are requested from, with the date it uses for the file.
func follow(cp *job.HTTPCheckpoint, resp *http.Response) {
	from := resp.Request.URL.String()
	if from == cp.EffectiveURL {
		return
	}
	cp.EffectiveURL = from
	if modified := lastModified(resp.Header); modified != "" {
		cp.LastModified = modified
	}
}

// lastModified returns the date that identifies this version of the file, or "" when it proves nothing: some servers
// send the current time, and a file that has just changed may change again within the same second (RFC 9110, 8.8.2.2).
func lastModified(h http.Header) string {
	modified := h.Get("Last-Modified")
	at, err := http.ParseTime(modified)
	if sent, sentErr := http.ParseTime(h.Get("Date")); err == nil && sentErr == nil && sent.Sub(at) < time.Minute {
		return ""
	}
	return modified
}

// parseContentRange parses "bytes <start>-<end>/<size>". size is unknownLength for "*".
func parseContentRange(v string) (start, end, size int64, ok bool) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "bytes ") {
		return 0, 0, 0, false
	}
	rangePart, sizePart, found := strings.Cut(strings.TrimPrefix(v, "bytes "), "/")
	if !found {
		return 0, 0, 0, false
	}
	startStr, endStr, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, 0, 0, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	end, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, 0, false
	}
	if strings.TrimSpace(sizePart) == "*" {
		return start, end, unknownLength, true
	}
	size, err := strconv.ParseInt(strings.TrimSpace(sizePart), 10, 64)
	if err != nil || size <= end {
		return 0, 0, 0, false
	}
	return start, end, size, true
}

func insideDir(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}
