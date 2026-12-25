//go:build !windows

package storage

import (
	"errors"
	"time"
)

// Only Windows ends the download program together with GoDownloader. Elsewhere it could still be writing after a crash, so the
// session is unknown and the download starts over.
func windowsSession() string { return "" }

func ownStart() (int64, error) { return 0, errors.ErrUnsupported }

func waitForProcess(int, int64, time.Time) error { return errors.ErrUnsupported }

func waitForFile(string, time.Time) error { return errors.ErrUnsupported }
