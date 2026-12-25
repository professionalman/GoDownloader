//go:build !windows

// Package osfile has the few things about files that differ between Windows and other systems.
package osfile

import (
	"errors"
	"os"
	"syscall"
)

// Other systems do not fill gaps in a file, and a file written in full is not sparse any more.

func MarkSparse(*os.File) error { return nil }

func ClearSparse(string) error { return nil }

func IsSparse(string) bool { return false }

// IsDiskFull reports whether err says that the drive has no space left.
func IsDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }
