package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// sealFilename marks a work folder whose unfinished files are complete on the disk, so that a download can continue with
// them. It exists only while nothing writes to the folder. After a power cut it is missing: the files can then contain gaps
// that nobody would notice, and the download starts over.
const sealFilename = ".godownloader-sealed"

// useFilename says who is writing to a work folder: the job, the session of Windows, and the process of GoDownloader. When
// only GoDownloader crashes, Windows still writes all that the programs gave it to the disk. The files can then be used as long
// as the same session runs.
const useFilename = ".godownloader-open"

// session is replaced by tests.
var session = windowsSession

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
	// A long video can consist of thousands of small files. Drives handle several at once much faster than one by one.
	var (
		writers sync.WaitGroup
		slots   = make(chan struct{}, 16)
		failed  = make([]error, len(entries))
	)
	for i, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		slots <- struct{}{}
		writers.Go(func() {
			defer func() { <-slots }()
			if err := flushFile(filepath.Join(workDir, entry.Name())); err != nil {
				failed[i] = fmt.Errorf("flush %s: %w", entry.Name(), err)
			}
		})
	}
	writers.Wait()
	if err := errors.Join(failed...); err != nil {
		return err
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
		return false, ClearWorkDir(workDir, jobID)
	}
	if err := os.Remove(filepath.Join(workDir, sealFilename)); err != nil {
		return false, err
	}
	return true, nil
}

// NoteWorkDirUse notes that a program of this GoDownloader is about to write to workDir. That program must end together with
// GoDownloader, and its files must be usable after it was stopped at any moment. Without the note they are not used after a
// crash.
func NoteWorkDirUse(workDir, jobID string) error {
	current := session()
	if current == "" {
		return errors.New("the session of Windows is unknown")
	}
	start, err := ownStart()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(workDir, useFilename), fmt.Appendf(nil, "%s\n%s\n%d %d\n", jobID, current, os.Getpid(), start), 0o644)
}

// EndWorkDirUse removes the note after the program has ended, whether or not its files are used again.
func EndWorkDirUse(workDir string) error {
	err := os.Remove(filepath.Join(workDir, useFilename))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// readUse returns the process of GoDownloader that wrote to workDir when it crashed in this session of Windows.
func readUse(workDir, jobID string) (process int, start int64, ok bool) {
	current := session()
	data, err := os.ReadFile(filepath.Join(workDir, useFilename))
	if err != nil || current == "" || ValidateWorkDirMarker(workDir, jobID) != nil {
		return 0, 0, false
	}
	owner, ok := strings.CutPrefix(string(data), jobID+"\n"+current+"\n")
	if !ok || !strings.HasSuffix(owner, "\n") {
		return 0, 0, false
	}
	n, err := fmt.Sscan(owner, &process, &start)
	return process, start, err == nil && n == 2
}

// WorkDirInterrupted reports whether GoDownloader crashed while a program wrote to workDir, and Windows has been running since.
// Call WaitForWorkDir before using the files.
func WorkDirInterrupted(workDir, jobID string) bool {
	_, _, ok := readUse(workDir, jobID)
	return ok && !WorkDirSealed(workDir, jobID)
}

// WaitForWorkDir returns nil when nothing writes to an interrupted workDir any more. Windows closes the job object of the
// download program (see the process package) before the process of GoDownloader counts as ended, and that stops the program and
// all it has started. They run no code from then on, but can have their files open for a moment longer.
func WaitForWorkDir(workDir, jobID string, timeout time.Duration) error {
	process, start, ok := readUse(workDir, jobID)
	if !ok || process == os.Getpid() {
		return errors.New("the folder was not left by a crash of GoDownloader")
	}
	deadline := time.Now().Add(timeout)
	if err := waitForProcess(process, start, deadline); err != nil {
		return fmt.Errorf("the former GoDownloader: %w", err)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if err := waitForFile(filepath.Join(workDir, entry.Name()), deadline); err != nil {
			return fmt.Errorf("%s is in use: %w", entry.Name(), err)
		}
	}
	return nil
}

// clearWait is how long ClearWorkDir waits for files that are in use.
const clearWait = 5 * time.Second

// ClearWorkDir is EmptyWorkDir for a download that starts over. After a crash of GoDownloader the program that was writing can
// have its files open for a moment longer.
func ClearWorkDir(workDir, jobID string) error {
	for deadline := time.Now().Add(clearWait); ; time.Sleep(50 * time.Millisecond) {
		err := EmptyWorkDir(workDir, jobID)
		if err == nil || !isHeldOpen(err) || time.Now().After(deadline) {
			return err
		}
	}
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
