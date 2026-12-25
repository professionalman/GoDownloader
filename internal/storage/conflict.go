package storage

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var renameFunc = os.Rename

// folderLocks holds one *sync.Mutex for each folder that files were saved to.
var folderLocks sync.Map

// LockFolder reserves the names in dir for its caller until unlock is called. Whoever chooses a free name in a folder
// holds it until the file is there, so that two downloads never choose the same one. Saving to other folders goes on:
// copying a large file to a slow drive takes minutes.
func LockFolder(dir string) (unlock func()) {
	lock, _ := folderLocks.LoadOrStore(folderKey(dir), &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	return sync.OnceFunc(lock.(*sync.Mutex).Unlock)
}

// folderKey is the same for every spelling of a folder: another case, a link to it, or a network drive letter.
func folderKey(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	parent := existingParent(dir)
	rest := strings.TrimPrefix(dir, parent)
	if final, err := finalPath(parent); err == nil {
		parent = final
	}
	return strings.ToLower(filepath.Join(parent, rest))
}

const WorkDirMarkerFilename = ".godownloader-workdir"

type WorkDirMarkerState int

const (
	MarkerMissing WorkDirMarkerState = iota
	MarkerMatches
	MarkerMismatch
)

// InspectWorkDirMarker inspects the status of the .godownloader-workdir marker in workDir.
func InspectWorkDirMarker(workDir, jobID string) (WorkDirMarkerState, string, error) {
	if workDir == "" {
		return MarkerMissing, "", fmt.Errorf("work directory path is empty")
	}

	markerPath := filepath.Join(workDir, WorkDirMarkerFilename)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return MarkerMissing, "", nil
		}
		return MarkerMissing, "", err
	}

	content := strings.TrimSpace(string(data))
	if content == jobID {
		return MarkerMatches, content, nil
	}
	return MarkerMismatch, content, nil
}

// WriteWorkDirMarker creates or validates the .godownloader-workdir marker inside workDir safely.
func WriteWorkDirMarker(workDir, jobID string) error {
	if workDir == "" {
		return fmt.Errorf("%w: work directory path is empty", ErrStorageError)
	}

	fi, err := os.Stat(workDir)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(workDir, 0755); err != nil {
			return fmt.Errorf("%w: create workdir %s: %v", ErrStorageError, workDir, err)
		}
	} else if err != nil {
		return fmt.Errorf("%w: stat workdir %s: %v", ErrStorageError, workDir, err)
	} else if !fi.IsDir() {
		return fmt.Errorf("%w: workdir path %s is not a directory", ErrStorageError, workDir)
	} else {
		// WorkDir exists. Inspect marker explicitly.
		state, existingJobID, err := InspectWorkDirMarker(workDir, jobID)
		if err != nil {
			return fmt.Errorf("%w: read workdir marker %s: %v", ErrStorageError, workDir, err)
		}

		switch state {
		case MarkerMatches:
			// Marker matches jobID, okay!
		case MarkerMismatch:
			// Marker exists but belongs to a different job! NEVER overwrite foreign markers!
			return fmt.Errorf("%w: workdir %s is owned by another job (expected %s, got %s)", ErrStorageError, workDir, jobID, existingJobID)
		case MarkerMissing:
			// Marker missing. Check if directory contains any files.
			entries, readErr := os.ReadDir(workDir)
			if readErr != nil {
				return fmt.Errorf("%w: read workdir %s: %v", ErrStorageError, workDir, readErr)
			}
			if len(entries) > 0 {
				return fmt.Errorf("%w: workdir %s exists and contains unowned files", ErrStorageError, workDir)
			}
		}
	}

	markerPath := filepath.Join(workDir, WorkDirMarkerFilename)
	return os.WriteFile(markerPath, []byte(jobID+"\n"), 0644)
}

// ValidateWorkDirMarker checks that workDir exists and contains a valid .godownloader-workdir marker matching jobID.
func ValidateWorkDirMarker(workDir, jobID string) error {
	if workDir == "" {
		return fmt.Errorf("work directory path is empty")
	}

	markerPath := filepath.Join(workDir, WorkDirMarkerFilename)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		return fmt.Errorf("workdir safety marker missing or unreadable at %s: %w", markerPath, err)
	}

	content := strings.TrimSpace(string(data))
	if content != jobID {
		return fmt.Errorf("workdir safety marker job ID mismatch (expected %s, got %s)", jobID, content)
	}

	return nil
}

// SplitFilenameExt splits a filename into base name and extension, supporting multi-part extensions like .tar.gz.
func SplitFilenameExt(filename string) (string, string) {
	lower := strings.ToLower(filename)
	knownMultiExts := []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"}
	for _, ext := range knownMultiExts {
		if strings.HasSuffix(lower, ext) {
			base := filename[:len(filename)-len(ext)]
			return base, filename[len(filename)-len(ext):]
		}
	}

	ext := filepath.Ext(filename)
	if ext == "" {
		return filename, ""
	}
	base := filename[:len(filename)-len(ext)]
	return base, ext
}

// GenerateUniqueFilename generates a non-colliding filename in dstDir if filename already exists.
// Example: video.mp4 -> video (1).mp4 -> video (2).mp4
func GenerateUniqueFilename(dstDir, filename string) string {
	target := filepath.Join(dstDir, filename)
	if _, err := os.Stat(target); os.IsNotExist(err) {
		return filename
	}

	base, ext := SplitFilenameExt(filename)
	counter := 1
	for {
		candidate := fmt.Sprintf("%s (%d)%s", base, counter, ext)
		candPath := filepath.Join(dstDir, candidate)
		if _, err := os.Stat(candPath); os.IsNotExist(err) {
			return candidate
		}
		counter++
	}
}

