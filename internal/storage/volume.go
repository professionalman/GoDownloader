package storage

import (
	"context"
	"os"
	"path/filepath"
	"unicode/utf16"
)

const (
	// stagingFolder is the hidden folder inside a destination that holds the work folders of its downloads.
	stagingFolder = ".godownloader"
	// longestWorkFile is the longest file name used in a work folder: the longest name of the built-in engine and ".part".
	longestWorkFile = 205
	maxWindowsPath  = 259
)

// existingParent is path, or the nearest folder above it that exists.
func existingParent(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

// FreeOnDrive names the drive that path is on and tells how many bytes are free there. The path need not exist yet.
func FreeOnDrive(path string) (drive string, free int64, err error) {
	free, err = NewOSFreeSpaceProvider().FreeBytes(existingParent(path))
	return volumeOf(path), free, err
}

// stagingDirIn returns a work folder on the drive of destination, or "" when the temporary folder is the right place. With
// it a finished file only has to be renamed, and a small system drive does not limit the size of a download.
func (s *StorageService) stagingDirIn(destination, tempDir, jobID string) string {
	if standard, err := filepath.Abs(filepath.Join(s.dataDir, "tmp")); err != nil || filepath.Clean(tempDir) != standard {
		return "" // the user chose where unfinished files are kept
	}
	dir := filepath.Join(destination, stagingFolder, jobID)
	if len(utf16.Encode([]rune(dir)))+1+longestWorkFile > maxWindowsPath {
		return ""
	}
	// In this order: volumeOf opens the folder, which takes many seconds on a network drive that does not answer.
	if !s.keepsUnfinishedFiles(destination) || s.volumeOf(destination) == s.volumeOf(tempDir) {
		return ""
	}
	return dir
}

// IsNextToDownloads reports whether workDir is in the hidden folder of a destination, not in a temporary folder.
func IsNextToDownloads(workDir string) bool {
	return filepath.Base(filepath.Dir(filepath.Clean(workDir))) == stagingFolder
}

// removeEmptyStagingFolder removes the hidden folder that held workDir once no other download uses it.
func (s *StorageService) removeEmptyStagingFolder(workDir string) {
	if !IsNextToDownloads(workDir) {
		return
	}
	s.stagingMu.Lock()
	defer s.stagingMu.Unlock()
	_ = os.Remove(filepath.Dir(filepath.Clean(workDir))) // fails while it is not empty
}

// NeedsCopy reports whether saving a file from srcPath to destinationDir copies all of it, because it changes the drive.
func (s *StorageService) NeedsCopy(srcPath, destinationDir string) bool {
	return s.volumeOf(srcPath) != s.volumeOf(destinationDir)
}

// storedBytes is the disk space that the unfinished files of jobID in workDir already take.
func storedBytes(jobID, workDir string) int64 {
	if state, _, err := InspectWorkDirMarker(workDir, jobID); err != nil || state != MarkerMatches {
		return 0
	}
	var sum int64
	_ = filepath.WalkDir(workDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || entry.Name() == WorkDirMarkerFilename {
			return nil
		}
		// Not entry.Info: a folder listing can show an old size of a file that is still open.
		if fi, statErr := os.Stat(path); statErr == nil {
			sum += diskUsage(path, fi)
		}
		return nil
	})
	return sum
}

// PreflightStaged is Preflight for a download that is written to workDir first. What the work folder already holds is not
// asked for a second time, and each drive only has to hold what will be written to it.
func (s *StorageService) PreflightStaged(ctx context.Context, jobID, destinationDir, workDir string, totalBytes int64) error {
	_, _, reserve, _ := s.getEffectiveDefaults(ctx)
	totalBytes = max(totalBytes, 0)
	remaining := totalBytes - min(storedBytes(jobID, workDir), totalBytes)

	if err := os.MkdirAll(destinationDir, 0o755); err != nil {
		return unusableFolder("create destination directory", destinationDir, err)
	}
	// The work folder is not created here: without its marker a failed job could not be removed from the list.
	if totalBytes == 0 || remaining > 0 { // a complete file needs no more space here
		if err := s.checkFree(workDir, remaining, reserve); err != nil {
			return err
		}
	}
	if s.volumeOf(destinationDir) == s.volumeOf(workDir) {
		return nil
	}
	return s.checkFree(destinationDir, totalBytes, reserve)
}

// checkFree fails when the drive of dir cannot hold needed more bytes and keep reserve free.
func (s *StorageService) checkFree(dir string, needed, reserve int64) error {
	free, err := s.freeSpaceProvider.FreeBytes(existingParent(dir))
	if err != nil {
		return unusableFolder("check free space for", dir, err)
	}
	if free < needed+reserve {
		return &SpaceError{Dir: dir, NeededBytes: needed, FreeBytes: free, ReserveBytes: reserve}
	}
	return nil
}
