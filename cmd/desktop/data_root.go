package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"

	"downloader/internal/database"
)

// DataRootInfo holds metadata about resolved desktop data directories.
type DataRootInfo struct {
	ExecutablePath   string `json:"executablePath"`
	WorkingDir       string `json:"workingDir"`
	ResolvedDataRoot string `json:"resolvedDataRoot"`
	IsDeterministic  bool   `json:"isDeterministic"`
}

// desktopDataRootPath returns the deterministic per-user Windows application data root (%APPDATA%\GoDownloader),
// completely independent of launch CWD.
func desktopDataRootPath() (string, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		appData = filepath.Join(home, "AppData", "Roaming")
	}

	return filepath.Join(appData, "GoDownloader"), nil
}

// ResolveDesktopDataRoot returns the data root and creates it with its subfolders.
func ResolveDesktopDataRoot() (string, error) {
	dataRoot, err := desktopDataRootPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dataRoot, 0755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dataRoot, "data"), 0755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dataRoot, "data", "torrents"), 0755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dataRoot, "downloads"), 0755); err != nil {
		return "", err
	}

	return dataRoot, nil
}

// chooseDownloadDir returns the default download folder for this start. Files of a new user go to a folder inside
// Downloads, where people look for them; isNew then tells the caller to store it once the core runs. Everybody else
// keeps <dataRoot>\downloads, which a folder stored in the settings overrides later.
func chooseDownloadDir(dataRoot, dbPath string, userDownloads func() (string, error)) (dir string, isNew bool) {
	old := filepath.Join(dataRoot, "downloads")
	if os.Getenv("DOWNLOAD_DIR") != "" || !isNewUser(dbPath, old) {
		return old, false
	}
	downloads, err := userDownloads()
	if err == nil {
		dir = filepath.Join(downloads, "GoDownloader")
		err = prepareWritableDir(dir)
	}
	if err != nil {
		log.Printf("Desktop: the Downloads folder cannot be used, files go to %s: %v", old, err)
		return old, false
	}
	return dir, true
}

// isNewUser reports whether nothing was downloaded and no download folder was chosen yet. A database alone does not
// count: a first start may have ended before the folder was stored.
func isNewUser(dbPath, oldDownloads string) bool {
	info, err := database.Inspect(dbPath)
	if err != nil || info.UserVersion > database.SchemaLevel || info.DownloadDirectory != "" || info.Jobs > 0 {
		return false
	}
	entries, err := os.ReadDir(oldDownloads)
	return errors.Is(err, os.ErrNotExist) || (err == nil && len(entries) == 0)
}

// prepareWritableDir creates dir and proves with a small file that programs may write to it: Windows can protect
// personal folders from programs it does not know.
func prepareWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".godownloader-test-*")
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString("test")
	return errors.Join(writeErr, f.Close(), os.Remove(f.Name()))
}
