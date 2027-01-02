package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// startInBackground starts this program again as the GoDownloader the user works with, without showing its window. The
// channel receives its exit code when it ends. With quiet, it does not tell the user when it cannot start.
func startInBackground(quiet bool) (<-chan int, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := []string{"--background"}
	if quiet {
		args = append(args, quietArgument)
	}
	start := func(flags uint32) (*exec.Cmd, error) {
		cmd := exec.Command(exe, args...)
		cmd.Dir = filepath.Dir(exe)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		return cmd, cmd.Start()
	}
	// A browser may run its hosts in a job object and end everything in it together with the host.
	cmd, err := start(windows.CREATE_BREAKAWAY_FROM_JOB)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) { // the job does not let processes out
		cmd, err = start(0)
	}
	if err != nil {
		return nil, err
	}
	exited := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		exited <- cmd.ProcessState.ExitCode()
	}()
	return exited, nil
}
