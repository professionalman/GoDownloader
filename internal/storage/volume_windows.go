package storage

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// volumeOf names the drive path is on (the path need not exist yet). Folders that lead to another drive are followed.
func volumeOf(path string) string {
	path = existingParent(path)
	if final, err := finalPath(path); err == nil {
		path = final
	}
	root := filepath.VolumeName(path)
	if p, err := windows.UTF16PtrFromString(path); err == nil {
		buf := make([]uint16, len(path)+windows.MAX_PATH)
		if windows.GetVolumePathName(p, &buf[0], uint32(len(buf))) == nil {
			root = windows.UTF16ToString(buf)
		}
	}
	return strings.ToUpper(root)
}

func finalPath(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:min(int(n), len(buf))]), nil
}

// keepsUnfinishedFiles reports whether the drive of dir is a local disk on which unfinished downloads can be kept: not a
// network or USB stick drive, and not a file system without sparse files. Cloud drives such as Google Drive show
// themselves as a local FAT32 disk.
func keepsUnfinishedFiles(dir string) bool {
	// Decided from the path alone, before volumeOf opens the folder: a network folder that does not answer takes many seconds.
	drive := filepath.VolumeName(dir)
	if len(drive) != 2 || windows.GetDriveType(windows.StringToUTF16Ptr(drive+`\`)) != windows.DRIVE_FIXED {
		return false
	}
	root, err := windows.UTF16PtrFromString(volumeOf(dir))
	if err != nil || windows.GetDriveType(root) != windows.DRIVE_FIXED {
		return false
	}
	name := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumeInformation(root, nil, 0, nil, nil, nil, &name[0], uint32(len(name))); err != nil {
		return false
	}
	fs := windows.UTF16ToString(name)
	return (fs == "NTFS" || fs == "ReFS") && !inOneDrive(dir)
}

// inOneDrive reports whether dir is synchronized by OneDrive, which would upload every unfinished file.
func inOneDrive(dir string) bool {
	for _, name := range []string{"OneDrive", "OneDriveConsumer", "OneDriveCommercial"} {
		if root := os.Getenv(name); root != "" {
			if rel, err := filepath.Rel(root, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, `..\`) {
				return true
			}
		}
	}
	return false
}

func hide(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.SetFileAttributes(p, windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_HIDDEN)
}

// diskUsage is the space the file path takes on its drive. A file that several connections write is sparse: it has its
// full size from the beginning, but takes only the space of the parts already received.
func diskUsage(path string, fi os.FileInfo) int64 {
	attrs, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	if !ok || attrs.FileAttributes&windows.FILE_ATTRIBUTE_SPARSE_FILE == 0 {
		return fi.Size()
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var info struct { // FILE_STANDARD_INFO
		AllocationSize, EndOfFile int64
		NumberOfLinks             uint32
		DeletePending, Directory  byte
	}
	if err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 0
	}
	return min(info.AllocationSize, fi.Size())
}
