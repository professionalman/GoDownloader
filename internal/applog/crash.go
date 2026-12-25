package applog

import (
	"os"
	"path/filepath"
	"runtime/debug"
)

const (
	// CrashFileName receives the output of a Go crash of the running program. The Go runtime writes it, so it passes
	// through the redactor only at the next start.
	CrashFileName = "crash.log"
	// PreviousCrashFileName is the redacted output of the last crash.
	PreviousCrashFileName = "crash-last.log"
)

// CaptureCrashes makes the Go runtime write a crash of this process to dir/CrashFileName. A crash of an earlier run
// found there is moved, redacted, to dir/PreviousCrashFileName and reported as crashed.
func CaptureCrashes(dir string, redactor *Redactor) (crashed bool, err error) {
	path := filepath.Join(dir, CrashFileName)
	if output, readErr := os.ReadFile(path); readErr == nil && len(output) > 0 {
		crashed = true
		err = os.WriteFile(filepath.Join(dir, PreviousCrashFileName), []byte(redactor.Redact(string(output))), 0o600)
	}
	f, openErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if openErr != nil {
		return crashed, openErr
	}
	defer f.Close() // the runtime keeps its own handle
	if setErr := debug.SetCrashOutput(f, debug.CrashOptions{}); setErr != nil {
		return crashed, setErr
	}
	return crashed, err
}
