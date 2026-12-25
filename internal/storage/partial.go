package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// sealFilename marks a work folder whose unfinished files are complete on the disk, so that a download can continue with
// them. It exists only while nothing writes to the folder. After a crash or a power cut it is missing: the files can then
// contain gaps that nobody would notice, and the download starts over.
const sealFilename = ".godownloader-sealed"

// SealWorkDir makes sure that the unfinished files of jobID survive a power cut, and marks them as usable. Call it after the
// program that wrote them has ended.
func SealWorkDir(workDir, jobID string) error {
	if err := ValidateWorkDirMarker(workDir, jobID); err != nil {
		return err
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := dropUncountedFragment(workDir, entry.Name()); err != nil {
			return err
		}
	}
	if entries, err = os.ReadDir(workDir); err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if err := flushFile(filepath.Join(workDir, entry.Name())); err != nil {
			return fmt.Errorf("flush %s: %w", entry.Name(), err)
		}
	}
	seal := filepath.Join(workDir, sealFilename)
	if err := os.WriteFile(seal, []byte(jobID), 0o644); err != nil {
		return err
	}
	if err := flushFile(seal); err != nil {
		_ = os.Remove(seal)
		return err
	}
	return nil
}

// dropUncountedFragment removes the partial file name.part when yt-dlp was stopped after it had added a fragment to it and
// before it had counted that fragment in name.ytdl. Continuing would add the fragment a second time.
func dropUncountedFragment(dir, name string) error {
	stem, isPart := strings.CutSuffix(name, ".part")
	if !isPart {
		return nil
	}
	part, count := filepath.Join(dir, name), filepath.Join(dir, stem+".ytdl")
	counted, err := os.Stat(count)
	if errors.Is(err, os.ErrNotExist) {
		return nil // not a file of fragments
	}
	if err != nil {
		return err
	}
	written, err := os.Stat(part)
	if err != nil {
		return err
	}
	if !written.ModTime().After(counted.ModTime()) {
		return nil
	}
	if err := os.Remove(part); err != nil {
		return err
	}
	return os.Remove(count)
}

// flushFile writes what Windows still holds in memory to the disk. Another program, such as a virus scanner, can keep the
// file for a moment.
func flushFile(path string) error {
	var err error
	for attempt := range 5 {
		if attempt > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		var f *os.File
		if f, err = os.OpenFile(path, os.O_RDWR, 0); err != nil {
			continue
		}
		if err = errors.Join(f.Sync(), f.Close()); err == nil {
			return nil
		}
	}
	return err
}

// WorkDirSealed reports whether a download of jobID can continue with the files in workDir.
func WorkDirSealed(workDir, jobID string) bool {
	data, err := os.ReadFile(filepath.Join(workDir, sealFilename))
	return err == nil && string(data) == jobID && ValidateWorkDirMarker(workDir, jobID) == nil
}

// OpenWorkDir prepares workDir for a program that is about to write to it. It reports whether that program finds usable
// unfinished files. Unusable ones are removed.
func OpenWorkDir(workDir, jobID string) (continues bool, err error) {
	if !WorkDirSealed(workDir, jobID) {
		return false, EmptyWorkDir(workDir, jobID)
	}
	if err := os.Remove(filepath.Join(workDir, sealFilename)); err != nil {
		return false, err
	}
	return true, nil
}

// EmptyWorkDir deletes everything in the work folder of jobID except its marker. A folder without the marker is refused.
func EmptyWorkDir(workDir, jobID string) error {
	entries, err := os.ReadDir(workDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := ValidateWorkDirMarker(workDir, jobID); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == WorkDirMarkerFilename {
			continue
		}
		if err := os.RemoveAll(filepath.Join(workDir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
