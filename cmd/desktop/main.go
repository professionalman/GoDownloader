package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"downloader/build"
	"downloader/internal/browserhost"
	"downloader/internal/config"
	"downloader/web"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"
)

var globalCoreInitCount int64

// singleInstanceID makes a second start pass its arguments to the first one. Tests use their own.
var singleInstanceID = "com.godownloader.desktop.app"

const trayHintText = "GoDownloader is still running. Closing the window keeps it next to the clock so downloads continue. " +
	"To close it completely, right-click its icon there and choose Quit. You can change this in Settings > General."

// quietArgument starts GoDownloader without a message when that fails, for a download it could only have taken over from a
// browser.
const quietArgument = "--quiet"

func main() {
	args := os.Args[1:]
	if code, handled := runInformationCommand(args); handled {
		os.Exit(code)
	}
	os.Exit(runDesktop(args))
}

// newWailsApp creates the Wails application, or ends the process when another copy is running: that copy then gets the
// arguments of this one. running is set once a second start can be answered.
func newWailsApp(lifecycle *DesktopLifecycle, wailsErrs *wailsErrors, running *atomic.Pointer[DesktopService]) *application.App {
	return application.New(application.Options{
		Name:        "GoDownloader",
		Description: "GoDownloader download manager",
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(web.Assets),
		},
		ErrorHandler: wailsErrs.handleError,
		PanicHandler: func(details *application.PanicDetails) { wailsErrs.handlePanic(details, os.Exit) },
		Windows: application.WindowsOptions{
			WndProcInterceptor: sessionEndInterceptor(lifecycle.saveAndStop, os.Exit),
		},
		// Runs before Wails closes the windows, whatever made it quit.
		OnShutdown: lifecycle.markQuitting,
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: singleInstanceID,
			ExitCode: 0,
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				// In the background: Wails hands over one start at a time and blocks the window thread when they pile up.
				if service := running.Load(); service != nil {
					go handleSecondLaunch(service, lifecycle, data.Args, data.WorkingDir)
				}
			},
		},
	})
}

