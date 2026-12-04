package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"downloader/internal/job"
	"downloader/internal/securestore"
)

// The master-key lookup used by every core in this package must not touch the user's real credential.
func TestReviewCovMasterKeyTargetIsIsolated(t *testing.T) {
	target := os.Getenv("GODOWNLOADER_KEY_TARGET")
	if target == "" || target == securestore.DefaultTargetName {
		t.Fatalf("tests resolve the real master key target %q", target)
	}
}

// Without a lifecycle coordinator, desktop preferences read close-to-tray from the persisted settings.
func TestReviewCovDesktopPreferencesFromSettings(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	prefs, err := svc.SetCloseToTray(false)
	if err != nil {
		t.Fatalf("SetCloseToTray: %v", err)
	}
	if prefs.CloseToTray || prefs.AutostartEnabled {
		t.Fatalf("prefs after disabling close-to-tray = %+v", prefs)
	}
	stored, err := a.Settings().GetCloseToTray(context.Background())
	if err != nil || stored {
		t.Fatalf("close-to-tray not persisted: %v %v", stored, err)
	}

	prefs, err = svc.SetCloseToTray(true)
	if err != nil || !prefs.CloseToTray {
		t.Fatalf("re-enable: %v %+v", err, prefs)
	}
}

// When the temp directory is unusable, UploadTorrent reports a typed internal error and creates no job.
func TestReviewCovUploadTorrentTempFileFailure(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv("TMP", missing)
	t.Setenv("TEMP", missing)
	t.Setenv("TMPDIR", missing)

	_, err := svc.UploadTorrent("a.torrent", base64.StdEncoding.EncodeToString([]byte("d8:announce0:e")), "", "", "", "", "", nil)
	wantIPCCode(t, err, job.ErrInternalError)
	jobs, err := a.Manager().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("job created despite the save failure: %d", len(jobs))
	}
}
