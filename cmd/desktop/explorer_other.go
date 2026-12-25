//go:build !windows

package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
)

// showInExplorer opens a folder, or the folder of a file.
func showInExplorer(path string, isFile bool) error {
	if isFile {
		path = filepath.Dir(path)
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	cmd := exec.Command(opener, path)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
