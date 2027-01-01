package nativehttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"downloader/internal/job"
)

// A download continues only when its server still has the same file. Usually the ETag or the date of the file proves that.
// In two cases, pieces of the file are compared with what is already here instead:
//   - The user has given the download another link (LinkReplaced). Another server describes the same file in its own way,
//     and the link can be a wrong one. What is already here is never given up for it.
//   - The server tells neither an ETag nor a date.

const (
	// comparedBytes is the size of a compared piece.
	comparedBytes = 64 << 10
	// spreadPieces is how many pieces are compared for a new link besides the beginning and the end of what is here.
	spreadPieces = 3
)

var (
	errDifferent = errors.New("the server has a different file")
	errNoPieces  = errors.New("the server does not send a part of the file")
)

const newLinkStops = "The server of the new link does not let a download continue."

// LinkReplaced prepares a download that does not run for its new link.
func (e *Engine) LinkReplaced(ctx context.Context, jobID string) error {
	if err := e.waitUntilStopped(jobID); err != nil {
		return err
	}
	cp, _, err := e.store.GetHTTPCheckpoint(ctx, jobID)
	if err != nil || cp == nil {
		return err
	}
	cp.EffectiveURL = "" // the sign for sameFile
	cp.UpdatedAt = time.Now()
	return e.store.SaveHTTPCheckpoint(ctx, cp, nil)
}

