package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"downloader/internal/buildinfo"
	"downloader/internal/updater"
)

// runUpdateHelper is the --apply-update mode: install a verified update for the closed application (see
// internal/updater). It runs from a copy of GoDownloader.exe so the installer can replace the installed program.
func runUpdateHelper(planPath string) int {
	res, err := updater.RunHelperFromFile(planPath)
	if err != nil {
		log.Printf("update helper: %v", err)
		return 1
	}
	log.Printf("update helper: %s -> %s: %s %s", res.From, res.To, res.Outcome, res.Reason)
	if res.Outcome != updater.OutcomeUpdated {
		return 1
	}
	return 0
}

// newUpdateService creates the update service for the running desktop application. Updates are offered only for
// a release build running from its installed location (the installer always installs there).
func newUpdateService(dataRoot, dbPath string, quit func()) *updater.Service {
	self, _ := os.Executable()
	svc := updater.NewService(updater.Options{
		CurrentVersion: buildinfo.Current().Version,
		DataDir:        dataRoot,
		DBPath:         dbPath,
		TargetExe:      self,
		Key:            updater.PublicKey(),
	})
	svc.Quit = quit
	if reason := installedCopyProblem(self, installLocation()); reason != "" {
		svc.MarkUnsupported(reason)
	}
	// A pending update waits for this report before it is considered successful.
	updater.MarkHealthy(svc.StateDir(), buildinfo.Current().Version)
	return svc
}

// installedCopyProblem explains why the running program cannot be updated in place ("" when it can).
func installedCopyProblem(self, installDir string) string {
	if installDir == "" {
		return "Updates apply to installed copies of GoDownloader (no installation was found)."
	}
	rel, err := filepath.Rel(filepath.Clean(installDir), filepath.Clean(self))
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) || !strings.EqualFold(rel, "GoDownloader.exe") {
		return "Updates apply to the installed copy of GoDownloader; this copy runs from another folder."
	}
	return ""
}

func (s *DesktopService) GetUpdateStatus() updater.Status {
	if s.updates == nil {
		return updater.Status{State: updater.StateUnsupported, Reason: "Updates are not available."}
	}
	return s.updates.Status()
}

func (s *DesktopService) CheckForUpdate() updater.Status {
	if s.updates == nil {
		return s.GetUpdateStatus()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return s.updates.Check(ctx)
}

func (s *DesktopService) DownloadUpdate() updater.Status {
	if s.updates == nil {
		return s.GetUpdateStatus()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return s.updates.Download(ctx)
}

// InstallUpdate closes GoDownloader and installs the downloaded update; GoDownloader restarts by itself. Running
// downloads are checkpointed by the normal shutdown and continue after the restart.
func (s *DesktopService) InstallUpdate() error {
	if s.updates == nil {
		return errors.New("updates are not available")
	}
	return s.updates.Install()
}

// runTriggeredUpdate is the --trigger-update command (sent to the running instance): the same steps as clicking
// Check, Download and Install in Settings > About. Only a validly signed newer release is installed.
func (s *DesktopService) runTriggeredUpdate() {
	st := s.CheckForUpdate()
	log.Printf("update: check -> %s %s %s", st.State, st.AvailableVersion, st.Error)
	if st.State != updater.StateAvailable {
		return
	}
	st = s.DownloadUpdate()
	log.Printf("update: download -> %s %s", st.State, st.Error)
	if st.State != updater.StateReady {
		return
	}
	if err := s.InstallUpdate(); err != nil {
		log.Printf("update: install -> %v", err)
	}
}
