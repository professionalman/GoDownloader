package main

import (
	"path/filepath"
	"testing"

	"downloader/internal/updater"
)

func TestInstalledCopyProblem(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Programs", "GoDownloader")
	if r := installedCopyProblem(filepath.Join(dir, "GoDownloader.exe"), dir); r != "" {
		t.Fatalf("installed copy refused: %s", r)
	}
	if r := installedCopyProblem(filepath.Join(dir, "godownloader.EXE"), dir); r != "" {
		t.Fatalf("case differences must not matter on Windows: %s", r)
	}
	for _, self := range []string{filepath.Join(t.TempDir(), "GoDownloader.exe"), filepath.Join(dir, "sub", "GoDownloader.exe"), filepath.Join(dir, "other.exe")} {
		if installedCopyProblem(self, dir) == "" {
			t.Errorf("%s accepted as the installed copy", self)
		}
	}
	if installedCopyProblem(filepath.Join(dir, "GoDownloader.exe"), "") == "" {
		t.Error("no installation must mean no updates")
	}
}

func TestUpdateServiceForDevelopmentBuild(t *testing.T) {
	root := t.TempDir()
	s := &DesktopService{}
	if st := s.GetUpdateStatus(); st.State != updater.StateUnsupported {
		t.Fatalf("%+v", st)
	}
	if st := s.CheckForUpdate(); st.State != updater.StateUnsupported {
		t.Fatalf("%+v", st)
	}
	if st := s.DownloadUpdate(); st.State != updater.StateUnsupported {
		t.Fatalf("%+v", st)
	}
	if err := s.InstallUpdate(); err == nil {
		t.Fatal("install without updates accepted")
	}
	s.updates = newUpdateService(root, filepath.Join(root, "d.db"), func() {})
	if st := s.GetUpdateStatus(); st.State != updater.StateUnsupported || st.Reason == "" {
		t.Fatalf("a test binary (development version, not installed) must not offer updates: %+v", st)
	}
	if runUpdateHelper(filepath.Join(root, "no-plan.json")) != 1 {
		t.Fatal("helper without a plan must fail")
	}
}

func TestTriggeredUpdateWithoutUpdatesDoesNothing(t *testing.T) {
	(&DesktopService{}).runTriggeredUpdate() // unsupported: returns after the check
}
