//go:build !windows

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// volumeOf names the file system path is on (the path need not exist yet).
func volumeOf(path string) string {
	fi, err := os.Stat(existingParent(path))
	if err != nil {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprint(st.Dev)
	}
	return ""
}

func finalPath(path string) (string, error) { return filepath.EvalSymlinks(path) }

// keepsUnfinishedFiles is used by the desktop version for Windows only.
func keepsUnfinishedFiles(string) bool { return false }

func hide(string) error { return nil }

// diskUsage is the space a file takes on its drive; the unwritten parts of a sparse file take none.
func diskUsage(_ string, fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return min(int64(st.Blocks)*512, fi.Size())
	}
	return fi.Size()
}
