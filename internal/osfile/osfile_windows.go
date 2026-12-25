// Package osfile has the few things about files that differ between Windows and other systems.
package osfile

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// MarkSparse makes gaps in a file take neither time nor space. Windows otherwise fills a gap with zeros when a file is
// written beyond the point up to which it was written before. A download that does not go from front to back would write
// most of its file twice, and stop meanwhile (many seconds on a hard disk).
func MarkSparse(f *os.File) error { return setSparse(f, 1) }

func setSparse(f *os.File, on byte) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioErr error
	if err := conn.Control(func(fd uintptr) {
		var n uint32
		ioErr = windows.DeviceIoControl(windows.Handle(fd), windows.FSCTL_SET_SPARSE, &on, 1, nil, 0, &n, nil)
	}); err != nil {
		return err
	}
	return ioErr
}

// ClearSparse removes the sparse mark of a complete file, because Windows refuses to mount sparse disk images.
func ClearSparse(path string) error {
	if !IsSparse(path) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return setSparse(f, 0)
}

func IsSparse(path string) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(p)
	return err == nil && attrs&windows.FILE_ATTRIBUTE_SPARSE_FILE != 0
}

// IsDiskFull reports whether err says that the drive has no space left.
func IsDiskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL)
}
