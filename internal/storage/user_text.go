package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrFileInUse means that an existing file could not be replaced because another program has it open.
var ErrFileInUse = errors.New("FILE_IN_USE")

// UserText returns the sentence that err has for the user, or "" when it is not made to be shown.
func UserText(err error) string {
	var shown interface{ UserText() string }
	if errors.As(err, &shown) {
		return shown.UserText()
	}
	return ""
}

// SpaceError says that a drive has too little free space for a download.
type SpaceError struct {
	Dir          string
	NeededBytes  int64 // without the reserve
	FreeBytes    int64
	ReserveBytes int64
}

// Error is the text for the log. The torrent file selection of the web interface reads the numbers from it.
func (e *SpaceError) Error() string {
	return fmt.Sprintf("%v: insufficient free space in %s (free: %d, required: %d, reserve: %d, remaining: %d)",
		ErrInsufficientDiskSpace, e.Dir, e.FreeBytes, e.NeededBytes+e.ReserveBytes, e.ReserveBytes, e.NeededBytes)
}

func (e *SpaceError) Unwrap() error { return ErrInsufficientDiskSpace }

func (e *SpaceError) UserText() string {
	drive := filepath.VolumeName(e.Dir)
	if drive == "" {
		drive = e.Dir
	}
	text := fmt.Sprintf("Not enough free space on %s. ", drive)
	if e.NeededBytes > 0 {
		text += humanBytes(e.NeededBytes) + " needed, "
	}
	text += humanBytes(e.FreeBytes) + " free."
	if e.ReserveBytes > 0 {
		text += fmt.Sprintf(" GoDownloader keeps %s free (Settings > Storage).", humanBytes(e.ReserveBytes))
	}
	return text
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, exp := float64(n)/unit, 0
	for ; value >= unit; exp++ {
		value /= unit
	}
	return fmt.Sprintf("%.1f %ciB", value, "KMGTPE"[exp])
}

// folderError says that a folder a download needs cannot be used.
type folderError struct {
	doing string
	dir   string
	err   error
}

func unusableFolder(doing, dir string, err error) error {
	return &folderError{doing: doing, dir: dir, err: err}
}

func (e *folderError) Error() string {
	return fmt.Sprintf("%v: failed to %s %s: %v", ErrStorageError, e.doing, e.dir, e.err)
}

func (e *folderError) Unwrap() []error { return []error{ErrStorageError, e.err} }

func (e *folderError) UserText() string {
	return fmt.Sprintf("The folder %s cannot be used: %s. Check the drive and try again.", e.dir, Reason(e.err))
}

// Reason says in plain words why a file could not be saved.
func Reason(err error) string {
	var code syscall.Errno
	switch {
	case errors.Is(err, ErrFileConflict):
		return "a file with this name already exists"
	case errors.Is(err, ErrFileInUse):
		return "the file is open in another program"
	case isDiskFull(err):
		return "the drive is full"
	case isUnavailable(err), errors.Is(err, fs.ErrNotExist):
		return "the drive or folder is not available"
	case errors.Is(err, fs.ErrPermission):
		return "the folder cannot be written to"
	case errors.As(err, &code):
		return strings.TrimRight(strings.TrimSpace(code.Error()), ".") // the words of the operating system
	}
	return "an unexpected error occurred"
}
