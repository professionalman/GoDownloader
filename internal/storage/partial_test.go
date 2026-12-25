package storage

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func partialDir(t *testing.T, files ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "job")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteWorkDirMarker(dir, "job"); err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func filesIn(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != WorkDirMarkerFilename {
			names = append(names, entry.Name())
		}
	}
	return names
}

// Unfinished files are used only when they were secured, and only once: whoever writes to them has to secure them again.
func TestUnfinishedFilesAreUsedOnlyWhenSealed(t *testing.T) {
	dir := partialDir(t, "a.mp4.part")
	if err := SealWorkDir(dir, "other"); err == nil || WorkDirSealed(dir, "job") {
		t.Fatalf("sealed the folder of another job: %v", err)
	}
	if err := SealWorkDir(dir, "job"); err != nil || !WorkDirSealed(dir, "job") || WorkDirSealed(dir, "other") {
		t.Fatalf("not sealed for its job: %v", err)
	}
	if continues, err := OpenWorkDir(dir, "job"); err != nil || !continues || !slices.Equal(filesIn(t, dir), []string{"a.mp4.part"}) {
		t.Fatalf("continues %v, %v with %q", continues, err, filesIn(t, dir))
	}
	// The program was writing, and nothing says who it was.
	if continues, err := OpenWorkDir(dir, "job"); err != nil || continues || len(filesIn(t, dir)) != 0 {
		t.Fatalf("continues %v, %v with %q", continues, err, filesIn(t, dir))
	}
	if ValidateWorkDirMarker(dir, "job") != nil {
		t.Fatal("the marker is gone")
	}
}

func TestFolderWithoutMarkerIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mine.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SealWorkDir(dir, "job"); err == nil {
		t.Error("sealed")
	}
	if _, err := OpenWorkDir(dir, "job"); err == nil {
		t.Error("opened")
	}
	if len(filesIn(t, dir)) != 1 {
		t.Error("the file of the user is gone")
	}
	if continues, err := OpenWorkDir(filepath.Join(dir, "missing"), "job"); err != nil || continues {
		t.Errorf("a folder that does not exist yet: %v, %v", continues, err)
	}
}

// A file of the folder is still in use. The folder stays marked, so that a later cleanup finds it.
func TestFolderThatCannotBeDeletedKeepsItsMarker(t *testing.T) {
	dir := partialDir(t, "a.mp4.part")
	open, err := os.OpenFile(filepath.Join(dir, "a.mp4.part"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	s := &StorageService{}
	if err := s.CleanupWorkDir(t.Context(), "job", dir); err == nil {
		t.Skip("this system deletes files that are in use")
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.CleanupWorkDir(t.Context(), "job", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error(err)
	}
}

// A download that is being stopped creates its file while the folder is being deleted.
func TestFolderThatGetsAFileDuringTheCleanup(t *testing.T) {
	dir := partialDir(t)
	late := filepath.Join(dir, "late.part")
	restore := SetRemoveAllFuncForTest(func(path string) error {
		if err := os.WriteFile(late, nil, 0o644); err != nil {
			return err
		}
		open, err := os.OpenFile(late, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer open.Close()
		if err := os.Remove(filepath.Join(dir, WorkDirMarkerFilename)); err != nil {
			return err
		}
		return errors.New("late.part is in use")
	})
	s := &StorageService{}
	err := s.CleanupWorkDir(t.Context(), "job", dir)
	restore()
	if err == nil {
		t.Fatal("no error")
	}
	if err := s.CleanupWorkDir(t.Context(), "job", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error(err)
	}
}
