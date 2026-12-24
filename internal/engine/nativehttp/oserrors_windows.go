package nativehttp

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isDiskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL)
}

// The syscall.ECONN… constants never match a Windows socket error, so the Winsock codes are compared.

func isConnRefused(err error) bool { return errors.Is(err, windows.WSAECONNREFUSED) }

func isConnLost(err error) bool {
	for _, code := range []windows.Errno{
		windows.WSAECONNRESET, windows.WSAECONNABORTED, windows.WSAENETDOWN, windows.WSAENETUNREACH, windows.WSAENETRESET,
		windows.WSAEHOSTDOWN, windows.WSAEHOSTUNREACH, windows.WSAETIMEDOUT, windows.WSAEADDRNOTAVAIL,
	} {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}
