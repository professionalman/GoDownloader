package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"downloader/internal/app"
	"downloader/internal/config"
	"downloader/internal/database"
	"downloader/internal/securestore"

	"github.com/mattn/go-sqlite3"
	"github.com/wailsapp/wails/v3/pkg/application"
)

const startErrorTitle = "GoDownloader could not start"

const lostKeyQuestion = "GoDownloader cannot read your saved passwords. The key that protects them is missing or does not match this PC. " +
	"Your downloads are safe.\n\nRemove the saved passwords and any imported cookies and continue? You can add them again in Settings. " +
	"A download with its own password may have to be added again."

// errStartDeclined ends the start after the user answered No; there is nothing more to tell.
var errStartDeclined = errors.New("the user chose not to remove the saved passwords")

// startCore starts the core. When the saved passwords cannot be read any more, it asks whether to remove them and then
// tries once more.
func startCore(cfg *config.Config, dbPath string, ask func(title, text string) bool) (*desktopCore, error) {
	core, err := startDesktopCore(cfg, dbPath)
	if !securestore.IsKeyLost(err) {
		return core, err
	}
	log.Printf("Desktop: %v", err)
	if !ask("GoDownloader", lostKeyQuestion) {
		return nil, errStartDeclined
	}
	if err := app.ResetSavedPasswords(context.Background(), dbPath); err != nil {
		return nil, err
	}
	return startDesktopCore(cfg, dbPath)
}

// reportStartFailure logs err, tells the user what happened and returns the exit code of the process.
func reportStartFailure(err error, show func(title, text string)) int {
	if desktopLogFile == nil {
		setupDesktopLog()
	}
	log.Printf("Desktop: start failed: %v", err)
	if !errors.Is(err, errStartDeclined) {
		dataRoot, _ := desktopDataRootPath()
		show(startErrorTitle, withLogPath(startErrorText(err, dataRoot)))
	}
	return 1
}

func withLogPath(text string) string {
	if desktopLogFile == nil {
		return text
	}
	return text + "\n\nDetails: " + desktopLogFile.Path()
}

// startErrorText says in one sentence why GoDownloader could not start.
func startErrorText(err error, dataRoot string) string {
	var sqlErr sqlite3.Error
	isSQL := errors.As(err, &sqlErr)
	switch {
	case errors.Is(err, database.ErrNewerSchema):
		return database.ErrNewerSchema.Error()
	case errors.Is(err, app.ErrRuntimeAlreadyOwned),
		isSQL && (sqlErr.Code == sqlite3.ErrBusy || sqlErr.Code == sqlite3.ErrLocked):
		return "The data of GoDownloader is in use by another program."
	case isSQL && (sqlErr.Code == sqlite3.ErrCorrupt || sqlErr.Code == sqlite3.ErrNotADB):
		return "The data of GoDownloader is damaged."
	case isDiskFull(err), isSQL && sqlErr.Code == sqlite3.ErrFull:
		return "The drive is full."
	case errors.Is(err, app.ErrMasterKey): // access denied by the Windows key store is not about the folder
		return "An unexpected error occurred."
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOTDIR),
		isSQL && (sqlErr.Code == sqlite3.ErrCantOpen || sqlErr.Code == sqlite3.ErrReadonly || sqlErr.Code == sqlite3.ErrPerm):
		return "GoDownloader cannot write to its data folder " + dataRoot + "."
	}
	return "An unexpected error occurred."
}

func isDiskFull(err error) bool {
	if errors.Is(err, syscall.ENOSPC) {
		return true
	}
	const errorHandleDiskFull, errorDiskFull = 39, 112
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && (errno == errorHandleDiskFull || errno == errorDiskFull)
}

// wailsErrors receives the errors and panics of Wails. Wails ends the process right after some of them; those are shown
// to the user, after the downloads were saved.
type wailsErrors struct {
	started  atomic.Bool // the window has shown its page
	quiet    bool        // say nothing until then
	quitting func() bool
	stop     func(context.Context) error
	show     func(title, text string)

	closing atomic.Bool
	closed  chan struct{}
}

func newWailsErrors(quitting func() bool, stop func(context.Context) error, show func(title, text string)) *wailsErrors {
	return &wailsErrors{quitting: quitting, stop: stop, show: show, closed: make(chan struct{})}
}

// tell shows a message, except when a quiet start fails.
func (w *wailsErrors) tell(title, text string) {
	if !w.quiet || w.started.Load() {
		w.show(title, text)
	}
}

// handleError is the ErrorHandler of Wails.
func (w *wailsErrors) handleError(err error) {
	if !endsProcess(err) {
		log.Printf("Desktop: Wails: %v", err)
		return
	}
	w.fail(err)
}

// handlePanic is the PanicHandler of Wails. With such a handler Wails goes on after a panic, although the callback that
// panicked may have been the only one of its kind, so the process still ends here. A panic in a method called by the
// page only fails that call.
func (w *wailsErrors) handlePanic(details *application.PanicDetails, exit func(code int)) {
	log.Printf("Desktop: panic: %v\n%s", details.Error, details.FullStackTrace)
	if strings.Contains(details.FullStackTrace, "application.(*BoundMethod).Call") {
		return
	}
	w.fail(details.Error)
	exit(1)
}

// fail saves the downloads, tells the user and returns when the message is closed. The message runs on its own thread:
// the caller may be the window thread, which must not start to handle messages in the middle of an error.
//
// While GoDownloader is quitting there is no message: it would keep the process open, and an update waits for its end.
func (w *wailsErrors) fail(err error) {
	if w.closing.CompareAndSwap(false, true) {
		quitting := w.quitting() // before stop, which begins to quit
		go func() {
			defer close(w.closed)
			if quitting {
				log.Printf("Desktop: error while quitting: %v", err)
				_ = stopWithin(3*time.Second, 5*time.Second, w.stop)
				return
			}
			if !w.started.Load() {
				_ = stopWithin(3*time.Second, 5*time.Second, w.stop)
				reportStartFailure(err, w.tell)
				return
			}
			log.Printf("Desktop: closing after an error: %v", err)
			_ = stopWithin(3*time.Second, 5*time.Second, w.stop)
			w.tell("GoDownloader has to close", withLogPath("An unexpected error occurred. Start GoDownloader again to continue."))
		}()
	}
	<-w.closed
}

// endsProcess reports whether Wails ends the process after the error handler returns. Its own fatal errors have a type;
// those of the WebView2 window are known only by the function that reports them.
func endsProcess(err error) bool {
	var fatal *application.FatalError
	if errors.As(err, &fatal) {
		return true
	}
	return calledFrom(webViewFatalFunc)
}

const webViewFatalFunc = "edge.(*Chromium).errorCallback"

// calledFrom reports whether a function whose full name ends in name is among the nearest callers.
func calledFrom(name string) bool {
	callers := make([]uintptr, 16)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, name) {
			return true
		}
		if !more {
			return false
		}
	}
}
