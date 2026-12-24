package nativehttp

import (
	"os"

	"golang.org/x/sys/windows"
)

// Windows fills the gap with zeros when a file is written beyond the point up to which it was written before. With
// several connections that would write most of the file twice, and stop every connection meanwhile (many seconds on a
// hard disk). In a sparse file the gap takes neither time nor space. The mark is removed when the file is complete,
// because Windows refuses to mount sparse disk images.

func markSparse(f *os.File) error { return setSparse(f, 1) }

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

// clearSparse removes the sparse mark of a complete file.
func clearSparse(path string) error {
	if !isSparse(path) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return setSparse(f, 0)
}

func isSparse(path string) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(p)
	return err == nil && attrs&windows.FILE_ATTRIBUTE_SPARSE_FILE != 0
}

// unwrittenAllocation is the disk space path already holds beyond its written bytes: versions up to 0.9.2 reserved the
// full size of a multi-connection download, so that space must not be asked for a second time.
func unwrittenAllocation(path string, written int64) int64 {
	if isSparse(path) {
		return 0
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return max(0, fi.Size()-written)
}
