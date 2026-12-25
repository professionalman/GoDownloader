package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/settings"
)

const gib = int64(1) << 30

// twoDrives is a storage service whose folders "system" and "data" below base are two drives.
func twoDrives(t *testing.T, freeSystem, freeData int64) (s *StorageService, system, data string) {
	t.Helper()
	clearStorageEnv(t)
	base := t.TempDir()
	system, data = filepath.Join(base, "system"), filepath.Join(base, "data")
	for _, dir := range []string{system, data} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	free := func(path string) int64 {
		if strings.HasPrefix(path, data) {
			return freeData
		}
		return freeSystem
	}
	s = NewStorageService(nil, nil, freeSpaceFunc(free), filepath.Join(system, "downloads"), system)
	s.volumeOf = func(path string) string {
		if strings.HasPrefix(path, data) {
			return "D"
		}
		return "C"
	}
	s.keepsUnfinishedFiles = func(string) bool { return true }
	return s, system, data
}

type freeSpaceFunc func(string) int64

func (f freeSpaceFunc) FreeBytes(path string) (int64, error) { return f(path), nil }

func TestSpaceForADownloadIsCountedOnce(t *testing.T) {
	ctx := context.Background()
	const total, stored = 1000, 900
	cases := []struct {
		name                 string
		freeSystem, freeData int64
		otherDrive           bool
		marker               string
		total                int64
		short                int64 // bytes the message says are needed; 0 = there is enough space
	}{
		{name: "one drive, resumed", freeSystem: gib + 100, marker: "job-1", total: total},
		{name: "one drive, resumed, too little", freeSystem: gib + 99, marker: "job-1", total: total, short: 100},
		{name: "files of another job do not count", freeSystem: gib + 999, marker: "job-2", total: total, short: 1000},
		{name: "complete file on the same drive", freeSystem: 0, marker: "job-1", total: stored},
		{name: "other drive needs the full size", freeSystem: gib + 100, freeData: gib + 999, otherDrive: true, marker: "job-1", total: total, short: 1000},
		{name: "other drive has room", freeSystem: gib + 100, freeData: gib + 1000, otherDrive: true, marker: "job-1", total: total},
		{name: "work drive needs only the rest", freeSystem: gib + 99, freeData: 10 * gib, otherDrive: true, marker: "job-1", total: total, short: 100},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, system, data := twoDrives(t, c.freeSystem, c.freeData)
			work, destination := filepath.Join(system, "tmp", "w"), filepath.Join(system, "downloads")
			if c.otherDrive {
				destination = data
			}
			writeFile(t, filepath.Join(work, WorkDirMarkerFilename), c.marker)
			writeFile(t, filepath.Join(work, "file.part"), strings.Repeat("x", stored))
			err := s.PreflightStaged(ctx, "job-1", destination, work, c.total)
			var space *SpaceError
			switch {
			case c.short == 0 && err != nil:
				t.Fatal(err)
			case c.short > 0 && (!errors.As(err, &space) || !errors.Is(err, ErrInsufficientDiskSpace) || space.NeededBytes != c.short):
				t.Fatalf("error %v, want %d bytes needed", err, c.short)
			}
		})
	}
	t.Run("unknown size keeps the reserve", func(t *testing.T) {
		s, system, _ := twoDrives(t, gib-1, 0)
		work := filepath.Join(system, "tmp", "w")
		if err := s.PreflightStaged(ctx, "job-1", system, work, 0); !errors.Is(err, ErrInsufficientDiskSpace) {
			t.Fatalf("error %v", err)
		}
		if exists(work) {
			t.Fatal("a refused download left a work folder without a marker, which no clean-up may remove")
		}
	})
}

func TestSpaceErrorTexts(t *testing.T) {
	dir := t.TempDir()
	drive := filepath.VolumeName(dir)
	if drive == "" {
		drive = dir
	}
	for want, err := range map[string]*SpaceError{
		"Not enough free space on " + drive + ". 2.2 GiB needed, 1.1 GiB free. GoDownloader keeps 1.0 GiB free (Settings > Storage).": {NeededBytes: gib*22/10 + 1, FreeBytes: gib * 11 / 10, ReserveBytes: gib},
		"Not enough free space on " + drive + ". 512.0 MiB free. GoDownloader keeps 1.0 GiB free (Settings > Storage).":               {FreeBytes: gib / 2, ReserveBytes: gib},
		"Not enough free space on " + drive + ". 5.0 KiB needed, 12 B free.":                                                          {NeededBytes: 5 << 10, FreeBytes: 12},
	} {
		err.Dir = dir
		if got := UserText(err); got != want {
			t.Errorf("text %q\nwant %q", got, want)
		}
	}
	if err := (&SpaceError{Dir: "/d", NeededBytes: 10, FreeBytes: 5, ReserveBytes: 3}); err.Error() != "INSUFFICIENT_DISK_SPACE: insufficient free space in /d (free: 5, required: 13, reserve: 3, remaining: 10)" {
		t.Errorf("log text %q", err)
	}
	if got := UserText(errors.New("engine")); got != "" {
		t.Errorf("text of another error %q", got)
	}
	blocked := filepath.Join(dir, "file")
	writeFile(t, blocked, "x")
	s := NewStorageService(nil, nil, &covFreeSpace{}, dir, dir)
	err := s.PreflightStaged(context.Background(), "job-1", filepath.Join(blocked, "sub"), filepath.Join(dir, "w"), 1)
	if text := UserText(err); !errors.Is(err, ErrStorageError) || !strings.HasPrefix(text, "The folder "+filepath.Join(blocked, "sub")+" cannot be used: ") {
		t.Errorf("text %q of %v", text, err)
	}
}

