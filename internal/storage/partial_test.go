package storage

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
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
	// The program was writing, and GoDownloader crashed.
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

// yt-dlp adds a fragment to the file and then counts it. Stopped in between, it would add the fragment again.
func TestFragmentThatWasNotCounted(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name  string
		added time.Time // when the last fragment was added; it was counted at now
		want  []string
	}{
		{"counted", now.Add(-time.Millisecond), []string{".godownloader-sealed", "a.mp4.part", "a.mp4.ytdl", "b.mp4", "c.m4a.part"}},
		{"at the same moment", now, []string{".godownloader-sealed", "a.mp4.part", "a.mp4.ytdl", "b.mp4", "c.m4a.part"}},
		{"not counted", now.Add(time.Second), []string{".godownloader-sealed", "b.mp4", "c.m4a.part"}},
	} {
		dir := partialDir(t, "a.mp4.part", "a.mp4.ytdl", "b.mp4", "c.m4a.part")
		for name, at := range map[string]time.Time{"a.mp4.part": c.added, "a.mp4.ytdl": now} {
			if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
				t.Fatal(err)
			}
		}
		if err := SealWorkDir(dir, "job"); err != nil {
			t.Fatal(err)
		}
		if got := filesIn(t, dir); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}