// ResolveFinalPath calculates the final destination path for a file under policy without moving it.
func ResolveFinalPath(srcPath, destinationDir string, policy FilenameConflictPolicy) (string, error) {
	filename := filepath.Base(srcPath)
	targetPath := filepath.Join(destinationDir, filename)

	exists := false
	if _, err := os.Stat(targetPath); err == nil {
		exists = true
	}

	finalFilename := filename
	switch policy {
	case ConflictPolicyFail:
		if exists {
			return "", fmt.Errorf("%w: destination file %s already exists", ErrFileConflict, targetPath)
		}
	case ConflictPolicyOverwrite:
		// Overwrite existing file
	case ConflictPolicyRename, ConflictPolicyEngineManaged, "":
		if exists {
			finalFilename = GenerateUniqueFilename(destinationDir, filename)
		}
	}

	return filepath.Join(destinationDir, finalFilename), nil
}

// MoveOrCopyFileExact moves src to dst.
// If dst exists and allowOverwrite is false, it returns ErrFileConflict without modifying dst or removing src.
// With allowOverwrite the old file is replaced in one step: whatever happens, dst is either the old or the new file.
func MoveOrCopyFileExact(src, dst string, allowOverwrite bool) (err error) {
	if src == dst {
		return nil
	}

	dstDir := filepath.Dir(dst)
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return fmt.Errorf("mkdir dst dir: %w", err)
	}

	old, err := checkTarget(dst, allowOverwrite)
	if err != nil {
		return err
	}
	if old != nil && old.Mode().Perm()&0o200 == 0 && os.Chmod(dst, old.Mode()|0o200) == nil {
		// Windows does not replace a write-protected file, so it loses the protection, and gets it back if it stays.
		defer func() {
			if err != nil {
				os.Chmod(dst, old.Mode())
			}
		}()
	}
	err = renamePatiently(src, dst, allowOverwrite)
	if err == nil || errors.Is(err, ErrFileConflict) {
		return err
	}
	if old != nil && !errors.Is(err, errOtherDrive) && !blocksRename(src) {
		return replaceError(dst, err)
	}

	// The drives differ, or another program keeps src from being renamed: copy it next to dst first.
	tempPath := unfinishedCopy(src, dst)
	if err := copyFile(src, tempPath); err != nil {
		os.Remove(tempPath)
		return err
	}
	if err := renamePatiently(tempPath, dst, allowOverwrite); err != nil {
		if _, statErr := os.Stat(dst); statErr == nil && !errors.Is(err, ErrFileConflict) {
			err = replaceError(dst, err)
		}
		os.Remove(tempPath)
		return fmt.Errorf("rename temp file to dst: %w", err)
	}
	os.Remove(src)
	return nil
}

// checkTarget returns the file that is at dst, or nil, and refuses one that must not be replaced.
func checkTarget(dst string, allowOverwrite bool) (os.FileInfo, error) {
	fi, err := os.Stat(dst)
	switch {
	case err != nil:
		return nil, nil
	case fi.IsDir():
		return nil, fmt.Errorf("%w: target destination %s is a directory", ErrFileConflict, dst)
	case !allowOverwrite:
		return nil, fmt.Errorf("%w: destination file %s already exists", ErrFileConflict, dst)
	}
	return fi, nil
}

// renamePatiently renames a file. Virus scanners open new files for a moment, so a refusal is tried again. The target is
// looked at before every try: a rename replaces a file that another program saved there in the meantime.
func renamePatiently(from, to string, allowOverwrite bool) error {
	for try := 1; ; try++ {
		if _, err := checkTarget(to, allowOverwrite); err != nil {
			return err
		}
		err := renameFunc(from, to)
		if try == 6 || !isHeldOpen(err) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// replaceError explains why the existing file dst could not be replaced. Windows gives the same answer for an open file and
// for a folder without write access; the second one also refuses to open the file for writing.
func replaceError(dst string, err error) error {
	if isHeldOpen(err) {
		f, openErr := os.OpenFile(dst, os.O_RDWR, 0)
		if openErr == nil {
			f.Close()
		}
		if !errors.Is(openErr, os.ErrPermission) {
			return fmt.Errorf("%w: replace %s: %w", ErrFileInUse, dst, err)
		}
	}
	return fmt.Errorf("replace %s: %w", dst, err)
}

// unfinishedCopy is the name a copy has until it is complete. It depends on both paths only, so that a copy that was cut off
// is written again, or found and removed, after a restart.
func unfinishedCopy(src, dst string) string {
	h := fnv.New32a()
	h.Write([]byte(src))
	return fmt.Sprintf("%s.tmp-%08x", dst, h.Sum32())
}

// RemoveUnfinishedCopy removes what an interrupted MoveOrCopyFileExact left next to dst.
func RemoveUnfinishedCopy(src, dst string) {
	os.Remove(unfinishedCopy(src, dst))
}

func copyFile(src, dst string) error {
	sf, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open src file %s: %w", src, err)
	}
	defer sf.Close()
	tf, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("create temp file %s: %w", dst, err)
	}
	_, copyErr := io.Copy(tf, sf)
	if copyErr == nil {
		copyErr = tf.Sync()
	}
	if err := errors.Join(copyErr, tf.Close()); err != nil {
		return fmt.Errorf("copy file bytes: %w", err)
	}
	return nil
}

// MoveOrCopyFile moves src to dst, replacing dst safely if it exists (for ConflictPolicyOverwrite),
// with fallback to atomic copy+move for cross-device/filesystem moves or OS rename limitations (e.g. Windows).
func MoveOrCopyFile(src, dst string) error {
	return MoveOrCopyFileExact(src, dst, true)
}
