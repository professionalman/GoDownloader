package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"downloader/internal/browserhost"
	"downloader/internal/buildinfo"
	"downloader/internal/updater"
)

// exitNotRunning is the exit code of a command for the running copy when no copy is running.
const exitNotRunning = 3

// runInformationCommand handles the arguments that do one thing and end without starting the application.
func runInformationCommand(args []string) (exitCode int, handled bool) {
	switch {
	// Native messaging host: a browser passes a download on.
	case browserhost.IsHostCall(args):
		return runBrowserHost(args), true

	// Update helper: installs a verified update after the application has closed (runs from a copy of the program).
	case len(args) >= 2 && args[0] == updater.HelperFlag:
		return runUpdateHelper(args[1]), true

	// Provenance: the binary's build identity (version, source commit, platform, configuration) as JSON, and
	// whether it gets its updates like a release. tools/release refuses to sign a build that does not.
	case slices.Contains(args, "--print-build-info"):
		out, _ := json.MarshalIndent(struct {
			buildinfo.Info
			ReleaseUpdates bool `json:"releaseUpdates"`
		}{buildinfo.Current(), updater.ReleaseUpdates()}, "", "  ")
		fmt.Println(string(out))
		return 0, true

	case slices.Contains(args, "--print-data-root"):
		cwd, _ := os.Getwd()
		dataRoot, err := ResolveDesktopDataRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return 1, true
		}
		fmt.Printf("CWD=%s\nDATA_ROOT=%s\n", cwd, dataRoot)
		return 0, true

	// Smoke test: verifies core runtime, deterministic data root, and shutdown.
	case slices.Contains(args, "--diagnostic-smoke"):
		if _, err := ResolveDesktopDataRoot(); err != nil {
			fmt.Fprintf(os.Stderr, "SMOKE_TEST_FAILED: data root: %v\n", err)
			return 1, true
		}
		if err := runDiagnosticSmoke(); err != nil {
			fmt.Fprintf(os.Stderr, "SMOKE_TEST_FAILED: %v\n", err)
			return 1, true
		}
		fmt.Println("SMOKE_TEST_SUCCESS: runtime initialized, data root resolved, background workers alive, clean shutdown")
		return 0, true

	case slices.Contains(args, "--print-single-instance-status"), slices.Contains(args, "--print-diagnostic-status"):
		dataRoot, err := ResolveDesktopDataRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return 1, true
		}
		data, err := os.ReadFile(filepath.Join(dataRoot, "single_instance_status.json"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: failed to read status: %v\n", err)
			return 1, true
		}
		fmt.Println(string(data))
		return 0, true
	}
	return 0, false
}

// commandArgument returns the argument that is meant for the running copy, such as --trigger-quit. The process that is
// started with it only passes it on.
func commandArgument(args []string) (command string, ok bool) {
	for _, arg := range args {
		if strings.HasPrefix(arg, "--trigger-") || strings.HasPrefix(arg, "--set-") {
			return arg, true
		}
	}
	return "", false
}

// handleSecondLaunch runs in the first copy when the program is started again: it carries out a command, or shows the
// window for a normal start.
func handleSecondLaunch(service *DesktopService, lifecycle *DesktopLifecycle, args []string, cwd string) {
	service.recordSecondLaunch(args, cwd)
	if command, ok := commandArgument(args); ok {
		runCommand(service, lifecycle, command)
		return
	}
	if !slices.Contains(args, "--background") {
		lifecycle.ShowMainWindow()
	}
}

func runCommand(service *DesktopService, lifecycle *DesktopLifecycle, command string) {
	var err error
	switch command {
	case "--trigger-quit":
		lifecycle.RequestQuit()
	case "--trigger-update":
		service.runTriggeredUpdate()
	case "--trigger-export-support-bundle":
		_, err = service.ExportSupportBundle()
	case "--set-close-to-tray=true", "--set-close-to-tray=false":
		_, err = service.SetCloseToTray(strings.HasSuffix(command, "=true"))
	case "--set-autostart=true", "--set-autostart=false":
		_, err = service.SetAutostart(strings.HasSuffix(command, "=true"))
	default:
		err = fmt.Errorf("unknown command")
	}
	if err != nil {
		log.Printf("Desktop: command %s: %v", command, err)
	}
}

// removeOldCommandFile deletes a command that version 0.9.2 or older left behind, so that nothing executes it later.
func removeOldCommandFile(dataRoot string) {
	_ = os.Remove(filepath.Join(dataRoot, "diagnostic_command.json"))
}