// sameFile reports whether the download can continue from cp because its server has the same file. When pieces were
// compared, cp describes the file as the server does now.
func (e *Engine) sameFile(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, rows []job.HTTPCheckpointSegment) (bool, error) {
	newLink := cp.EffectiveURL == ""
	if !newLink && (!cp.RangeSupported || validatorFor(cp) != "") {
		return cp.RangeSupported, nil // If-Range makes sure of it
	}
	f, err := os.Open(cp.StagingPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fileError("opened", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, fileError("opened", err)
	}
	keep := newLink || t.keepPart
	spread := 0
	if keep {
		spread = spreadPieces
	}
	pieces := downloadedPieces(cp, rows, fi.Size(), spread)
	if len(pieces) == 0 {
		return false, nil
	}
	t.setIdentity(cp.ContentLength, trimPart(cp.StagingPath)) // shown while the server cannot be reached
	t.resetDone(cp.VerifiedBytes)
	t.received = t.received || !newLink

	now := *cp
	for _, p := range pieces {
		if err = e.compare(ctx, t, s, &now, f, p); err != nil {
			break
		}
	}
	switch {
	case err == nil:
		log.Printf("native_http: job %s: the server has the same file", t.jobID)
		*cp = now
		if keep {
			// Stored only when the server really continues. Until then, a pause or a crash leaves the sign for the comparison.
			t.keepPart = t.keepPart || cp.VerifiedBytes >= worthwhile
			return true, nil
		}
		if err := e.store.SaveHTTPCheckpoint(ctx, cp, nil); err != nil {
			log.Printf("native_http: job %s checkpoint not saved: %v", t.jobID, err)
		}
		return true, nil
	case keep && errors.Is(err, errDifferent):
		e.compareAgain(t, cp)
		return false, permanent("The new link leads to a different file.", err)
	case keep && errors.Is(err, errNoPieces) && cp.VerifiedBytes >= worthwhile:
		e.compareAgain(t, cp)
		return false, permanent(newLinkStops, err)
	case errors.Is(err, errDifferent), errors.Is(err, errNoPieces):
		log.Printf("native_http: job %s starts over: %v", t.jobID, err)
		t.startedOver.Store(true)
		return false, nil
	}
	return false, err
}

// restart gives up what is here because the server does not continue it. What a new link was given for is not given up:
// the next try compares again, with this link or another one.
func (e *Engine) restart(ctx context.Context, t *transfer, cp *job.HTTPCheckpoint) error {
	if !t.keepPart {
		e.resetCheckpoint(ctx, cp)
		return errRestart
	}
	e.compareAgain(t, cp)
	return permanent(newLinkStops, errNoPieces)
}

// compareAgain makes the next try compare what is here, also when a pause ends this one.
func (e *Engine) compareAgain(t *transfer, cp *job.HTTPCheckpoint) {
	cp.EffectiveURL = "" // the sign for sameFile
	cp.UpdatedAt = time.Now()
	if err := e.store.SaveHTTPCheckpoint(context.Background(), cp, nil); err != nil {
		log.Printf("native_http: job %s checkpoint not saved: %v", t.jobID, err)
	}
}

// piece is a part of the file: the bytes [from, to).
type piece struct{ from, to int64 }

// downloadedPieces returns what is compared: the end of the largest part that is here, the beginning of the file, in which
// two versions of a file differ most likely, and more pieces that are spread over what is here. Two versions of a disk image,
// for example, can have the same size, the same beginning and the same empty places.
func downloadedPieces(cp *job.HTTPCheckpoint, rows []job.HTTPCheckpointSegment, onDisk int64, spread int) []piece {
	parts := []piece{{0, min(cp.VerifiedBytes, onDisk)}}
	if len(rows) > 1 {
		parts = nil
		for _, s := range segmentsFromCheckpoint(rows, cp.ContentLength, onDisk) {
			parts = append(parts, piece{s.start, s.cur})
		}
	}
	var largest, first piece
	var here int64
	for _, p := range parts {
		here += p.to - p.from
		if p.to-p.from > largest.to-largest.from {
			largest = p
		}
		if p.from == 0 {
			first = p
		}
	}
	var pieces []piece
	if largest.to > largest.from {
		pieces = append(pieces, piece{max(largest.from, largest.to-comparedBytes), largest.to})
	}
	if first.to > 0 && pieces[0].from > 0 {
		pieces = append(pieces, piece{0, min(first.to, comparedBytes)})
	}
	for i := 1; i <= spread && here >= worthwhile; i++ {
		at := here * int64(i) / int64(spread+1)
		for _, p := range parts {
			if at < p.to-p.from {
				pieces = append(pieces, piece{p.from + at, min(p.from+at+comparedBytes, p.to)})
				break
			}
			at -= p.to - p.from
		}
	}
	return pieces
}

// compare asks the server for p and compares it with the staging file. When it is the same, cp describes the file as this
// server does.
func (e *Engine) compare(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, f *os.File, p piece) error {
	// From the second piece on, the server is asked as it is when the download continues: some send the whole file as soon as
	// they have to make sure of the version.
	version := ""
	if cp.EffectiveURL != "" {
		version = validatorFor(cp)
	}
	resp, err := s.doGet(ctx, t.source, t.rangeAddress(cp), fmt.Sprintf("bytes=%d-%d", p.from, p.to-1), version)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return networkError(err)
	}
	defer resp.Body.Close()
	size := int64(unknownLength)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != p.from {
			return errNoPieces
		}
		size, p.to = total, min(p.to, end+1)
	case http.StatusOK:
		contentType, err := contentTypeOf(resp, s.stallTimeout)
		if err != nil {
			return err
		}
		if unexpectedPage(contentType, resp.Header, t.source, trimPart(cp.StagingPath)) {
			return pageError(t.source)
		}
		size = resp.ContentLength
	case http.StatusRequestedRangeNotSatisfiable:
		return errDifferent // it ends before this piece
	default:
		return httpStatusError(resp.StatusCode, resp.Header)
	}
	if cp.ContentLength >= 0 && size >= 0 && size != cp.ContentLength {
		return errDifferent
	}
	if resp.StatusCode == http.StatusOK {
		return errNoPieces
	}

	here, there := make([]byte, p.to-p.from), make([]byte, p.to-p.from)
	if _, err := f.ReadAt(here, p.from); err != nil {
		return fileError("opened", err)
	}
	if err := readAll(ctx, resp.Body, there, s.stallTimeout); err != nil {
		return err
	}
	if !bytes.Equal(here, there) {
		return errDifferent
	}
	first := cp.EffectiveURL == ""
	cp.EffectiveURL = resp.Request.URL.String()
	// An answer to If-Range may leave out what the first one has already told (RFC 9110, 15.3.7).
	if etag, modified := resp.Header.Get("ETag"), lastModified(resp.Header); first || etag != "" || modified != "" {
		cp.ETag, cp.LastModified = etag, modified
	}
	cp.ContentLength = max(cp.ContentLength, size)
	cp.RangeSupported = true
	return nil
}

// readAll fills buf from body, and gives up when nothing arrives for the time of stall.
func readAll(ctx context.Context, body io.ReadCloser, buf []byte, stall time.Duration) error {
	var stalled atomic.Bool
	watchdog := time.AfterFunc(stall, func() {
		stalled.Store(true)
		_ = body.Close()
	})
	defer watchdog.Stop()
	for n := 0; ; watchdog.Reset(stall) {
		k, err := body.Read(buf[n:])
		n += k
		switch {
		case n == len(buf):
			return nil
		case err == nil:
		case ctx.Err() != nil:
			return ctx.Err()
		case stalled.Load():
			return connectivity("The connection stalled (no data received).", err)
		case err == io.EOF:
			return networkError(io.ErrUnexpectedEOF)
		default:
			return networkError(err)
		}
	}
}
