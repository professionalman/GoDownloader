package updater

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestMain lets the test binary play a program that the helper starts (see runNewVersion).
func TestMain(m *testing.M) {
	switch os.Getenv("UPDATER_TEST_PROGRAM") {
	case "message": // a start error whose message nobody closes
		time.Sleep(time.Hour)
	case "exit":
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func planned(t *testing.T, s *Service, p Plan, age time.Duration) string {
	t.Helper()
	path := filepath.Join(s.stateDir, planFile)
	p.CreatedAt = time.Now().Add(-age)
	if err := writeJSON(path, p); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, p.CreatedAt, p.CreatedAt); err != nil {
		t.Fatal(err)
	}
	return path
}

// The PC loses power or the helper is ended in the middle of an update. The next start tells how it ended.
func TestInterruptedUpdateIsFinishedAtTheNextStart(t *testing.T) {
	for name, tc := range map[string]struct {
		running, outcome, reason string
	}{
		"before the program was replaced": {"0.9.3", OutcomeFailed, "the update was interrupted; GoDownloader 0.9.3 is still installed"},
		"after the program was replaced":  {"0.9.4", OutcomeUpdated, ""},
	} {
		t.Run(name, func(t *testing.T) {
			pub, _ := testKey(t)
			s := newService(t, newFakeGitHub(t), pub, tc.running)
			plan := Plan{FromVersion: "0.9.3", ToVersion: "0.9.4"}

			path := planned(t, s, plan, time.Minute)
			s.finishInterrupted(false)
			if _, err := os.Stat(path); err != nil || s.Status().LastResult != nil {
				t.Fatal("the plan of a helper that may still be at work was removed")
			}

			planned(t, s, plan, 16*time.Minute)
			s.finishInterrupted(false)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("the old plan is still there")
			}
			r := s.Status().LastResult
			if r == nil || r.Outcome != tc.outcome || r.Reason != tc.reason || r.From != "0.9.3" || r.To != "0.9.4" {
				t.Fatalf("result %+v", r)
			}
		})
	}
}

func TestInterruptedPlanWithoutAnswer(t *testing.T) {
	pub, _ := testKey(t)
	s := newService(t, newFakeGitHub(t), pub, "0.9.3")

	// The helper had already told the outcome.
	path := planned(t, s, Plan{FromVersion: "0.9.3", ToVersion: "0.9.4"}, time.Hour)
	told := Result{From: "0.9.3", To: "0.9.4", Outcome: OutcomeRolledBack, Reason: "the installer failed (exit code 4)", At: time.Now().Add(-59 * time.Minute)}
	if err := writeJSON(filepath.Join(s.stateDir, resultFile), told); err != nil {
		t.Fatal(err)
	}
	s.finishInterrupted(false)
	if r := s.Status().LastResult; r == nil || r.Outcome != OutcomeRolledBack || r.Reason != told.Reason {
		t.Fatalf("the result of the helper was replaced: %+v", r)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the plan is still there")
	}

	// A power cut can leave a file of zeros.
	planned(t, s, Plan{}, time.Hour)
	if err := os.WriteFile(path, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(path, old, old)
	s.finishInterrupted(false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("an unreadable plan stays for ever")
	}
}

// Started soon after the interruption, the plan is still young; it is looked at once more later.
func TestInterruptedUpdateIsFinishedWhileRunning(t *testing.T) {
	pub, _ := testKey(t)
	s := newService(t, newFakeGitHub(t), pub, "0.9.3")
	s.planMaxAge = 500 * time.Millisecond
	path := planned(t, s, Plan{FromVersion: "0.9.3", ToVersion: "0.9.4"}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx, time.Hour, time.Hour); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the plan was not removed while the application runs")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r := s.Status().LastResult; r == nil || r.Outcome != OutcomeFailed {
		t.Fatalf("result %+v", r)
	}
}

// The version that is being updated to must prove that its page works; nothing before that counts.
func TestHealthIsReportedOnlyWhenAsked(t *testing.T) {
	pub, _ := testKey(t)
	s := newService(t, newFakeGitHub(t), pub, "0.9.4")
	planned(t, s, Plan{FromVersion: "0.9.3", ToVersion: "0.9.4"}, 0)
	if v := ReadHealth(s.stateDir); v != "" {
		t.Fatalf("creating the service already reported %q", v)
	}
	s.ReportHealthy()
	s.ReportHealthy()
	if v := ReadHealth(s.stateDir); v != "0.9.4" {
		t.Fatalf("health %q", v)
	}
}

// The PC slept during the update, so the plan looks old although the helper still waits for the health report.
func TestUpdateSurvivesSleepOfThePC(t *testing.T) {
	pub, _ := testKey(t)
	e := newHelperEnv(t, 0, false)
	e.h.HealthTimeout = 30 * time.Second
	s := newService(t, newFakeGitHub(t), pub, "0.9.2")
	s.stateDir = e.state
	planned(t, s, e.h.Plan, 20*time.Minute)
	e.h.StartApp = func(string) (int, <-chan int, error) {
		s.finishInterrupted(true) // the new version starts, and its page loads later
		s.ReportHealthy()
		return 1, nil, nil
	}
	if res := e.h.Run(); res.Outcome != OutcomeUpdated {
		t.Fatalf("%+v", res)
	}
}

