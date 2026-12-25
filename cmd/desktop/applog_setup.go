package main

import (
	"log"
	"os"
	"path/filepath"

	"downloader/internal/applog"
	"downloader/internal/buildinfo"
)

// desktopLogFile is the open log file (nil when file logging is off); the process keeps it open until exit.
var desktopLogFile *applog.RotatingFile

// setupDesktopLog routes the standard logger to %APPDATA%\GoDownloader\logs\godownloader.log (5 MB, two rotated
// files) through the redacting writer, keeping stderr as a second (also redacted) destination. It returns the
// redactor so secrets read later from configuration can be registered, or nil when file logging is off or the
// file cannot be opened (logging then stays on stderr only and startup continues).
func setupDesktopLog() *applog.Redactor {
	if applog.Disabled() {
		return nil
	}
	dataRoot, err := ResolveDesktopDataRoot()
	if err != nil {
		log.Printf("Desktop: log file disabled: %v", err)
		return nil
	}
	home, _ := os.UserHomeDir()
	redactor := applog.NewRedactor(home)
	// Secrets known from the environment are redacted from the first line on (config.New reads the same variables).
	redactor.RegisterSecret(os.Getenv("ARIA2_SECRET"))
	redactor.RegisterSecret(os.Getenv("QBIT_PASSWORD"))
	file, err := applog.OpenRotatingFile(filepath.Join(dataRoot, "logs"), applog.DefaultMaxBytes, applog.DefaultKeep, redactor)
	if err != nil {
		log.Printf("Desktop: log file disabled: %v", err)
		return nil
	}
	desktopLogFile = file
	log.SetOutput(applog.Tee(file, os.Stderr))
	info := buildinfo.Current()
	log.Printf("Desktop: GoDownloader %s (commit %s, %s) starting; pid %d", info.Version, info.Commit, info.Configuration, os.Getpid())
	crashed, err := applog.CaptureCrashes(filepath.Dir(file.Path()), redactor)
	if err != nil {
		log.Printf("Desktop: crash details are not recorded: %v", err)
	}
	if crashed {
		log.Printf("Desktop: the previous run crashed; the details are in %s next to this log", applog.PreviousCrashFileName)
	}
	return redactor
}