func TestReasons(t *testing.T) {
	for want, err := range map[string]error{
		"a file with this name already exists": ErrFileConflict,
		"the file is open in another program":  ErrFileInUse,
		"the folder cannot be written to":      fs.ErrPermission,
		"the drive or folder is not available": fs.ErrNotExist,
		"an unexpected error occurred":         errors.New("0x1234"),
	} {
		if got := Reason(errors.Join(ErrStorageError, err)); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}

const jobID = "job_ab12cd34" // as the manager makes them

func TestUnfinishedFilesStayOnTheDriveOfTheDestination(t *testing.T) {
	ctx := context.Background()
	s, system, data := twoDrives(t, 0, 0)
	// The names of real folders of a test are too long for the path limit, so only the choice is tested with short ones.
	s.volumeOf = func(path string) string { return path[:1] }
	temp := filepath.Join(system, "tmp")
	if got, want := s.stagingDirIn(filepath.Join("D", "Downloads"), temp, jobID), filepath.Join("D", "Downloads", ".godownloader", jobID); got != want {
		t.Errorf("work folder %q, want %q", got, want)
	}
	if got := s.stagingDirIn(filepath.Join("D", strings.Repeat("long", 10)), temp, jobID); got != "" {
		t.Errorf("%q leaves no room for the file name", got)
	}
	if got := s.stagingDirIn(filepath.Join(temp[:1], "Downloads"), temp, jobID); got != "" {
		t.Errorf("same drive: %q", got)
	}
	if got := s.stagingDirIn(filepath.Join("D", "Downloads"), filepath.Join(data, "own"), jobID); got != "" {
		t.Errorf("own temporary folder: %q", got)
	}
	s.keepsUnfinishedFiles = func(string) bool { return false }
	s.volumeOf = func(path string) string {
		if strings.HasPrefix(path, "D") {
			t.Error("a folder on the network was opened, which can block for many seconds")
		}
		return path[:1]
	}
	if got := s.stagingDirIn(filepath.Join("D", "Downloads"), temp, jobID); got != "" {
		t.Errorf("network drive: %q", got)
	}
	res, err := s.ResolveDestination(ctx, "", data, "", jobID, true)
	if err != nil || res.WorkDir != filepath.Join(temp, jobID) {
		t.Errorf("fallback %+v, %v", res, err)
	}
}

func TestStagingFolderDisappearsWithItsLastDownload(t *testing.T) {
	ctx := context.Background()
	s, _, data := twoDrives(t, 0, 0)
	parent := filepath.Join(data, stagingFolder)
	one, two := filepath.Join(parent, "one"), filepath.Join(parent, "two")
	for job, dir := range map[string]string{"job-1": one, "job-2": two} {
		if err := s.PrepareWorkDir(ctx, job, dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CleanupWorkDir(ctx, "job-1", one); err != nil || !exists(two) {
		t.Fatalf("%v; the other download still has its folder: %v", err, exists(two))
	}
	if err := s.CleanupWorkDir(ctx, "job-1", two); err == nil || !exists(two) {
		t.Fatalf("removed the folder of another job (%v)", err)
	}
	if err := s.CleanupWorkDir(ctx, "job-2", two); err != nil || exists(parent) || !exists(data) {
		t.Fatalf("%v; %s left behind: %v", err, parent, exists(parent))
	}
	kept := filepath.Join(data, "own", "folder")
	if err := s.PrepareWorkDir(ctx, "job-3", kept); err != nil {
		t.Fatal(err)
	}
	if err := s.CleanupWorkDir(ctx, "job-3", kept); err != nil || !exists(filepath.Dir(kept)) {
		t.Fatalf("a folder of the user was removed (%v)", err)
	}
}

// The PC can switch off at any moment while an existing file is replaced. Afterwards the name leads to the old or to the new
// file, and saving again after the restart leaves nothing else behind.
func TestReplacingAFileSurvivesACrashAtEveryStep(t *testing.T) {
	type crash struct{}
	for _, otherDrive := range []bool{false, true} {
		for at := 1; at <= 4; at++ { // before and after each of the (at most two) renames
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "work", "film.mkv"), filepath.Join(dir, "out", "film.mkv")
			writeFile(t, src, "new")
			writeFile(t, dst, "old")
			step := 0
			tick := func() {
				if step++; step == at {
					panic(crash{})
				}
			}
			restore := SetRenameFuncForTest(func(from, to string) error {
				tick()
				if otherDrive && from == src {
					tick()
					return errOtherDrive
				}
				err := os.Rename(from, to)
				tick()
				return err
			})
			func() {
				defer func() {
					if r := recover(); r != nil && r != (crash{}) {
						panic(r)
					}
				}()
				_ = MoveOrCopyFileExact(src, dst, true)
			}()
			if content := readFile(t, dst); content != "old" && content != "new" {
				t.Errorf("other drive %v, crash %d: the file is %q", otherDrive, at, content)
			}
			step = 100 // no crash any more
			if exists(src) {
				if err := MoveOrCopyFileExact(src, dst, true); err != nil {
					t.Errorf("other drive %v, crash %d: saving again: %v", otherDrive, at, err)
				}
			}
			restore()
			entries, err := os.ReadDir(filepath.Dir(dst))
			if err != nil || len(entries) != 1 || readFile(t, dst) != "new" || exists(src) {
				t.Errorf("other drive %v, crash %d: folder %v (%v)", otherDrive, at, entries, err)
			}
		}
	}
}

func TestSavingToAnotherDriveNeedsACopy(t *testing.T) {
	s, system, data := twoDrives(t, 0, 0)
	if file := filepath.Join(system, "tmp", "f"); !s.NeedsCopy(file, data) || s.NeedsCopy(file, system) {
		t.Error("only the folder on the other drive needs a copy")
	}
}

func TestReplacingAWriteProtectedFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFile(t, src, "new")
	writeFile(t, dst, "old")
	if err := os.Chmod(dst, 0o444); err != nil {
		t.Fatal(err)
	}
	restore := SetRenameFuncForTest(func(string, string) error { return errOtherDrive })
	err := MoveOrCopyFileExact(src, dst, true)
	restore()
	if fi, statErr := os.Stat(dst); err == nil || statErr != nil || fi.Mode().Perm() != 0o444 || readFile(t, dst) != "old" {
		t.Fatalf("a file that stays keeps its protection: %v, %v, %v", err, fi.Mode(), statErr)
	}
	if err := MoveOrCopyFileExact(src, dst, true); err != nil || readFile(t, dst) != "new" {
		t.Fatalf("%q, %v", readFile(t, dst), err)
	}
}

func TestReplacingOnOneDriveDoesNotCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFile(t, src, "new")
	writeFile(t, dst, "old")
	before, err := os.Stat(src)
	if err != nil || !os.SameFile(before, before) { // reads the identity of the file while it has this name
		t.Fatal(err)
	}
	if err := MoveOrCopyFileExact(src, dst, true); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(dst); err != nil || !os.SameFile(before, after) {
		t.Fatalf("the file was copied (%v)", err)
	}
}

