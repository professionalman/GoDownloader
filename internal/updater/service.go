package updater

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"downloader/internal/storage"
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

const (
	// checkRetry is the pause after a failed automatic check; when the second attempt fails too, the next one is the
	// daily check.
	checkRetry = 30 * time.Minute
	// planMaxAge is longer than a helper can take, so an older plan belongs to a helper that was interrupted.
	planMaxAge = 15 * time.Minute
)

// Status is what the UI shows.
type Status struct {
	State            string     `json:"state"`
	CurrentVersion   string     `json:"currentVersion"`
	AvailableVersion string     `json:"availableVersion,omitempty"`
	Notes            string     `json:"notes,omitempty"`
	Error            string     `json:"error,omitempty"` // in the states available and ready: the last attempt failed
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
	installer string // verified installer of available, in the states ready and installing

	// StartHelper launches the update helper; Quit closes the application gracefully. Replaceable for tests.
	StartHelper func(helperExe, planPath string) error
	Quit        func()
	SelfExe     func() (string, error)

	checkRetry, planMaxAge time.Duration
	freeOnDrive            func(path string) (drive string, free int64, err error)
}

// Options configure NewService.
type Options struct {
	CurrentVersion string
	DataDir        string // <data root>; updates live in <data root>/updates
	DBPath         string
	TargetExe      string // the installed GoDownloader.exe ("" = this executable)
	Keys           []ed25519.PublicKey
	Client         *Client // nil = GitHub with Keys
}

// NewService returns the update service. Updates are unsupported for development builds (no release version) and
// when no update key is built in.
func NewService(o Options) *Service {
	s := &Service{
		currentRaw: o.CurrentVersion,
		stateDir:   filepath.Join(o.DataDir, "updates"),
		dbPath:     o.DBPath,
		targetExe:  o.TargetExe,
		checkRetry: checkRetry,
		planMaxAge: planMaxAge,
		client:     o.Client,
		SelfExe:    os.Executable,

		freeOnDrive: storage.FreeOnDrive,
		StartHelper: func(helperExe, planPath string) error {
			cmd := exec.Command(helperExe, HelperFlag, planPath)
			if err := cmd.Start(); err != nil {
				return err
			}
			return cmd.Process.Release()
		},
	}
	if s.client == nil {
		s.client = NewClient(o.Keys)
	}
	s.status = Status{State: StateIdle, CurrentVersion: o.CurrentVersion}
	v, err := ParseVersion(o.CurrentVersion)
	switch {
	case err != nil:
		s.status.State, s.status.Reason = StateUnsupported, "Updates are available in released builds only."
	case len(s.client.Keys) == 0:
		s.status.State, s.status.Reason = StateUnsupported, "This build has no update key."
	}
	s.current = v
	return s
}

// MarkUnsupported turns updates off with a reason shown to the user.
func (s *Service) MarkUnsupported(reason string) {
	s.set(func(st *Status) { st.State, st.Reason = StateUnsupported, reason })
}

// Status returns the current status. The result of the last update is read each time: the helper writes it after the
// new version has started.
func (s *Service) Status() Status {
	s.mu.Lock()
	st := s.status
	s.mu.Unlock()
	st.LastResult = LastResult(s.stateDir)
	return st
}

// ReportHealthy tells an update helper that waits for it that this version works. The application calls it when its
// page has loaded and can reach the core, because a version whose window stays empty must be rolled back.
func (s *Service) ReportHealthy() {
	MarkHealthy(s.stateDir, s.currentRaw)
}

func (s *Service) set(f func(*Status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.status)
}

// Check looks for a newer signed release. A release that is already known stays known, whatever the check finds: only a
// newer one replaces it.
func (s *Service) Check(ctx context.Context) Status {
	busy := false
	s.set(func(st *Status) {
		switch st.State {
		case StateUnsupported, StateDownloading, StateInstalling:
			busy = true
		case StateAvailable, StateReady:
		default:
			st.State, st.Error = StateChecking, ""
		}
	})
	if busy {
		return s.Status()
	}

	av, err := s.client.Latest(ctx, s.current)
	if err != nil {
		log.Printf("update check: %v", err)
	}
	now := time.Now()
	s.set(func(st *Status) {
		st.LastChecked = &now
		if st.State == StateDownloading || st.State == StateInstalling {
			return // the user went on with the known release while the check was running
		}
		st.Error = ""
		if err != nil {
			st.Error = userText("Could not check for updates", err, "GoDownloader tries again later.")
		}
		switch {
		case av != nil && s.replacesKnown(av):
			s.available, s.installer = av, ""
			st.State, st.AvailableVersion, st.Notes = StateAvailable, av.Manifest.Version, av.Manifest.Notes
			st.Downloaded, st.Total = 0, av.Manifest.Installer.Size
		case s.available != nil:
			if av != nil && av.Manifest.Version == s.available.Manifest.Version {
				// The same installer, but its files may have been uploaded again under new addresses.
				s.available, st.Notes = av, av.Manifest.Notes
			}
		case err != nil:
			st.State = StateError
		default:
			st.State = StateUpToDate
		}
	})
	return s.Status()
}

