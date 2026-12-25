//go:build windows

package main

import "golang.org/x/sys/windows"

// userDownloadsFolder returns the Downloads folder of the user, wherever Windows or OneDrive has put it.
func userDownloadsFolder() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Downloads, windows.KF_FLAG_DEFAULT)
}