func TestInterruptedCopyIsRemoved(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFile(t, unfinishedCopy(src, dst), "half")
	writeFile(t, dst, "other")
	RemoveUnfinishedCopy(src, dst)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("folder %v, %v", entries, err)
	}
}

func TestVolumeOf(t *testing.T) {
	dir := t.TempDir()
	if a, b := volumeOf(dir), volumeOf(filepath.Join(dir, "not", "there")); a == "" || a != b {
		t.Fatalf("drives %q and %q", a, b)
	}
	s := NewStorageService(nil, settings.NewSettingsService(covSettingsRepo{}, dir, dir), nil, dir, dir)
	if s.NeedsCopy(filepath.Join(dir, "a"), filepath.Join(dir, "b")) {
		t.Fatal("two folders of one drive")
	}
}

// Cancel and Delete can remove the same work folder at the same time. The marker goes first, so the second one used to find
// a folder without a marker and refused.
func TestCleanupWorkDirTwiceAtOnce(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := NewStorageService(nil, nil, nil, filepath.Join(dir, "downloads"), dir)
	for round := range 20 {
		workDir := filepath.Join(dir, "tmp", "job")
		if err := s.PrepareWorkDir(ctx, "job", workDir); err != nil {
			t.Fatal(err)
		}
		for i := range 20 {
			if err := os.WriteFile(filepath.Join(workDir, fmt.Sprint(i)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		results := make(chan error, 3)
		for range cap(results) {
			go func() { results <- s.CleanupWorkDir(ctx, "job", workDir) }()
		}
		for range cap(results) {
			if err := <-results; err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}
