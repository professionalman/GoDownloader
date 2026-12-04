package updater

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"downloader/internal/runtimeguard"
)

// HelperFlag starts GoDownloader as the update helper: GoDownloader.exe --apply-update <plan.json>.
const HelperFlag = "--apply-update"

// Plan is what the application hands to the helper.
type Plan struct {
	FromVersion string    `json:"fromVersion"`
	ToVersion   string    `json:"toVersion"`
	Installer   string    `json:"installer"` // verified installer to run
	TargetExe   string    `json:"targetExe"` // the installed GoDownloader.exe
	DBPath      string    `json:"dbPath"`    // its runtime lock tells when the application has fully exited
	WaitPID     int       `json:"waitPid"`
	StateDir    string    `json:"stateDir"` // <data>/updates
	CreatedAt   time.Time `json:"createdAt"`
}

// Result is the outcome of an update, shown by the application after its next start.
type Result struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Outcome string    `json:"outcome"` // updated | rolled_back | failed
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}

// Outcomes.
const (
	OutcomeUpdated    = "updated"
	OutcomeRolledBack = "rolled_back"
	OutcomeFailed     = "failed"
)

// State files inside the updates directory.
const (
	planFile   = "plan.json"
	healthFile = "health.json"
	resultFile = "result.json"
)

// Helper applies a Plan. Its operations are fields so tests can replace them.
type Helper struct {
	Plan          Plan
	ExitTimeout   time.Duration
	HealthTimeout time.Duration
	Poll          time.Duration

	WaitExit     func(pid int, timeout time.Duration) error
	LockFree     func(dbPath string) bool
	RunInstaller func(path string) (int, error)
	StartApp     func(exe string) (int, error)
	StopApp      func(pid int)
}

// NewHelper returns a helper with the real operations.
func NewHelper(p Plan) *Helper {
	return &Helper{
		Plan: p, ExitTimeout: 2 * time.Minute, HealthTimeout: 2 * time.Minute, Poll: 500 * time.Millisecond,
		WaitExit: waitProcessExit,
		LockFree: func(dbPath string) bool {
			g, err := runtimeguard.Acquire(dbPath)
			if err != nil {
				return false
			}
			_ = g.Close()
			return true
		},
		RunInstaller: func(path string) (int, error) {
			cmd := exec.Command(path, "/S") // NSIS silent install into the existing location
			err := cmd.Run()
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode(), nil
			}
			if err != nil {
				return -1, err
			}
			return 0, nil
		},
		StartApp: func(exe string) (int, error) {
			cmd := exec.Command(exe)
			if err := cmd.Start(); err != nil {
				return 0, err
			}
			pid := cmd.Process.Pid
			_ = cmd.Process.Release()
			return pid, nil
		},
		StopApp: func(pid int) {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
				_, _ = p.Wait()
			}
		},
	}
}

// Run applies the plan and records the result. It always leaves one runnable GoDownloader started.
func (h *Helper) Run() Result {
	p := h.Plan
	res := Result{From: p.FromVersion, To: p.ToVersion, At: time.Now()}
	finish := func(outcome, reason string) Result {
		res.Outcome, res.Reason, res.At = outcome, reason, time.Now()
		_ = writeJSON(filepath.Join(p.StateDir, resultFile), res)
		_ = os.Remove(filepath.Join(p.StateDir, planFile))
		return res
	}

	// 1. The application must have exited and released its runtime lock (the installer refuses otherwise).
	if p.WaitPID > 0 {
		if err := h.WaitExit(p.WaitPID, h.ExitTimeout); err != nil {
			return finish(OutcomeFailed, "GoDownloader did not close: "+err.Error())
		}
	}
	if !h.waitFor(func() bool { return h.LockFree(p.DBPath) }, h.ExitTimeout) {
		_, _ = h.StartApp(p.TargetExe)
		return finish(OutcomeFailed, "GoDownloader's data is still in use; the update was not installed")
	}

	// 2. Keep the installed program so a failed update can be undone.
	backup := filepath.Join(p.StateDir, "rollback", filepath.Base(p.TargetExe))
	if err := copyFile(p.TargetExe, backup); err != nil {
		_, _ = h.StartApp(p.TargetExe)
		return finish(OutcomeFailed, "could not back up the installed program: "+err.Error())
	}
	restore := func(reason string) Result {
		if err := copyFile(backup, p.TargetExe); err != nil {
			return finish(OutcomeFailed, reason+"; restoring the previous version also failed: "+err.Error())
		}
		_, _ = h.StartApp(p.TargetExe)
		return finish(OutcomeRolledBack, reason)
	}

	// 3. Install silently.
	_ = os.Remove(filepath.Join(p.StateDir, healthFile))
	code, err := h.RunInstaller(p.Installer)
	if err != nil {
		return restore("the installer could not be started: " + err.Error())
	}
	if code != 0 {
		return restore(fmt.Sprintf("the installer failed (exit code %d)", code))
	}

	// 4. The new version must report a healthy start; otherwise the previous version comes back.
	pid, err := h.StartApp(p.TargetExe)
	if err != nil {
		return restore("the new version could not be started: " + err.Error())
	}
	healthy := h.waitFor(func() bool { return ReadHealth(p.StateDir) == p.ToVersion }, h.HealthTimeout)
	if !healthy {
		h.StopApp(pid)
		_ = h.waitFor(func() bool { return h.LockFree(p.DBPath) }, 30*time.Second)
		return restore("the new version did not start correctly")
	}
	return finish(OutcomeUpdated, "")
}

func (h *Helper) waitFor(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(h.Poll)
	}
}

// RunHelperFromFile is the entry point of HelperFlag.
func RunHelperFromFile(planPath string) (Result, error) {
	var p Plan
	data, err := os.ReadFile(planPath)
	if err != nil {
		return Result{}, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return Result{}, err
	}
	if p.TargetExe == "" || p.Installer == "" || p.StateDir == "" {
		return Result{}, errors.New("incomplete update plan")
	}
	return NewHelper(p).Run(), nil
}

// MarkHealthy is called by the application once it has started successfully; an update in progress waits for it.
func MarkHealthy(stateDir, version string) {
	if _, err := os.Stat(filepath.Join(stateDir, planFile)); err != nil {
		return // no update waiting for a health report
	}
	_ = writeJSON(filepath.Join(stateDir, healthFile), map[string]string{"version": version})
}

// ReadHealth returns the version that last reported a healthy start ("" when none).
func ReadHealth(stateDir string) string {
	var v struct {
		Version string `json:"version"`
	}
	data, err := os.ReadFile(filepath.Join(stateDir, healthFile))
	if err != nil || json.Unmarshal(data, &v) != nil {
		return ""
	}
	return v.Version
}

// LastResult returns the most recent update result, if any.
func LastResult(stateDir string) *Result {
	var r Result
	data, err := os.ReadFile(filepath.Join(stateDir, resultFile))
	if err != nil || json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	_ = os.Remove(dst) // Windows rename does not replace an existing file
	return os.Rename(tmp, dst)
}

// waitProcessExit waits for an arbitrary process (not necessarily a child) to exit.
func waitProcessExit(pid int, timeout time.Duration) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil // already gone
	}
	done := make(chan struct{})
	go func() {
		_, _ = p.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("process %d still running after %s", pid, timeout)
	}
}
