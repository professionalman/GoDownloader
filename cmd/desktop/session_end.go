package main

import (
	"context"
	"log"
	"time"
)

// wmEndSession is the last message Windows sends to a window when the user signs out or the PC shuts down (WM_ENDSESSION).
const wmEndSession = 0x0016

const (
	// Windows ends programs that need longer than about five seconds, and the user is waiting.
	sessionEndLimit = 2 * time.Second
	// sessionEndStop is the part of the limit the workers get to stop; the rest is for the database.
	sessionEndStop = 1200 * time.Millisecond
)

// sessionEndInterceptor handles the end of the Windows session in place of Wails, which would quit even when the user
// cancelled the shutdown, and which stops the core only after Windows may already have ended the process.
//
// It runs on the window thread, so stop must not wait for that thread.
func sessionEndInterceptor(stop func(context.Context) error, exit func(code int)) func(hwnd uintptr, msg uint32, wParam, lParam uintptr) (uintptr, bool) {
	return func(_ uintptr, msg uint32, wParam, _ uintptr) (uintptr, bool) {
		if msg != wmEndSession {
			return 0, false
		}
		if wParam == 0 {
			log.Println("Desktop: the Windows shutdown was cancelled; GoDownloader keeps running.")
			return 0, true
		}
		log.Println("Desktop: the Windows session is ending; saving and closing.")
		if err := stopWithin(sessionEndStop, sessionEndLimit, stop); err != nil {
			log.Printf("Desktop: %v; unfinished work is recovered at the next start", err)
		} else {
			log.Println("Desktop: everything is saved.")
		}
		exit(0)
		return 0, true
	}
}

// stopWithin runs stop with the time budget soft and returns after hard at the latest, even if stop is still busy.
func stopWithin(soft, hard time.Duration, stop func(context.Context) error) error {
	deadline := time.NewTimer(hard)
	defer deadline.Stop()
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), soft)
		defer cancel()
		done <- stop(ctx)
	}()
	select {
	case err := <-done:
		return err
	case <-deadline.C:
		return context.DeadlineExceeded
	}
}
