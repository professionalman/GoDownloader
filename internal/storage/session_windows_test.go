package storage

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// crashIn lets another process write to dir and end without any cleanup, as GoDownloader does when it crashes.
func crashIn(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperCrash$")
	cmd.Env = append(os.Environ(), "CRASH_IN="+dir)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.ExitCode() != 3 {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestHelperCrash(t *testing.T) {
	dir := os.Getenv("CRASH_IN")
	if dir == "" {
		t.Skip("only runs as another process")
	}
	if err := NoteWorkDirUse(dir, "job"); err != nil {
		t.Fatal(err)
	}
	os.Exit(3)
}

func setSession(t *testing.T, id string) {
	t.Helper()
	before := session
	session = func() string { return id }
	t.Cleanup(func() { session = before })
}

func TestSessionOfWindows(t *testing.T) {
	first := windowsSession()
	time.Sleep(20 * time.Millisecond)
	if boot, start, ok := strings.Cut(first, "-"); !ok || boot == "0" || start == "0" || windowsSession() != first {
		t.Errorf("%q, then %q", first, windowsSession())
	}
}

func TestFilesAfterACrash(t *testing.T) {
	for name, tt := range map[string]struct {
		before func(t *testing.T, dir string)
		want   bool
	}{
		"same session":    {func(*testing.T, string) {}, true},
		"other session":   {func(t *testing.T, _ string) { setSession(t, "6-133800000000000000") }, false},
		"unknown session": {func(t *testing.T, _ string) { setSession(t, "") }, false},
		"no note": {func(t *testing.T, dir string) {
			if err := EndWorkDirUse(dir); err != nil {
				t.Fatal(err)
			}
		}, false},
		"damaged note": {func(t *testing.T, dir string) {
			path := filepath.Join(dir, useFilename)
			data, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(path, data[:len(data)-3], 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := partialDir(t, "a.mp4.part")
			crashIn(t, dir)
			tt.before(t, dir)
			if got := WorkDirInterrupted(dir, "job"); got != tt.want || WorkDirInterrupted(dir, "other") {
				t.Fatalf("usable: %v", got)
			}
			if err := WaitForWorkDir(dir, "job", time.Second); (err == nil) != tt.want {
				t.Fatal(err)
			}
			// Without a seal nothing is used, so a caller that does not check the note starts over.
			if continues, err := OpenWorkDir(dir, "job"); err != nil || continues || len(filesIn(t, dir)) != 0 {
				t.Errorf("continues %v, %v with %q", continues, err, filesIn(t, dir))
			}
		})
	}
}

// The session is unknown when the download begins: nothing may claim later that the files are usable.
func TestNoNoteWithoutASession(t *testing.T) {
	dir := partialDir(t)
	setSession(t, "")
	if err := NoteWorkDirUse(dir, "job"); err == nil || !slices.Equal(filesIn(t, dir), nil) {
		t.Errorf("%v, %q", err, filesIn(t, dir))
	}
}

func TestFilesInUseAfterACrash(t *testing.T) {
	dir := partialDir(t, "a.mp4.part")
	crashIn(t, dir)
	open, err := os.OpenFile(filepath.Join(dir, "a.mp4.part"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := WaitForWorkDir(dir, "job", 200*time.Millisecond); err == nil {
		t.Fatal("did not notice the open file")
	}
	time.AfterFunc(200*time.Millisecond, func() { open.Close() })
	if err := WaitForWorkDir(dir, "job", 30*time.Second); err != nil {
		t.Fatal(err)
	}
}

// The download starts over, and the program that was writing still has a file open.
func TestStartingOverWaitsForFilesInUse(t *testing.T) {
	dir := partialDir(t, "a.mp4.part")
	open, err := os.OpenFile(filepath.Join(dir, "a.mp4.part"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { open.Close() })
	if continues, err := OpenWorkDir(dir, "job"); err != nil || continues || len(filesIn(t, dir)) != 0 {
		t.Errorf("continues %v, %v with %q", continues, err, filesIn(t, dir))
	}
}

// The GoDownloader that wrote to the folder is still running.
func TestFilesOfARunningGoDownloader(t *testing.T) {
	dir := partialDir(t, "a.mp4.part")
	if err := NoteWorkDirUse(dir, "job"); err != nil {
		t.Fatal(err)
	}
	if err := WaitForWorkDir(dir, "job", time.Second); err == nil {
		t.Error("this process counts as crashed")
	}
	start, err := ownStart()
	if err != nil {
		t.Fatal(err)
	}
	if err := waitForProcess(os.Getpid(), start, time.Now().Add(100*time.Millisecond)); err == nil {
		t.Error("a running process counts as ended")
	}
	if err := waitForProcess(os.Getpid(), start-1, time.Now()); err != nil {
		t.Errorf("a later process with the same ID: %v", err)
	}
}
