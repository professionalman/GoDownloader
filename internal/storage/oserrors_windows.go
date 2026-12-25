package storage

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

const errOtherDrive = windows.ERROR_NOT_SAME_DEVICE

func isOneOf(err error, codes ...syscall.Errno) bool {
	var code syscall.Errno
	if errors.As(err, &code) {
		for _, c := range codes {
			if code == c {
				return true
			}
		}
	}
	return false
}

func isDiskFull(err error) bool {
	return isOneOf(err, windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL)
}

// isUnavailable is true for a drive that is not connected or a network folder that does not answer.
func isUnavailable(err error) bool {
	return isOneOf(err, windows.ERROR_INVALID_DRIVE, windows.ERROR_NOT_READY, windows.ERROR_BAD_NETPATH, windows.ERROR_BAD_NET_NAME,
		windows.ERROR_DEV_NOT_EXIST, windows.ERROR_NETNAME_DELETED, windows.ERROR_NO_SUCH_DEVICE, windows.ERROR_NETWORK_UNREACHABLE)
}

// isHeldOpen is true when another program may have the file open. Windows answers "access denied" for that as well.
func isHeldOpen(err error) bool {
	return isOneOf(err, windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION, windows.ERROR_USER_MAPPED_FILE, windows.ERROR_ACCESS_DENIED)
}

// blocksRename reports whether another program has path open in a way that keeps it from being renamed.
func blocksRename(path string) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(p, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return isOneOf(err, windows.ERROR_SHARING_VIOLATION)
	}
	windows.CloseHandle(h)
	return false
}
