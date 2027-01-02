package main

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"downloader/internal/app"
	"downloader/internal/browserhost"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// DesktopLifecycle coordinates desktop window close-to-tray and application shutdown.
type DesktopLifecycle struct {
	quitting       atomic.Bool
	trayConfigured atomic.Bool
	closeToTray    atomic.Bool
	trayShowCount  atomic.Int32
	trayQuitCount  atomic.Int32
	mu             sync.Mutex
	app            *app.App
	wailsApp       *application.App
	mainWindow     *application.WebviewWindow
	shutdownCount  int32
	trayHint       func() // shown the first time the window hides to the tray; nil when there is nothing to tell
	browserServer  *browserhost.Server
}

// NewDesktopLifecycle creates a new lifecycle coordinator.
func NewDesktopLifecycle() *DesktopLifecycle {
	l := &DesktopLifecycle{}
	l.closeToTray.Store(true)
	return l
}

// SetWailsContext registers the application, main window, and backend runtime references.
func (l *DesktopLifecycle) SetWailsContext(wailsApp *application.App, win *application.WebviewWindow, appInstance *app.App) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wailsApp = wailsApp
	l.mainWindow = win
	l.app = appInstance
}

// SetTrayConfigured records whether system tray configuration succeeded.
// NOTE (Wails v3.0.0-beta.23 Semantics): SystemTrayManager.New() creates in-memory descriptors
// and defers Shell_NotifyIcon(NIM_ADD) execution to App.Run(). Wails catches Shell_NotifyIcon failures
// internally as warnings and automatically handles re-registration via TaskbarCreated window messages.
// Therefore, trayConfigured represents host configuration readiness, while secondary single-instance
// launch provides the unconditional safety fallback to unhide and restore the window.
func (l *DesktopLifecycle) SetTrayConfigured(configured bool) {
	l.trayConfigured.Store(configured)
}

// IsTrayConfigured returns whether the system tray has been configured.
func (l *DesktopLifecycle) IsTrayConfigured() bool {
	return l.trayConfigured.Load()
}

// IsQuitting returns whether application exit has been requested.
func (l *DesktopLifecycle) IsQuitting() bool {
	return l.quitting.Load()
}

// RecordTrayShow increments the diagnostic counter for tray Show activations.
func (l *DesktopLifecycle) RecordTrayShow() {
	l.trayShowCount.Add(1)
}

// TrayShowCount returns the count of tray Show activations.
func (l *DesktopLifecycle) TrayShowCount() int {
	return int(l.trayShowCount.Load())
}

// RecordTrayQuit increments the diagnostic counter for tray Quit activations.
func (l *DesktopLifecycle) RecordTrayQuit() {
	l.trayQuitCount.Add(1)
}

// TrayQuitCount returns the count of tray Quit activations.
func (l *DesktopLifecycle) TrayQuitCount() int {
	return int(l.trayQuitCount.Load())
}

// SetCloseToTray configures whether closing the window hides it to tray instead of quitting.
func (l *DesktopLifecycle) SetCloseToTray(enabled bool) {
	l.closeToTray.Store(enabled)
}

// CloseToTray returns whether closing the window hides it to tray.
func (l *DesktopLifecycle) CloseToTray() bool {
	return l.closeToTray.Load()
}

// ShouldHideOnClose determines whether the window should hide to tray instead of closing.
// Pure decision logic:
// - If quitting: do not hide (allow real window close and process termination).
// - If tray is configured and closeToTray is enabled: hide (close-to-tray).
// - If tray is not configured or closeToTray is disabled: do not hide (allow normal close to prevent unreachable headless process).
func (l *DesktopLifecycle) ShouldHideOnClose() bool {
	return !l.quitting.Load() && l.trayConfigured.Load() && l.closeToTray.Load()
}

// SetTrayHint sets what tells the user, the first time the window hides to the tray, that GoDownloader keeps running.
func (l *DesktopLifecycle) SetTrayHint(show func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trayHint = show
}

// markQuitting makes closing windows really close, for an end that did not begin with RequestQuit.
func (l *DesktopLifecycle) markQuitting() {
	l.quitting.Store(true)
}

// HandleWindowClosing handles the Wails WindowClosing event.
func (l *DesktopLifecycle) HandleWindowClosing(e *application.WindowEvent, win *application.WebviewWindow) {
	if l.ShouldHideOnClose() {
		if e != nil {
			e.Cancel()
		}
		if win != nil {
			win.Hide()
		}
		l.mu.Lock()
		hint := l.trayHint
		l.trayHint = nil
		l.mu.Unlock()
		if hint != nil {
			go hint()
		}
		return
	}
	// Otherwise allow close to proceed normally
}

// ShowMainWindow shows and focuses the main application window.
func (l *DesktopLifecycle) ShowMainWindow() {
	l.mu.Lock()
	win := l.mainWindow
	l.mu.Unlock()

	showMainWindow(win)
}

// UserLooks reports whether the main window is in front of all others.
func (l *DesktopLifecycle) UserLooks() bool {
	l.mu.Lock()
	win := l.mainWindow
	l.mu.Unlock()
	return win != nil && win.IsFocused() && win.IsVisible() && !win.IsMinimised()
}

// Emit sends an event without data to the window.
func (l *DesktopLifecycle) Emit(name string) {
	l.mu.Lock()
	wailsApp := l.wailsApp
	l.mu.Unlock()
	if wailsApp != nil {
		wailsApp.Event.Emit(name)
	}
}

// showMainWindow brings a window to front. A maximised window stays maximised, which Restore would undo.
func showMainWindow(win *application.WebviewWindow) {
	if win != nil {
		win.Show()
		win.UnMinimise() // does nothing unless the window is minimised
		win.Focus()
	}
}

// ListenToBrowsers receives downloads from the browser extension until the application quits. GoDownloader works without.
func (l *DesktopLifecycle) ListenToBrowsers(dataRoot string, handle func(context.Context, browserhost.Request) browserhost.Response) {
	server, err := browserhost.Listen(dataRoot, handle)
	if err != nil {
		log.Printf("Desktop: downloads from browsers are not received: %v", err)
		return
	}
	l.mu.Lock()
	l.browserServer = server
	l.mu.Unlock()
	if l.IsQuitting() {
		server.Close()
	}
}

func (l *DesktopLifecycle) stopListeningToBrowsers() {
	l.mu.Lock()
	server := l.browserServer
	l.mu.Unlock()
	if server != nil {
		server.Close()
	}
}

// saveAndStop stops the core within the given time, for an end that Wails does not lead.
func (l *DesktopLifecycle) saveAndStop(ctx context.Context) error {
	l.markQuitting()
	l.mu.Lock()
	appInst := l.app
	l.mu.Unlock()
	if appInst == nil {
		return nil
	}
	return appInst.Shutdown(ctx)
}

// RequestQuit initiates orderly application shutdown exactly once.
func (l *DesktopLifecycle) RequestQuit() {
	if l.quitting.Swap(true) {
		// Already quitting; avoid duplicate shutdown sequence
		return
	}
	atomic.AddInt32(&l.shutdownCount, 1)
	log.Println("Desktop: Orderly quit initiated.")
	l.stopListeningToBrowsers() // from here on a click in the browser starts GoDownloader again

	l.mu.Lock()
	appInst := l.app
	wailsApp := l.wailsApp
	l.mu.Unlock()

	if appInst != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := appInst.Shutdown(ctx); err != nil {
			log.Printf("Desktop: App.Shutdown error: %v", err)
		}
	}
	if wailsApp != nil {
		wailsApp.Quit()
	}
}
