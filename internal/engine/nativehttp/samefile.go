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

// comparedBytes is the size of a compared piece.
const comparedBytes = 64 << 10

var (
	errDifferent = errors.New("the server has a different file")
	errNoPieces  = errors.New("the server does not send a part of the file")
)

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
	pieces := downloadedPieces(cp, rows, fi.Size())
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
		if err := e.store.SaveHTTPCheckpoint(ctx, cp, nil); err != nil {
			log.Printf("native_http: job %s checkpoint not saved: %v", t.jobID, err)
		}
		return true, nil
	case newLink && errors.Is(err, errDifferent):
		return false, permanent("The new link leads to a different file.", err)
	case newLink && errors.Is(err, errNoPieces) && cp.VerifiedBytes >= worthwhile:
		return false, permanent("The server of the new link does not let a download continue.", err)
	case errors.Is(err, errDifferent), errors.Is(err, errNoPieces):
		log.Printf("native_http: job %s starts over: %v", t.jobID, err)
		t.startedOver.Store(true)
		return false, nil
	}
	return false, err
}

// piece is a part of the file: the bytes [from, to).
type piece struct{ from, to int64 }

// downloadedPieces returns what is compared: the end of the largest part that is here, and the beginning of the file, in
// which two versions of a file differ most likely.
func downloadedPieces(cp *job.HTTPCheckpoint, rows []job.HTTPCheckpointSegment, onDisk int64) []piece {
	parts := []piece{{0, min(cp.VerifiedBytes, onDisk)}}
	if len(rows) > 1 {
		parts = nil
		for _, s := range segmentsFromCheckpoint(rows, cp.ContentLength, onDisk) {
			parts = append(parts, piece{s.start, s.cur})
		}
	}
	var largest, first piece
	for _, p := range parts {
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
	return pieces
}

// compare asks the server for p and compares it with the staging file. When it is the same, cp describes the file as this
// server does.
func (e *Engine) compare(ctx context.Context, t *transfer, s *requestSettings, cp *job.HTTPCheckpoint, f *os.File, p piece) error {
	resp, err := s.doGet(ctx, t.source, t.rangeAddress(cp), fmt.Sprintf("bytes=%d-%d", p.from, p.to-1), "")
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
	cp.EffectiveURL = resp.Request.URL.String()
	cp.ETag, cp.LastModified = resp.Header.Get("ETag"), lastModified(resp.Header)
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
