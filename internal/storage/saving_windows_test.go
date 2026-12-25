package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// openExclusively opens path like most programs do: others can read it, but not replace it.
func openExclusively(t *testing.T, path string) (closeFile func()) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { windows.CloseHandle(h) }
}

func TestReplacingAFileThatIsOpen(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFile(t, src, "new")
	writeFile(t, dst, "old")
	closeFile := openExclusively(t, dst)
	err := MoveOrCopyFileExact(src, dst, true)
	if !errors.Is(err, ErrFileInUse) || Reason(err) != "the file is open in another program" {
		t.Errorf("error %v (%s)", err, Reason(err))
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 || readFile(t, dst) != "old" || readFile(t, src) != "new" {
		t.Errorf("files changed: %v", entries)
	}
	closeFile()
	if err := MoveOrCopyFileExact(src, dst, true); err != nil || readFile(t, dst) != "new" {
		t.Errorf("second try: %v", err)
	}
}

func TestReasonsOfWindows(t *testing.T) {
	for want, code := range map[string]error{
		"the drive is full":                    windows.ERROR_DISK_FULL,
		"the drive or folder is not available": windows.ERROR_NOT_READY,
		"the folder cannot be written to":      windows.ERROR_ACCESS_DENIED,
	} {
		if got := Reason(&os.PathError{Op: "open", Path: "x", Err: code}); got != want {
			t.Errorf("%v: %q, want %q", code, got, want)
		}
	}
	if got := Reason(windows.ERROR_CRC); got == "" || got == "an unexpected error occurred" {
		t.Errorf("unknown code: %q", got)
	}
}

// A file that several connections write has its full size from the beginning, but only takes the space of what arrived.
func TestSpaceOfASparseFile(t *testing.T) {
	const size, written = 64 << 20, 1 << 20
	s, system, _ := twoDrives(t, gib+size-2*written, 0)
	work := filepath.Join(system, "tmp", "w")
	writeFile(t, filepath.Join(work, WorkDirMarkerFilename), "job-1")
	path := filepath.Join(work, "file.part")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var n uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil); err != nil {
		t.Skipf("no sparse files here: %v", err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, written)); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil { // as the engine does before it notes how much is stored
		t.Fatal(err)
	}
	if got := storedBytes("job-1", work); got < written || got > 2*written {
		t.Errorf("%d bytes counted, %d written", got, written)
	}
	if err := s.PreflightStaged(context.Background(), "job-1", system, work, size); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Errorf("the missing part of the file was not asked for: %v", err)
	}
}

func TestDriveOfThisPC(t *testing.T) {
	dir := t.TempDir()
	if windows.GetDriveType(windows.StringToUTF16Ptr(filepath.VolumeName(dir)+`\`)) == windows.DRIVE_FIXED && !keepsUnfinishedFiles(filepath.Join(dir, "new")) {
		t.Errorf("%s is a local disk", dir)
	}
	t.Setenv("OneDriveConsumer", dir)
	if keepsUnfinishedFiles(filepath.Join(dir, "Documents")) {
		t.Error("OneDrive would upload unfinished files")
	}
	if keepsUnfinishedFiles(`\\127.0.0.1\share-that-does-not-exist\x`) {
		t.Error("a network folder is not a local disk")
	}
	hidden := filepath.Join(dir, "hidden")
	if err := errors.Join(os.Mkdir(hidden, 0o755), hide(hidden)); err != nil {
		t.Fatal(err)
	}
	if attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(hidden)); err != nil || attrs&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
		t.Errorf("attributes %x, %v", attrs, err)
	}
}

func TestMarkOfTheWeb(t *testing.T) {
	path := filepath.Join(t.TempDir(), "setup.exe")
	writeFile(t, path, "program")
	saved := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, saved, saved); err != nil {
		t.Fatal(err)
	}
	for source, want := range map[string]string{
		"https://user:secret@files.example.com:8443/a/setup.exe?key=secret": "[ZoneTransfer]\r\nZoneId=3\r\nHostUrl=https://files.example.com/\r\n",
		"http://[::1]:80/setup.exe":                                         "[ZoneTransfer]\r\nZoneId=3\r\nHostUrl=http://[::1]/\r\n",
		"not a link":                                                        "[ZoneTransfer]\r\nZoneId=3\r\n",
	} {
		if err := MarkFromWeb(path, source); err != nil {
			t.Skipf("this drive cannot store the mark: %v", err)
		}
		if got := readFile(t, path+":Zone.Identifier"); got != want {
			t.Errorf("%s: %q, want %q", source, got, want)
		}
	}
	if fi, err := os.Stat(path); err != nil || !fi.ModTime().Equal(saved) || readFile(t, path) != "program" {
		t.Errorf("the file changed: %v, %v", fi.ModTime(), err)
	}
	if err := MarkFromWeb(path+".missing", "https://example.com/"); err == nil || exists(path+".missing") {
		t.Errorf("a missing file was created (%v)", err)
	}
}
