//go:build windows

package main

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

var allowSetForegroundWindow = windows.NewLazySystemDLL("user32.dll").NewProc("AllowSetForegroundWindow")

// showInExplorer opens a folder, or the folder of a file with the file selected.
//
// Explorer reads its command line by its own rules, so the quotes are placed here and not by exec.Command. Its exit code
// is 1 even on success and is ignored.
func showInExplorer(path string, isFile bool) error {
	// After a click on a notification, Windows lets only this program come to the front. Explorer shows the folder in another
	// process, and would stay behind the window the user was looking at.
	const anyProcess = 0xFFFFFFFF
	_, _, _ = allowSetForegroundWindow.Call(anyProcess)

	cmd := exec.Command("explorer.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: explorerCommandLine(path, isFile)}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func explorerCommandLine(path string, isFile bool) string {
	if isFile {
		return `explorer.exe /select,"` + path + `"`
	}
	return `explorer.exe "` + path + `"`
}
