//go:build !windows

package storage

import (
	"errors"
	"syscall"
)

const errOtherDrive = syscall.EXDEV

func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func isUnavailable(err error) bool {
	return errors.Is(err, syscall.ENODEV) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.ESTALE)
}

// isHeldOpen is always false: an open file can be replaced here.
func isHeldOpen(error) bool { return false }

func blocksRename(string) bool { return false }
