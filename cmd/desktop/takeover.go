package main

import (
	"context"
	"errors"
	"log"
	"time"

	"downloader/internal/browserhost"
	"downloader/internal/buildinfo"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// takeover is a download that a browser has begun and offers to GoDownloader. It either gets exactly one download here,
// or stays in the browser.
type takeover struct {
	begun  time.Time
	cancel context.CancelFunc
	done   chan struct{} // closed when the answer is known
	// Protected by DesktopService.mu:
	answer browserhost.Response
	jobID  string // of the download, "" when there is none
}

// takeoverMemory is how long an offer is remembered, much longer than the browser waits for an answer.
const takeoverMemory = 10 * time.Minute

// staysInBrowser is the answer when GoDownloader does not take a download. The extension does not show it.
var staysInBrowser = browserhost.Response{Error: "GoDownloader did not take this download."}

// takeFromBrowser takes a download over when GoDownloader gets the same file. The browser keeps its download until it has
// the answer.
func (s *DesktopService) takeFromBrowser(ctx context.Context, req browserhost.Request) browserhost.Response {
	ctx, cancel := context.WithDeadline(ctx, req.Deadline())
	defer cancel()
	t := &takeover{begun: time.Now(), cancel: cancel, done: make(chan struct{}), answer: staysInBrowser}
	if known := s.rememberTakeover(req.ID, t); known != t {
		<-known.done // the same message again, or the browser has already given up
		s.mu.Lock()
		defer s.mu.Unlock()
		return known.answer
	}
	defer close(t.done)

	j := s.takeChecked(ctx, req)
	if j == nil {
		return staysInBrowser
	}
	if ctx.Err() != nil { // the browser no longer waits
		s.undoTakeover(j.ID)
		return staysInBrowser
	}
	log.Printf("browser: download %s was taken over", j.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	t.jobID = j.ID
	t.answer = browserhost.Response{OK: true, App: buildinfo.Current().Version, Running: true}
	return t.answer
}

// rememberTakeover stores t under id and returns it, or returns what is already stored there.
func (s *DesktopService) rememberTakeover(id string, t *takeover) *takeover {
	s.mu.Lock()
	defer s.mu.Unlock()
	if known := s.takeovers[id]; known != nil {
		return known
	}
	for old, o := range s.takeovers {
		if time.Since(o.begun) > takeoverMemory {
			delete(s.takeovers, old)
		}
	}
	if s.takeovers == nil {
		s.takeovers = map[string]*takeover{}
	}
	s.takeovers[id] = t
	return t
}

// takeChecked creates the download when one of the addresses leads to the same file, else it returns nil. The address the
// user clicked comes first: the one at the end of the redirects often works only for a short time.
func (s *DesktopService) takeChecked(ctx context.Context, req browserhost.Request) *job.Job {
	addresses := []string{req.URL}
	if req.FinalURL != "" && req.FinalURL != req.URL {
		addresses = append(addresses, req.FinalURL)
	}
	for i, address := range addresses {
		limit := time.Until(req.Deadline())
		if i+1 < len(addresses) {
			limit /= 2
		}
		req.URL = address
		engine := s.app.Manager().GetEngineRegistry().Detect(address)
		referrer := ""
		if engine == string(job.EngineFamilyNativeHTTP) { // as in addFromBrowser
			referrer = networkpolicy.Referrer(req.Referrer, address)
		}
		checkCtx, cancel := context.WithTimeout(ctx, limit)
		err := s.app.Manager().CheckTakeover(checkCtx, address, referrer, req.Size)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("browser: a download was not taken over: %v", err)
			continue
		}
		j, err := s.startTaken(ctx, req, engine)
		if err != nil {
			log.Printf("browser: a download was not taken over: %v", err)
			return nil
		}
		// The answer to the question was good, but the server can refuse the download itself, for example when the link
		// works only a few times.
		if err := s.app.Manager().AwaitFile(ctx, j.ID, req.Size); err != nil {
			log.Printf("browser: download %s was not taken over: %v", j.ID, err)
			s.undoTakeover(j.ID)
			return nil
		}
		return j
	}
	return nil
}

// startTaken creates the download when it can start at once: its address may soon stop working.
func (s *DesktopService) startTaken(ctx context.Context, req browserhost.Request, engine string) (*job.Job, error) {
	s.startNow.Lock()
	defer s.startNow.Unlock()
	if !s.app.Manager().CanStartNow(ctx, req.URL) {
		return nil, errors.New("it would have to wait")
	}
	j, err := s.addFromBrowser(req, engine)
	if err == nil {
		s.app.Manager().AwaitStart(ctx, j.ID) // before the next one looks for a place
	}
	return j, err
}

// dropTakeover gives a download back to the browser, which did not get the answer. If the offer itself is still on its
// way, it is refused when it arrives.
func (s *DesktopService) dropTakeover(id string) {
	refused := &takeover{begun: time.Now(), cancel: func() {}, done: make(chan struct{}), answer: staysInBrowser}
	close(refused.done)
	t := s.rememberTakeover(id, refused)
	t.cancel()
	<-t.done
	s.mu.Lock()
	jobID := t.jobID
	t.jobID, t.answer = "", staysInBrowser
	s.mu.Unlock()
	if jobID != "" {
		s.undoTakeover(jobID)
	}
}

// undoTakeover removes a download that stays in the browser, with what is already loaded.
func (s *DesktopService) undoTakeover(jobID string) {
	var err error
	for range 10 {
		// Fails when the download has just ended. While its file is being saved, both fail.
		_, _ = s.app.Manager().Cancel(context.Background(), jobID)
		if err = s.app.Manager().Delete(context.Background(), jobID, job.DeleteJobOptions{DeleteFiles: true}); err == nil {
			log.Printf("browser: download %s was given back", jobID)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	log.Printf("browser: download %s could not be given back: %v", jobID, err)
}
