//go:build !windows

package nativehttp

import (
	"errors"
	"syscall"
)

func isDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }

func isConnRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

func isConnLost(err error) bool {
	for _, code := range []syscall.Errno{
		syscall.ECONNRESET, syscall.ECONNABORTED, syscall.ENETDOWN, syscall.ENETUNREACH, syscall.ENETRESET,
		syscall.EHOSTDOWN, syscall.EHOSTUNREACH, syscall.ETIMEDOUT, syscall.EPIPE,
	} {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}
