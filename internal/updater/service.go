package updater

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// States of the update service.
const (
	StateUnsupported = "unsupported" // development build or not an installed copy: updates are not offered
	StateIdle        = "idle"
	StateChecking    = "checking"
	StateUpToDate    = "up_to_date"
	StateAvailable   = "available"
	StateDownloading = "downloading"
	StateReady       = "ready" // installer downloaded and verified
	StateInstalling  = "installing"
	StateError       = "error"
)

// Status is what the UI shows.
type Status struct {
	State            string     `json:"state"`
	CurrentVersion   string     `json:"currentVersion"`
	AvailableVersion string     `json:"availableVersion,omitempty"`
	Notes            string     `json:"notes,omitempty"`
	Error            string     `json:"error,omitempty"`
	Downloaded       int64      `json:"downloaded,omitempty"`
	Total            int64      `json:"total,omitempty"`
	LastChecked      *time.Time `json:"lastChecked,omitempty"`
	LastResult       *Result    `json:"lastResult,omitempty"`
	Reason           string     `json:"reason,omitempty"` // why updates are unsupported
}

// Service checks for, downloads and installs updates. It is safe for concurrent use.
type Service struct {
	client     *Client
	current    Version
	currentRaw string
	stateDir   string
	dbPath     string
	targetExe  string

	mu        sync.Mutex
	status    Status
	available *Available
	installer string

	// StartHelper launches the update helper; Quit closes the application gracefully. Replaceable for tests.
	StartHelper func(helperExe, planPath string) error
	Quit        func()
	SelfExe     func() (string, error)
}

// Options configure NewService.
type Options struct {
	CurrentVersion string
	DataDir        string // <data root>; updates live in <data root>/updates
	DBPath         string
	TargetExe      string // the installed GoDownloader.exe ("" = this executable)
	Key            ed25519.PublicKey
	Client         *Client // nil = GitHub with Key
}

// NewService returns the update service. Updates are unsupported for development builds (no release version) and
// when no update key is built in.
func NewService(o Options) *Service {
	s := &Service{
		currentRaw: o.CurrentVersion,
		stateDir:   filepath.Join(o.DataDir, "updates"),
		dbPath:     o.DBPath,
		targetExe:  o.TargetExe,
		client:     o.Client,
		SelfExe:    os.Executable,
		StartHelper: func(helperExe, planPath string) error {
			cmd := exec.Command(helperExe, HelperFlag, planPath)
			if err := cmd.Start(); err != nil {
				return err
			}
			return cmd.Process.Release()
		},
	}
	if s.client == nil {
		s.client = NewClient(o.Key)
	}
	s.status = Status{State: StateIdle, CurrentVersion: o.CurrentVersion, LastResult: LastResult(s.stateDir)}
	v, err := ParseVersion(o.CurrentVersion)
	switch {
	case err != nil:
		s.status.State, s.status.Reason = StateUnsupported, "Updates are available in released builds only."
	case len(s.client.Key) != ed25519.PublicKeySize:
		s.status.State, s.status.Reason = StateUnsupported, "This build has no update key."
	}
	s.current = v
	return s
}

// MarkUnsupported turns updates off with a reason shown to the user.
func (s *Service) MarkUnsupported(reason string) {
	s.set(func(st *Status) { st.State, st.Reason = StateUnsupported, reason })
}

// StateDir is <data root>/updates.
func (s *Service) StateDir() string { return s.stateDir }

// Status returns the current status.
func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *Service) set(f func(*Status)) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.status)
	return s.status
}

// Check looks for a newer signed release.
func (s *Service) Check(ctx context.Context) Status {
	s.mu.Lock()
	if s.status.State == StateUnsupported || s.status.State == StateDownloading || s.status.State == StateInstalling {
		st := s.status
		s.mu.Unlock()
		return st
	}
	s.status.State, s.status.Error = StateChecking, ""
	s.mu.Unlock()

	av, err := s.client.Latest(ctx, s.current)
	now := time.Now()
	return s.set(func(st *Status) {
		st.LastChecked = &now
		switch {
		case err != nil:
			st.State, st.Error = StateError, err.Error()
		case av == nil:
			st.State, st.AvailableVersion, st.Notes = StateUpToDate, "", ""
			s.available = nil
		default:
			s.available = av
			st.State, st.AvailableVersion, st.Notes = StateAvailable, av.Manifest.Version, av.Manifest.Notes
			st.Downloaded, st.Total = 0, av.Manifest.Installer.Size
		}
	})
}

// Download fetches and verifies the installer of the available release.
func (s *Service) Download(ctx context.Context) Status {
	s.mu.Lock()
	av := s.available
	if av == nil || (s.status.State != StateAvailable && s.status.State != StateError) {
		st := s.status
		s.mu.Unlock()
		return st
	}
	s.status.State, s.status.Error, s.status.Downloaded = StateDownloading, "", 0
	s.mu.Unlock()

	dir := filepath.Join(s.stateDir, av.Manifest.Version)
	path, err := s.client.Download(ctx, av, dir, func(done, total int64) {
		s.set(func(st *Status) { st.Downloaded, st.Total = done, total })
	})
	return s.set(func(st *Status) {
		if err != nil {
			st.State, st.Error = StateError, err.Error()
			return
		}
		s.installer = path
		st.State, st.Downloaded = StateReady, st.Total
	})
}

// Install hands the verified installer to the update helper and closes the application. The helper waits for the
// application to exit, installs, and restarts GoDownloader (rolling back on failure).
func (s *Service) Install() error {
	s.mu.Lock()
	if s.status.State != StateReady || s.installer == "" || s.available == nil {
		s.mu.Unlock()
		return errors.New("no verified update is ready to install")
	}
	installer, to := s.installer, s.available.Manifest.Version
	s.status.State = StateInstalling
	s.mu.Unlock()

	fail := func(err error) error {
		s.set(func(st *Status) { st.State, st.Error = StateError, err.Error() })
		return err
	}
	self, err := s.SelfExe()
	if err != nil {
		return fail(err)
	}
	target := s.targetExe
	if target == "" {
		target = self
	}
	// The helper runs from a copy: the installer replaces the installed GoDownloader.exe.
	helperExe := filepath.Join(s.stateDir, "helper", "GoDownloader-update-helper.exe")
	if err := copyFile(self, helperExe); err != nil {
		return fail(err)
	}
	plan := Plan{
		FromVersion: s.currentRaw, ToVersion: to, Installer: installer, TargetExe: target,
		DBPath: s.dbPath, WaitPID: os.Getpid(), StateDir: s.stateDir, CreatedAt: time.Now(),
	}
	planPath := filepath.Join(s.stateDir, planFile)
	if err := writeJSON(planPath, plan); err != nil {
		return fail(err)
	}
	if err := s.StartHelper(helperExe, planPath); err != nil {
		_ = os.Remove(planPath)
		return fail(err)
	}
	if s.Quit != nil {
		go s.Quit()
	}
	return nil
}

// Run checks at start and then daily until ctx ends (notifying only; nothing is downloaded automatically).
func (s *Service) Run(ctx context.Context, initialDelay, interval time.Duration) {
	if s.Status().State == StateUnsupported {
		return
	}
	timer := time.NewTimer(initialDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			s.Check(c)
			cancel()
			timer.Reset(interval)
		}
	}
}
