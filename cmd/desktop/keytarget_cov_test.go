package main

import (
	"fmt"
	"os"
	"testing"
	"time"

	"downloader/internal/securestore"
)

const testChildEnv = "GODOWNLOADER_TEST_CHILD"

var testChild = func(mode string) int { panic("unknown child process " + mode) }

// TestMain points the master-key lookup at a per-run, test-only credential target. Without it every app.New in this
// package reads (or, on a machine without one, creates) the user's real "GoDownloader/MasterKey" entry in the Windows
// Credential Manager. The test credential is deleted when the run ends.
//
// Tests that need a second process start the test binary again; that process runs testChild and no tests.
func TestMain(m *testing.M) {
	if mode := os.Getenv(testChildEnv); mode != "" {
		os.Exit(testChild(mode))
	}
	target := fmt.Sprintf("GoDownloader/Test/cmd-desktop-%d-%d", os.Getpid(), time.Now().UnixNano())
	_ = os.Setenv("GODOWNLOADER_KEY_TARGET", target)
	code := m.Run()
	_ = securestore.NewDefaultKeyProvider().DeleteKey(target)
	os.Exit(code)
}
