package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"downloader/internal/job"
)

// ShowJobFile opens the folder of a download in Explorer with the finished file selected. A torrent, or a download
// without a finished file, opens its folder.
func (s *DesktopService) ShowJobFile(id string) error {
	path, isFile, err := s.jobLocation(id)
	if err != nil {
		return err
	}
	if err := showInExplorer(path, isFile); err != nil {
		return makeIPCError(job.ErrInternalError, "Windows Explorer could not be started.")
	}
	return nil
}

// jobLocation resolves what ShowJobFile opens. The path comes from the stored job, never from the page, and a file
// outside the folder of its download is not opened.
func (s *DesktopService) jobLocation(id string) (path string, isFile bool, err error) {
	ctx := context.Background()
	j, err := s.app.Manager().Get(ctx, id)
	if err != nil {
		return "", false, toIPCError(err)
	}
	if j == nil {
		return "", false, makeIPCError(job.ErrJobNotFound, "This download is no longer in the list.")
	}
	folder := j.DestinationDir
	if folder == "" { // stored before downloads had their own folder
		folder = s.app.Manager().GetEffectiveDefaultDownloadDir(ctx)
	}
	folder = filepath.Clean(folder)

	path = folder
	if j.Type != job.TypeTorrent && j.FinalPath != "" {
		path = filepath.Clean(j.FinalPath)
	}
	if path == folder {
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			return "", false, makeIPCError("FILE_NOT_FOUND", "The folder "+folder+" was not found.")
		}
		return folder, false, nil
	}

	inside, err := filepath.Rel(folder, path)
	if err != nil || !filepath.IsLocal(inside) {
		return "", false, makeIPCError("FILE_NOT_FOUND", "The file is no longer in "+folder+".")
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return "", false, makeIPCError("FILE_NOT_FOUND", "The file is no longer in "+folder+".")
	} else if err != nil {
		return "", false, makeIPCError("FILE_NOT_FOUND", "GoDownloader cannot open "+folder+". Check that the drive is connected.")
	}
	return path, true, nil
}

// PickFolder shows the Windows folder dialog, starting in current when that folder exists. An empty result means that
// the user cancelled.
func (s *DesktopService) PickFolder(current string) (string, error) {
	s.mu.Lock()
	wailsApp, window := s.wailsApp, s.mainWindow
	s.mu.Unlock()
	if wailsApp == nil || wailsApp.Dialog == nil {
		return "", makeIPCError(job.ErrInternalError, "The folder dialog is not available.")
	}
	dialog := wailsApp.Dialog.OpenFile().
		SetTitle("Choose a folder").
		CanChooseDirectories(true).
		CanChooseFiles(false).
		SetDirectory(existingFolder(current))
	if window != nil {
		dialog.AttachToWindow(window)
	}
	return pickedFolder(dialog.PromptForSingleSelection())
}

// existingFolder returns folder, or "" when the dialog cannot start there: it refuses to open in a missing folder.
func existingFolder(folder string) string {
	folder = strings.TrimSpace(folder)
	if !filepath.IsAbs(folder) {
		return ""
	}
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		return ""
	}
	return folder
}

// pickedFolder maps the answer of the dialog.
func pickedFolder(path string, err error) (string, error) {
	if err == nil {
		return path, nil
	}
	if dialogCancelled(err) {
		return "", nil
	}
	return "", makeIPCError(job.ErrInternalError, "The folder dialog could not be opened.")
}

// dialogCancelled recognises Cancel, which Wails reports as an error of a package it does not export.
func dialogCancelled(err error) bool {
	return err != nil && strings.Contains(err.Error(), "cancelled by user")
}
