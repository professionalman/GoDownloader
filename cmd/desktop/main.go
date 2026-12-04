package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"downloader/build"
	"downloader/internal/app"
	"downloader/internal/buildinfo"
	"downloader/internal/config"
	"downloader/internal/updater"
	"downloader/web"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"
)

var globalCoreInitCount int64

func main() {
	// Provenance flag: print the binary's build identity (version, source commit, platform, configuration) as JSON.
	for _, arg := range os.Args[1:] {
		if arg == "--print-build-info" {
			out, _ := json.MarshalIndent(buildinfo.Current(), "", "  ")
			fmt.Println(string(out))
			return
		}
	}

	// Update helper: installs a verified update after the application has closed (runs from a copy of the program).
	if len(os.Args) >= 3 && os.Args[1] == updater.HelperFlag {
		os.Exit(runUpdateHelper(os.Args[2]))
	}

	// Diagnostic flag: print CWD and resolved DATA_ROOT for verification
	for _, arg := range os.Args[1:] {
		if arg == "--print-data-root" {
			cwd, _ := os.Getwd()
			dataRoot, err := ResolveDesktopDataRoot()
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("CWD=%s\nDATA_ROOT=%s\n", cwd, dataRoot)
			return
		}
	}

	// Diagnostic smoke test: verifies core runtime, deterministic data root, and shutdown
	for _, arg := range os.Args[1:] {
		if arg == "--diagnostic-smoke" {
			if _, err := ResolveDesktopDataRoot(); err != nil {
				fmt.Fprintf(os.Stderr, "SMOKE_TEST_FAILED: data root: %v\n", err)
				os.Exit(1)
			}
			if err := runDiagnosticSmoke(); err != nil {
				fmt.Fprintf(os.Stderr, "SMOKE_TEST_FAILED: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("SMOKE_TEST_SUCCESS: runtime initialized, data root resolved, background workers alive, clean shutdown")
			return
		}
	}

	// Diagnostic flag: print single instance status for runtime verification
	for _, arg := range os.Args[1:] {
		if arg == "--print-single-instance-status" || arg == "--print-diagnostic-status" {
			dataRoot, err := ResolveDesktopDataRoot()
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
				os.Exit(1)
			}
			statusPath := filepath.Join(dataRoot, "single_instance_status.json")
			data, err := os.ReadFile(statusPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: failed to read status: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(string(data))
			return
		}
	}

	// Diagnostic IPC command dispatcher for headless test triggers
	for _, arg := range os.Args[1:] {
		if arg == "--trigger-reload" || strings.HasPrefix(arg, "--emit-diagnostic-event=") || arg == "--trigger-quit" || arg == "--trigger-update" ||
			strings.HasPrefix(arg, "--set-close-to-tray=") || strings.HasPrefix(arg, "--set-autostart=") {
			dataRoot, err := ResolveDesktopDataRoot()
			if err == nil {
				cwd, _ := os.Getwd()
				cmdFile := filepath.Join(dataRoot, "diagnostic_command.json")
				payload := map[string]any{
					"args": os.Args[1:],
					"cwd":  cwd,
				}
				data, _ := json.Marshal(payload)
				_ = os.WriteFile(cmdFile, data, 0644)
			}
			return
		}
	}

	var startBackground bool
	for _, arg := range os.Args[1:] {
		if arg == "--background" {
			startBackground = true
			break
		}
	}

	var secondLaunchHandler func(data application.SecondInstanceData)
	var mainWindow *application.WebviewWindow
	lifecycle := NewDesktopLifecycle()

	// =========================================================================
	// SINGLE-INSTANCE ESTABLISHMENT BEFORE CORE RUNTIME
	// Any secondary process exits cleanly with code 0 inside application.New.
	// Secondary processes NEVER reach app.New, app.Start, or DB initialization!
	// =========================================================================
	wailsApp := application.New(application.Options{
		Name:        "GoDownloader",
		Description: "GoDownloader Windows Desktop Technical Preview",
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(web.Assets),
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.godownloader.desktop.app",
			ExitCode: 0,
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				if secondLaunchHandler != nil {
					secondLaunchHandler(data)
				}
				hasBg := false
				for _, arg := range data.Args {
					if arg == "--background" || strings.HasPrefix(arg, "--set-") || strings.HasPrefix(arg, "--trigger-") || strings.HasPrefix(arg, "--emit-") {
						hasBg = true
						break
					}
				}
				if !hasBg {
					showMainWindow(mainWindow)
				}
			},
		},
	})

	// =========================================================================
	// PRIMARY PROCESS EXECUTION BEYOND THIS POINT
	// =========================================================================

	// Persistent, redacted diagnostic log (primary process only: a secondary launch never reaches this point, so it
	// cannot rotate the running instance's file). Set before the WebView2 gate so a refused start is recorded too.
	logRedactor := setupDesktopLog()

	// The window needs the WebView2 Runtime. Without it Wails only logs an error and shows no window, while the tray
	// and background runtime would keep running as if healthy — so refuse to start before the core exists.
	if proceed, msg := webView2StartupDecision(detectWebView2()); !proceed {
		log.Println("Desktop: Microsoft Edge WebView2 Runtime not usable; startup aborted before the core runtime.")
		showWebView2MissingError(msg)
		os.Exit(1)
	}

	atomic.AddInt64(&globalCoreInitCount, 1)

	dataRoot, err := ResolveDesktopDataRoot()
	if err != nil {
		log.Fatalf("Fatal: failed to resolve desktop data root: %v", err)
	}

	dbPath := filepath.Join(dataRoot, "downloader.db")
	cfg := config.New()
	if logRedactor != nil {
		logRedactor.RegisterSecret(cfg.Aria2Secret)
		logRedactor.RegisterSecret(cfg.QBitPassword)
	}
	cfg.DownloadDir = filepath.Join(dataRoot, "downloads")
	cfg.DataDir = filepath.Join(dataRoot, "data")

	// The core's background workers live for the whole process (until Quit), not just for initialization.
	core, err := startDesktopCore(cfg, dbPath)
	if err != nil {
		if errors.Is(err, app.ErrRuntimeAlreadyOwned) {
			showNativeCollisionError()
			os.Exit(1)
		}
		log.Fatalf("Fatal: failed to start application core: %v", err)
	}
	appInstance := core.App()

	// Load persisted close-to-tray preference into desktop lifecycle coordinator
	if st := appInstance.Settings(); st != nil {
		if ctt, err := st.GetCloseToTray(context.Background()); err == nil {
			lifecycle.SetCloseToTray(ctt)
		}
	}

	service := NewDesktopService(appInstance, dataRoot)
	service.setLifecycle(lifecycle)
	service.updates = newUpdateService(dataRoot, dbPath, lifecycle.RequestQuit)
	go service.updates.Run(context.Background(), time.Minute, 24*time.Hour) // notify only; installing needs a click
	wailsApp.RegisterService(application.NewService(service))

	secondLaunchHandler = func(data application.SecondInstanceData) {
		service.recordSecondLaunch(data.Args, data.WorkingDir)
		for _, arg := range data.Args {
			if arg == "--trigger-quit" {
				lifecycle.RequestQuit()
				return
			}
			if arg == "--trigger-update" {
				go service.runTriggeredUpdate()
				return
			}
			if arg == "--trigger-reload" {
				service.ReloadMainWindow()
				return
			}
			if strings.HasPrefix(arg, "--emit-diagnostic-event=") {
				token := strings.TrimPrefix(arg, "--emit-diagnostic-event=")
				service.EmitDiagnosticEvent(token)
				return
			}
			if arg == "--set-close-to-tray=false" {
				_, _ = service.SetCloseToTray(false)
				return
			}
			if arg == "--set-close-to-tray=true" {
				_, _ = service.SetCloseToTray(true)
				return
			}
			if arg == "--set-autostart=true" {
				_, _ = service.SetAutostart(true)
				return
			}
			if arg == "--set-autostart=false" {
				_, _ = service.SetAutostart(false)
				return
			}
			if arg == "--test-dialog" {
				go service.ShowNativeDialog("GoDownloader Verification", "Native dialog verification message")
				return
			}
			if arg == "--trigger-export-support-bundle" {
				go func() {
					_, _ = service.ExportSupportBundle()
				}()
				return
			}
		}
	}

	// Listen for diagnostic commands in background
	go func() {
		cmdFile := filepath.Join(dataRoot, "diagnostic_command.json")
		for {
			time.Sleep(50 * time.Millisecond)
			data, err := os.ReadFile(cmdFile)
			if err == nil && len(data) > 0 {
				_ = os.Remove(cmdFile)
				var payload struct {
					Args []string `json:"args"`
					Cwd  string   `json:"cwd"`
				}
				if json.Unmarshal(data, &payload) == nil {
					service.recordSecondLaunch(payload.Args, payload.Cwd)
					for _, arg := range payload.Args {
						if arg == "--trigger-quit" {
							lifecycle.RequestQuit()
							break
						}
						if arg == "--trigger-update" {
							go service.runTriggeredUpdate()
							break
						}
						if arg == "--trigger-reload" {
							service.ReloadMainWindow()
							break
						}
						if strings.HasPrefix(arg, "--emit-diagnostic-event=") {
							token := strings.TrimPrefix(arg, "--emit-diagnostic-event=")
							service.EmitDiagnosticEvent(token)
							break
						}
						if arg == "--set-close-to-tray=false" {
							_, _ = service.SetCloseToTray(false)
							break
						}
						if arg == "--set-close-to-tray=true" {
							_, _ = service.SetCloseToTray(true)
							break
						}
						if arg == "--set-autostart=true" {
							_, _ = service.SetAutostart(true)
							break
						}
						if arg == "--set-autostart=false" {
							_, _ = service.SetAutostart(false)
							break
						}
						if arg == "--trigger-export-support-bundle" {
							go func() {
								_, _ = service.ExportSupportBundle()
							}()
							break
						}
					}
				}
			}
		}
	}()

	// Wire application event bus to Wails native events
	eventCh := appInstance.EventBus().Subscribe()
	go func() {
		for ev := range eventCh {
			wailsApp.Event.Emit("godownloader.event", ev)
		}
	}()

	mainWindow = wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:   "main",
		Title:  "GoDownloader",
		Width:  1200,
		Height: 800,
		URL:    "/desktop.html",
		Hidden: startBackground,
	})

	lifecycle.SetWailsContext(wailsApp, mainWindow, appInstance)
	service.setWailsContext(wailsApp, mainWindow)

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

	// Shutdown application runtime upon exit (idempotent with the tray Quit path) and end the worker lifetime.
	_ = core.Shutdown(5 * time.Second)

	if runErr != nil {
		log.Fatalf("Desktop application terminated with error: %v", runErr)
	}
}