// runDesktop runs the application until it is closed and returns the exit code of the process.
func runDesktop(args []string) int {
	startBackground := slices.Contains(args, "--background")
	tell, ask := showErrorMessage, askYesNo
	if slices.Contains(args, quietArgument) {
		tell = func(string, string) {}
		ask = func(string, string) bool { return false }
	}
	lifecycle := NewDesktopLifecycle()
	wailsErrs := newWailsErrors(lifecycle.IsQuitting, lifecycle.saveAndStop, showErrorMessage)
	var running atomic.Pointer[DesktopService]

	// =========================================================================
	// SINGLE-INSTANCE ESTABLISHMENT BEFORE CORE RUNTIME
	// Any secondary process exits cleanly with code 0 inside application.New.
	// Secondary processes NEVER reach app.New, app.Start, or DB initialization!
	// =========================================================================
	wailsApp := newWailsApp(lifecycle, wailsErrs, &running)

	// =========================================================================
	// PRIMARY PROCESS EXECUTION BEYOND THIS POINT
	// =========================================================================
	if _, ok := commandArgument(args); ok {
		return exitNotRunning // the command was for a running copy, and there is none
	}

	// Persistent, redacted diagnostic log (primary process only: a secondary launch never reaches this point, so it
	// cannot rotate the running instance's file). Set before the WebView2 gate so a refused start is recorded too.
	logRedactor := setupDesktopLog()

	// The window needs the WebView2 Runtime. Without it Wails only logs an error and shows no window, while the tray
	// and background runtime would keep running as if healthy — so refuse to start before the core exists.
	if proceed, msg := webView2StartupDecision(detectWebView2()); !proceed {
		log.Println("Desktop: Microsoft Edge WebView2 Runtime not usable; startup aborted before the core runtime.")
		if !slices.Contains(args, quietArgument) {
			showWebView2MissingError(msg)
		}
		return 1
	}

	atomic.AddInt64(&globalCoreInitCount, 1)

	dataRoot, err := ResolveDesktopDataRoot()
	if err != nil {
		return reportStartFailure(err, tell)
	}
	removeOldCommandFile(dataRoot)

	dbPath := filepath.Join(dataRoot, "downloader.db")
	cfg := config.New()
	if logRedactor != nil {
		logRedactor.RegisterSecret(cfg.Aria2Secret)
		logRedactor.RegisterSecret(cfg.QBitPassword)
	}
	downloadDir, newUser := chooseDownloadDir(dataRoot, dbPath, userDownloadsFolder)
	cfg.DownloadDir = downloadDir
	cfg.DataDir = filepath.Join(dataRoot, "data")

	// The core's background workers live for the whole process (until Quit), not just for initialization.
	core, err := startCore(cfg, dbPath, ask)
	if err != nil {
		return reportStartFailure(err, tell)
	}
	appInstance := core.App()

	// Load persisted close-to-tray preference into desktop lifecycle coordinator
	if st := appInstance.Settings(); st != nil {
		if ctt, err := st.GetCloseToTray(context.Background()); err == nil {
			lifecycle.SetCloseToTray(ctt)
		}
		if newUser {
			if err := st.AdoptDefaultDownloadDirectory(context.Background(), downloadDir); err != nil {
				log.Printf("Desktop: the download folder was not stored: %v", err)
			}
		}
		if shown, err := st.TrayHintShown(context.Background()); err == nil && !shown {
			lifecycle.SetTrayHint(func() {
				if err := st.SetTrayHintShown(context.Background()); err != nil {
					log.Printf("Desktop: the first-close hint was not stored: %v", err)
				}
				showInfoMessage("GoDownloader", trayHintText)
			})
		}
	}

	service := NewDesktopService(appInstance, dataRoot)
	service.setLifecycle(lifecycle)
	service.awake = keepAwakeForDownloads(appInstance)
	service.shutdown = newShutdownPlanner(appInstance, lifecycle)
	service.notifier = notifyAboutDownloads(appInstance, dataRoot, lifecycle, service.ShowJobFile)
	service.updates = newUpdateService(dataRoot, dbPath, lifecycle.RequestQuit)
	go service.updates.Run(context.Background(), time.Minute, 24*time.Hour) // notify only; installing needs a click
	if self, err := os.Executable(); err == nil {
		service.browsers = browserhost.NewIntegration(dataRoot, self, browserhost.UserRegistry{})
		if err := service.browsers.Repair(); err != nil {
			log.Printf("Desktop: the files for the browser extension were not renewed: %v", err)
		}
	}
	wailsApp.RegisterService(application.NewService(service))

	// Wire application event bus to Wails native events
	eventCh := appInstance.EventBus().Subscribe()
	go func() {
		for ev := range eventCh {
			wailsApp.Event.Emit("godownloader.event", ev)
		}
	}()

	windowWidth, windowHeight := windowSize(primaryWorkArea())
	mainWindow := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:   "main",
		Title:  "GoDownloader",
		Width:  windowWidth,
		Height: windowHeight,
		URL:    "/desktop.html",
		Hidden: startBackground,
	})

	lifecycle.SetWailsContext(wailsApp, mainWindow, appInstance)
	service.setWailsContext(wailsApp, mainWindow)
	running.Store(service)

	mainWindow.OnWindowEvent(events.Common.WindowRuntimeReady, func(*application.WindowEvent) { wailsErrs.started.Store(true) })

	// Not before the application runs: a request may show the window.
	wailsApp.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		lifecycle.ListenToBrowsers(dataRoot, service.answerBrowser)
	})

	// Intercept window close to keep background backend running (Close-to-tray)
	mainWindow.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		lifecycle.HandleWindowClosing(e, mainWindow)
	})

	// Initialize system tray
	var tray *application.SystemTray
	if wailsApp.SystemTray != nil {
		tray = wailsApp.SystemTray.New()
	}
	if tray != nil {
		tray.SetLabel("GoDownloader")
		tray.SetTooltip("GoDownloader")

		var iconBytes []byte
		if len(build.WindowsIcon) > 0 {
			iconBytes = build.WindowsIcon
		} else if len(build.AppIcon) > 0 {
			iconBytes = build.AppIcon
		} else if len(icons.SystrayLight) > 0 {
			iconBytes = icons.SystrayLight
		}
		if len(iconBytes) > 0 {
			tray.SetIcon(iconBytes)
		}

		trayMenu := wailsApp.NewMenu()
		trayMenu.Add("Show GoDownloader").OnClick(func(ctx *application.Context) {
			lifecycle.RecordTrayShow()
			if service != nil {
				service.recordTrayShow()
			}
			showMainWindow(mainWindow)
		})
		trayMenu.AddSeparator()
		trayMenu.Add("Quit GoDownloader").OnClick(func(ctx *application.Context) {
			lifecycle.RecordTrayQuit()
			if service != nil {
				service.recordTrayQuit()
			}
			lifecycle.RequestQuit()
		})
		tray.SetMenu(trayMenu)

		tray.OnClick(func() {
			lifecycle.RecordTrayShow()
			if service != nil {
				service.recordTrayShow()
			}
			showMainWindow(mainWindow)
		})

		lifecycle.SetTrayConfigured(true)
		log.Println("Desktop: System tray configured successfully.")
	} else {
		lifecycle.SetTrayConfigured(false)
		if startBackground {
			log.Println("Desktop: System tray configuration failed; showing main window as fallback.")
			showMainWindow(mainWindow)
		}
		log.Println("Desktop: WARNING - System tray configuration failed, close-to-tray disabled.")
	}

	runErr := wailsApp.Run()
	lifecycle.stopListeningToBrowsers()

	// Shutdown application runtime upon exit (idempotent with the tray Quit path) and end the worker lifetime.
	_ = core.Shutdown(5 * time.Second)
	service.notifier.Close()

	if runErr != nil {
		return reportStartFailure(runErr, showErrorMessage)
	}
	return 0
}