// A replacement that does not finish keeps the old file. The new one is held open, as a virus scanner does: this stops
// replaceFile right before its last step, like a power cut there.
func TestUnfinishedReplacementKeepsTheOldFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "new.exe"), filepath.Join(dir, "GoDownloader.exe")
	for path, content := range map[string]string{src: "new", dst: "old", dst + ".tmp": ""} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, held := range []string{dst + ".tmp", dst} {
		open, err := os.Open(held)
		if err != nil {
			t.Fatal(err)
		}
		copyErr := copyFile(src, dst)
		open.Close()
		b, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("no program left: %v", err)
		}
		if runtime.GOOS == "windows" && (copyErr == nil || string(b) != "old") { // other systems replace open files
			t.Fatalf("content %q after %v", b, copyErr)
		}
	}
	if err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Fatalf("content %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestHelperWaitsForAProgramThatIsStillInUse(t *testing.T) {
	e := newHelperEnv(t, 0, false)
	e.h.FileTimeout = 30 * time.Second
	var open *os.File
	e.h.StopApp = func(int) {
		open, _ = os.Open(e.target) // a virus scanner looks at the file when the process ends
		time.AfterFunc(300*time.Millisecond, func() { open.Close() })
	}
	if res := e.h.Run(); res.Outcome != OutcomeRolledBack {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(e.target); string(b) != "version 0.9.1" {
		t.Fatalf("target %q", b)
	}
}

// An installer that refuses leaves the program alone, and so does the helper: another start may be using it already.
func TestHelperLeavesAnUntouchedProgramAlone(t *testing.T) {
	e := newHelperEnv(t, 0, true)
	leftover := e.target + ".new"
	e.h.RunInstaller = func(string) (int, error) { return 4, os.WriteFile(leftover, []byte("half"), 0o644) }
	before, _ := os.Stat(e.target)
	time.Sleep(20 * time.Millisecond) // so that a rewrite would change the time of the file
	res := e.h.Run()
	after, err := os.Stat(e.target)
	if res.Outcome != OutcomeRolledBack || err != nil || !after.ModTime().Equal(before.ModTime()) || len(e.started) != 1 {
		t.Fatalf("%+v rewritten=%v started=%v", res, !after.ModTime().Equal(before.ModTime()), e.started)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatal("the half-written new program was left behind")
	}
}

// runNewVersion lets the helper start a real process as the new version. The process is this test binary.
func runNewVersion(t *testing.T, program string, limit time.Duration) (res Result, took time.Duration, stopped bool) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e := newHelperEnv(t, 0, false)
	e.h.HealthTimeout = limit
	actual := NewHelper(e.h.Plan)
	fakeStart := e.h.StartApp
	e.h.StartApp = func(exe string) (int, <-chan int, error) {
		if b, _ := os.ReadFile(exe); string(b) != "version 0.9.2" {
			return fakeStart(exe)
		}
		return actual.StartApp(self)
	}
	e.h.StopApp = func(pid int) { stopped = true; actual.StopApp(pid) }
	t.Setenv("UPDATER_TEST_PROGRAM", program)
	start := time.Now()
	res = e.h.Run()
	if b, _ := os.ReadFile(e.target); string(b) != "version 0.9.1" || len(e.started) != 1 {
		t.Fatalf("the previous version is not back: %q, started %v", b, e.started)
	}
	return res, time.Since(start), stopped
}

func TestHelperDoesNotWaitForAClickOnAStartError(t *testing.T) {
	res, _, stopped := runNewVersion(t, "message", 500*time.Millisecond)
	if res.Outcome != OutcomeRolledBack || !stopped {
		t.Fatalf("%+v stopped=%v", res, stopped)
	}
}

func TestHelperRollsBackAtOnceWhenTheNewVersionEnds(t *testing.T) {
	res, took, stopped := runNewVersion(t, "exit", 10*time.Minute)
	if res.Outcome != OutcomeRolledBack || took > 5*time.Minute || stopped {
		t.Fatalf("%+v after %s stopped=%v", res, took, stopped)
	}
}

// The user started GoDownloader during the update: the process of the helper ends without an error, the other one works.
func TestHelperAcceptsHealthFromACopyTheUserStarted(t *testing.T) {
	e := newHelperEnv(t, 0, false)
	e.h.HealthTimeout = 30 * time.Second
	e.h.StartApp = func(string) (int, <-chan int, error) {
		exited := make(chan int, 1)
		exited <- 0
		time.AfterFunc(100*time.Millisecond, func() { MarkHealthy(e.state, "0.9.2") })
		return 1, exited, nil
	}
	if res := e.h.Run(); res.Outcome != OutcomeUpdated {
		t.Fatalf("%+v", res)
	}
}

func TestRealHelperOperations(t *testing.T) {
	h := NewHelper(Plan{})
	if _, err := h.RunInstaller(filepath.Join(t.TempDir(), "missing.exe")); err == nil {
		t.Fatal("a missing installer must be an error, not an exit code")
	}
	if _, _, err := h.StartApp(filepath.Join(t.TempDir(), "missing.exe")); err == nil {
		t.Fatal("a missing program must be an error")
	}
}