// replacesKnown reports whether av is newer than the known release, or the same version with another installer.
func (s *Service) replacesKnown(av *Available) bool {
	if s.available == nil {
		return true
	}
	known, _ := ParseVersion(s.available.Manifest.Version)
	found, _ := ParseVersion(av.Manifest.Version)
	order := found.Compare(known)
	return order > 0 || order == 0 && av.Manifest.Installer != s.available.Manifest.Installer
}

// Download fetches and verifies the installer of the available release.
func (s *Service) Download(ctx context.Context) Status {
	s.mu.Lock()
	av := s.available
	if av == nil || s.status.State != StateAvailable {
		s.mu.Unlock()
		return s.Status()
	}
	s.status.State, s.status.Error, s.status.Downloaded = StateDownloading, "", 0
	s.mu.Unlock()

	_, target, err := s.programs()
	if err == nil {
		err = s.checkSpace(av, target)
	}
	var path string
	if err == nil {
		path, err = s.client.Download(ctx, av, filepath.Join(s.stateDir, av.Manifest.Version), func(done, total int64) {
			s.set(func(st *Status) { st.Downloaded, st.Total = done, total })
		})
	}
	s.set(func(st *Status) {
		if err != nil {
			log.Printf("update download: %v", err)
			st.State, st.Error = StateAvailable, userText("The update could not be downloaded", err, "Try again.")
			return
		}
		s.installer = path
		st.State, st.Downloaded = StateReady, st.Total
	})
	return s.Status()
}

// programs returns the running program and the installed one that an update replaces.
func (s *Service) programs() (self, target string, err error) {
	self, err = s.SelfExe()
	target = s.targetExe
	if target == "" {
		target = self
	}
	return self, target, err
}

// Install hands the verified installer to the update helper and closes the application. The helper waits for the
// application to exit, installs, and restarts GoDownloader (rolling back on failure). An error is a text for the user.
func (s *Service) Install() error {
	s.mu.Lock()
	if s.status.State != StateReady || s.installer == "" || s.available == nil {
		s.mu.Unlock()
		return errors.New("no verified update is ready to install")
	}
	installer, av := s.installer, s.available
	s.status.State = StateInstalling
	s.mu.Unlock()

	fail := func(err error) error {
		log.Printf("update installation: %v", err)
		text := userText("The update could not be started", err, "Try again.")
		s.set(func(st *Status) { st.State, st.Error = StateReady, text })
		return errors.New(text)
	}
	self, target, err := s.programs()
	if err != nil {
		return fail(err)
	}
	if err := s.checkSpace(av, target); err != nil {
		return fail(err)
	}
	// The helper runs from a copy: the installer replaces the installed GoDownloader.exe.
	helperExe := filepath.Join(s.stateDir, "helper", "GoDownloader-update-helper.exe")
	if err := copyFile(self, helperExe); err != nil {
		return fail(err)
	}
	plan := Plan{
		FromVersion: s.currentRaw, ToVersion: av.Manifest.Version, Installer: installer, TargetExe: target,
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

// finishInterrupted removes the plan of an update whose helper was interrupted, for example by a power cut, and records
// how it ended: the installer replaces the program in one step, so the running version tells. starting is true while the
// application starts.
func (s *Service) finishInterrupted(starting bool) {
	path := filepath.Join(s.stateDir, planFile)
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	// The age is absolute: after a change of the clock a plan can lie in the future.
	if time.Since(info.ModTime()).Abs() < s.planMaxAge {
		return // its helper may still be at work
	}
	var p Plan
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	last := LastResult(s.stateDir)
	switch {
	case err != nil:
		log.Printf("update: an unreadable plan was removed: %v", err)
	case last != nil && last.To == p.ToVersion && !last.At.Before(p.CreatedAt):
		// The helper finished; only the removal of the plan was interrupted.
	case starting && p.ToVersion == s.currentRaw:
		return // when the PC slept during the update, a helper still waits for the health report, which needs the plan
	default:
		res := Result{From: p.FromVersion, To: p.ToVersion, Outcome: OutcomeUpdated, At: time.Now()}
		if p.ToVersion != s.currentRaw {
			res.Outcome = OutcomeFailed
			res.Reason = "the update was interrupted; GoDownloader " + s.currentRaw + " is still installed"
		}
		log.Printf("update: interrupted %s -> %s: %s", res.From, res.To, res.Outcome)
		if err := writeJSON(filepath.Join(s.stateDir, resultFile), res); err != nil {
			log.Printf("update: the result was not stored: %v", err)
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("update: the old plan was not removed: %v", err)
	}
}

// Run checks at start and then daily until ctx ends (notifying only; nothing is downloaded automatically).
func (s *Service) Run(ctx context.Context, initialDelay, interval time.Duration) {
	if s.Status().State == StateUnsupported {
		return
	}
	s.finishInterrupted(true)
	interrupted := time.NewTimer(s.planMaxAge)
	defer interrupted.Stop()
	timer := time.NewTimer(initialDelay)
	defer timer.Stop()
	retried := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-interrupted.C:
			s.finishInterrupted(false)
		case <-timer.C:
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			failed := s.Check(c).Error != ""
			cancel()
			retried = failed && !retried
			if retried {
				timer.Reset(s.checkRetry)
			} else {
				timer.Reset(interval)
			}
		}
	}
}
