package job

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"downloader/internal/filename"
	"downloader/internal/networkpolicy"
	"downloader/internal/securestore"
	"downloader/internal/settings"
	"downloader/internal/sharelink"
	"downloader/internal/storage"

	"github.com/google/uuid"
)

// Manager is the central orchestrator for job lifecycle management.
// All state transitions go through the Manager.
type Manager struct {
	repo           IJobRepository
	engines        IEngineRegistry
	bus            IEventBus
	downloadDir    string
	dataDir        string
	torrentRepo    ITorrentRepository
	queueRepo      IQueueRepository
	execRepo       IExecutionRepository
	settings       *settings.SettingsService
	storageService storage.IStorageService
	categoryRepo   storage.ICategoryRepository
	trackerEntries ITrackerEntryProvider
	// retryChoices holds the confirmed file selection and seeding policy of torrent jobs being retried (OBS-11),
	// keyed by job ID, until their metadata is acquired again.
	retryChoices     sync.Map
	scheduler        *Scheduler
	resourceGovernor *ResourceGovernor

	metadataTimeoutSeconds int

	mu                              sync.RWMutex
	activeJobs                      map[string]*Job // id -> job (in-memory cache for active jobs)
	activeCancels                   map[string]context.CancelFunc
	activeAnalysisWorkers           map[string]*analysisWorker
	inFlightSelections              map[string]bool
	pendingMediaAnalysisResumptions []string
	appliedLimits                   map[string]int64
	terminalLocks                   map[string]*sync.Mutex
	seedingContinued                map[string]time.Time // see continueSeeding
	reconcileCancel                 context.CancelFunc
	reconcilerRunning               atomic.Bool
	stopping                        atomic.Bool // set by SignalStop: work that ends now was not cancelled by the user
	// dispatching holds job IDs whose dispatch (engine start + DOWNLOADING transition) is in flight.
	// cancelledDuringDispatch marks those whose cancellation committed meanwhile: the cancel then leaves the
	// transfer-lease release to endDispatch, which runs after the dispatch stopped any engine it started.
	// Both are guarded by mu, so exactly one side releases the lease after the engine is stopped.
	dispatching             map[string]bool
	cancelledDuringDispatch map[string]bool
	// stateLocks holds per-job locks (see jobStateLock); guarded by mu.
	stateLocks map[string]*sync.Mutex
	// skipSharedDataCleanup disables startup deletion of stale work directories when this runtime cannot prove
	// it owns the data directory (another runtime holds the data-directory cleanup lock).
	skipSharedDataCleanup bool

	monitor *Monitor
	// ended holds the jobs that an engine reported as ended and whose outcome was not read yet; guarded by mu. checkNow
	// tells the monitor about them.
	ended    map[string]bool
	checkNow chan struct{}

	fallbackCursor int64

	// Download times, see hours.go.
	hoursMu        sync.Mutex // held while running downloads are paused because of them
	hoursClosed    atomic.Bool
	hoursChanged   chan struct{}
	hoursIgnoredBy sync.Map // the IDs of the downloads that are not held back

	// saveLater collects, during the start only, the files whose copy to another drive goes on after the start, by job.
	saveLater       map[string]interruptedSaving
	recoverySummary RecoverySummary
}

// NewManager creates a new job manager.
func NewManager(repo IJobRepository, engines IEngineRegistry, bus IEventBus, downloadDir string, torrentRepo ITorrentRepository, dataDir ...string) *Manager {
	dDir := "./data"
	if len(dataDir) > 0 && dataDir[0] != "" {
		dDir = dataDir[0]
	}
	m := &Manager{
		repo:                            repo,
		engines:                         engines,
		bus:                             bus,
		downloadDir:                     downloadDir,
		dataDir:                         dDir,
		torrentRepo:                     torrentRepo,
		metadataTimeoutSeconds:          300,
		activeJobs:                      make(map[string]*Job),
		activeCancels:                   make(map[string]context.CancelFunc),
		activeAnalysisWorkers:           make(map[string]*analysisWorker),
		inFlightSelections:              make(map[string]bool),
		pendingMediaAnalysisResumptions: make([]string, 0),
		appliedLimits:                   make(map[string]int64),
		terminalLocks:                   make(map[string]*sync.Mutex),
		checkNow:                        make(chan struct{}, 1),
		hoursChanged:                    make(chan struct{}, 1),
	}
	return m
}

func (m *Manager) SetMetadataTimeoutSeconds(sec int) {
	if sec < 1 {
		sec = 300
	}
	if sec > 3600 {
		sec = 3600
	}
	m.mu.Lock()
	m.metadataTimeoutSeconds = sec
	m.mu.Unlock()
}

func (m *Manager) getMetadataTimeoutSeconds() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.metadataTimeoutSeconds <= 0 {
		return 300
	}
	return m.metadataTimeoutSeconds
}

// GetDefaultDownloadDir returns the manager's fallback default download directory.
func (m *Manager) GetDefaultDownloadDir() string {
	return m.downloadDir
}

// GetEffectiveDefaultDownloadDir returns the effective default download directory from StorageService or SettingsService.
func (m *Manager) GetEffectiveDefaultDownloadDir(ctx context.Context) string {
	if m.storageService != nil {
		return m.storageService.GetEffectiveDefaultDownloadDir(ctx)
	}
	if m.settings != nil {
		if st, err := m.settings.GetSettings(ctx); err == nil {
			return st.Storage.EffectiveDefaultDownloadDirectory
		}
	}
	if abs, err := filepath.Abs(m.downloadDir); err == nil {
		return abs
	}
	return m.downloadDir
}

// SetQueueRepository wires the queue repository.
func (m *Manager) SetQueueRepository(queueRepo IQueueRepository) {
	m.queueRepo = queueRepo
}

// SetSettingsService wires the settings service.
func (m *Manager) SetSettingsService(s *settings.SettingsService) {
	m.settings = s
}

// SetStorageService wires the storage service.
func (m *Manager) SetStorageService(svc storage.IStorageService) {
	m.storageService = svc
}

// SetCategoryRepository wires the category repository.
func (m *Manager) SetCategoryRepository(catRepo storage.ICategoryRepository) {
	m.categoryRepo = catRepo
}

// SetExecutionRepository wires the execution/finalization repository.
func (m *Manager) SetExecutionRepository(execRepo IExecutionRepository) {
	m.execRepo = execRepo
}

type ITrackerEntryProvider interface {
	EnabledEntries(ctx context.Context) ([]string, error)
}

func (m *Manager) SetTrackerEntryProvider(provider ITrackerEntryProvider) {
	m.trackerEntries = provider
}

func (m *Manager) prepareJobForActivation(ctx context.Context, j *Job) error {
	return m.hydrateTorrentState(ctx, j)
}

// SetScheduler wires the scheduler instance.
func (m *Manager) SetScheduler(s *Scheduler) {
	m.mu.Lock()
	m.scheduler = s
	gov := m.resourceGovernor
	m.mu.Unlock()
	if s != nil {
		s.SetEventBus(m.bus)
		s.SetPublishFunc(m.publish)
		s.SetEngineRegistry(m.engines)
		s.SetAddActiveFunc(m.addActiveIfLive)
		s.SetSaveFunc(m.saveIfStatus)
		s.SetPrepareActiveJobFunc(m.prepareJobForActivation)
		s.SetHoldFunc(m.heldByHours)
		if gov != nil {
			s.SetResourceGovernor(gov)
		}
	}
}

// SetResourceGovernor wires the resource governor instance.
func (m *Manager) SetResourceGovernor(gov *ResourceGovernor) {
	m.mu.Lock()
	m.resourceGovernor = gov
	s := m.scheduler
	m.mu.Unlock()
	if s != nil {
		s.SetResourceGovernor(gov)
	}
}

// GetResourceGovernor returns the current resource governor instance.
func (m *Manager) GetResourceGovernor() *ResourceGovernor {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.resourceGovernor
}

// GetRecoverySummary returns an immutable value copy of the startup recovery summary.
func (m *Manager) GetRecoverySummary() RecoverySummary {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.recoverySummary.Clone()
}

// StartBackgroundTasks starts recovery, queue cleanup, scheduler, and progress monitor.
// Call this after creating the Manager.
func (m *Manager) StartBackgroundTasks(ctx context.Context) {
	m.listenForFinishes() // before the recovery, which starts downloads
	m.loadHoursIgnoredBy(ctx)
	// 1. Run recovery first
	m.completeSavedDownloads(ctx)
	m.saveLater = make(map[string]interruptedSaving)
	m.recover(ctx)
	if gov := m.GetResourceGovernor(); gov != nil {
		m.mu.RLock()
		for _, j := range m.activeJobs {
			gov.ReconstructJob(j)
		}
		m.mu.RUnlock()
	}
	m.dispatchPendingMediaAnalyses(ctx)
	m.ReconcileNetworkPolicies(ctx)
	m.processPendingEngineCleanups(ctx)
	reconcileCtx, cancel := context.WithCancel(ctx)
	m.reconcileCancel = cancel
	go m.runNetworkReconciler(reconcileCtx)

	// 2. Clean up stale GoDownloader-owned workdirs on startup, only when this runtime owns the data directory.
	if m.storageService != nil && !m.skipSharedDataCleanup {
		allJobs, err := m.repo.List(ctx)
		if err != nil {
			log.Printf("startup: failed to list jobs for workdir cleanup: %v", err)
		} else {
			preservedJobIDs := make(map[string]bool)
			for _, j := range allJobs {
				if j.Status == StatusQueued || j.Status == StatusPaused ||
					j.Status == StatusAnalyzing || j.Status == StatusAwaitingSelection ||
					j.Status == StatusDownloading || j.Status == StatusProcessing {
					preservedJobIDs[j.ID] = true
				}
				// A FAILED staged direct download keeps its partial state for Retry (same-Job resume, D-6).
				if j.Status == StatusFailed && isStagedDirect(&j) {
					preservedJobIDs[j.ID] = true
				}
				// CleanupStaleWorkDirs looks into the temporary folder only; work folders can also be next to the
				// downloads, where another installation of GoDownloader can have its own ones.
				if !preservedJobIDs[j.ID] && storage.IsNextToDownloads(j.WorkDir) {
					if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
						log.Printf("startup: cleanup of the work folder of job %s: %v", j.ID, err)
					}
				}
			}
			if err := m.storageService.CleanupStaleWorkDirs(ctx, preservedJobIDs); err != nil {
				log.Printf("startup: cleanup stale workdirs error: %v", err)
			}
		}
	}

	// 3. Clean up stale queue entries on startup
	if m.queueRepo != nil {
		m.cleanupQueueOnStartup(ctx)
	}

	// 4. Start scheduler and kick once
	if m.scheduler != nil {
		m.scheduler.Start(ctx)
		m.scheduler.Kick()
	}

	// 5. Start progress monitor
	m.monitor = NewMonitor(m, 1*time.Second)
	unfinished := m.saveLater
	m.saveLater = nil // before the saving goes on, which reads it
	m.monitor.continueSaving(ctx, unfinished)
	m.monitor.Start(ctx)

	// 6. Watch the download times, after the recovery has put every download in its place
	go m.runHours(reconcileCtx)
}

// SetSharedDataCleanupAllowed controls whether startup removes stale work directories in the shared data
// directory. It must be false when another runtime may own files there.
func (m *Manager) SetSharedDataCleanupAllowed(allowed bool) {
	m.skipSharedDataCleanup = !allowed
}

// BackgroundWorkerStatus reports which long-lived background loops are currently alive.
type BackgroundWorkerStatus struct {
	Scheduler  bool `json:"scheduler"`
	Monitor    bool `json:"monitor"`
	Reconciler bool `json:"reconciler"`
}

// BackgroundWorkers reports the liveness of the scheduler, progress monitor, and network reconciler loops.
func (m *Manager) BackgroundWorkers() BackgroundWorkerStatus {
	m.mu.RLock()
	sched, mon := m.scheduler, m.monitor
	m.mu.RUnlock()
	return BackgroundWorkerStatus{
		Scheduler:  sched != nil && sched.Running(),
		Monitor:    mon.Running(),
		Reconciler: m.reconcilerRunning.Load(),
	}
}

// SignalStop asks every background worker to stop without waiting for any of them: it cancels the scheduler and
// network reconciler, stops the resource governor, closes the monitor's stop channel, and cancels active analysis
// and metadata tasks. It never blocks and is idempotent, so a shutdown that cannot wait for a stuck worker still
// stops all the others.
func (m *Manager) SignalStop() {
	m.stopping.Store(true)
	if m.reconcileCancel != nil {
		m.reconcileCancel()
	}
	if m.scheduler != nil {
		m.scheduler.signalStop()
	}
	if gov := m.GetResourceGovernor(); gov != nil {
		gov.Stop()
	}
	if m.monitor != nil {
		m.monitor.signalStop()
	}
	m.cancelActiveWork()
}

// Stop stops background tasks, cancels active background analysis/metadata tasks, and shuts down subprocess engines.
// It signals every worker first (SignalStop) and then waits for the scheduler and monitor loops to exit.
func (m *Manager) Stop() {
	m.SignalStop()
	// Securing the unfinished files of videos can take a while, and there is little time when Windows shuts down. The second
	// call below ends a video that the scheduler started meanwhile.
	videosStopped := make(chan struct{})
	go func() {
		defer close(videosStopped)
		m.shutdownEngine("ytdlp")
	}()
	if m.scheduler != nil {
		m.scheduler.Stop()
	}
	if m.monitor != nil {
		m.monitor.Stop()
	}
	m.cancelActiveWork()
	m.saveVideoProgress()

	// In-process engines own running transfers: stop them so their files are closed and their
	// checkpoints saved before the database closes. Their Jobs stay active and are re-attached by the next start.
	m.shutdownEngine(string(EngineFamilyNativeHTTP))
	m.shutdownEngine(string(EngineFamilyTorrent))
	<-videosStopped
	m.shutdownEngine("ytdlp")
}

// saveVideoProgress stores how far the videos have come. While they load, that is stored only now and then, and yt-dlp
// cannot tell it at the next start.
func (m *Manager) saveVideoProgress() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, active := range m.activeVideos() {
		_, err := m.mutateJob(ctx, active.ID, time.Second, func(j *Job) (bool, error) {
			if j.Status != StatusDownloading || j.EngineID != active.EngineID {
				return false, nil
			}
			j.Progress, j.CompletedBytes, j.TotalBytes = active.Progress, active.CompletedBytes, active.TotalBytes
			return true, nil
		})
		if err != nil {
			log.Printf("Stop: the progress of job %s could not be saved: %v", active.ID, err)
		}
	}
}

func (m *Manager) activeVideos() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	var videos []Job
	for _, j := range m.activeJobs {
		if j.Type == TypeMedia && j.Status == StatusDownloading {
			videos = append(videos, *j)
		}
	}
	return videos
}

func (m *Manager) shutdownEngine(name string) {
	if eng, ok := m.engines.Get(name); ok {
		if sEng, ok := eng.(IShutdownableEngine); ok {
			sEng.Shutdown()
		}
	}
}

// cancelActiveWork cancels registered active and analysis tasks. Analysis workers stay registered until they exit;
// they own and release their permits.
func (m *Manager) cancelActiveWork() {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.activeCancels)+len(m.activeAnalysisWorkers))
	for id, cancel := range m.activeCancels {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		delete(m.activeCancels, id)
	}
	// Analysis workers stay registered until they exit; they own and release their permits.
	for _, w := range m.activeAnalysisWorkers {
		cancels = append(cancels, w.cancel)
	}
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
}

func (m *Manager) registerCancel(jobID string, cancel context.CancelFunc) {
	m.mu.Lock()
	m.activeCancels[jobID] = cancel
	m.mu.Unlock()
}

func (m *Manager) unregisterCancel(jobID string) {
	m.mu.Lock()
	delete(m.activeCancels, jobID)
	m.mu.Unlock()
}

func (m *Manager) triggerCancel(jobID string) {
	m.mu.Lock()
	cancel, exists := m.activeCancels[jobID]
	if exists {
		delete(m.activeCancels, jobID)
	}
	// Signal the analysis worker but keep it registered: it remains the owner of its permit and
	// subprocess until it exits, which also blocks a duplicate worker for the same JobID meanwhile.
	var analysisCancel context.CancelFunc
	if w, ok := m.activeAnalysisWorkers[jobID]; ok {
		analysisCancel = w.cancel
	}
	m.mu.Unlock()
	if exists && cancel != nil {
		cancel()
	}
	if analysisCancel != nil {
		analysisCancel()
	}
}

// analysisWorker identifies one analyzeMedia invocation so only that invocation can unregister itself.
type analysisWorker struct {
	cancel context.CancelFunc
}

func (m *Manager) registerAnalysisWorker(jobID string, cancel context.CancelFunc) (*analysisWorker, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.activeAnalysisWorkers[jobID]; exists {
		return nil, false
	}
	w := &analysisWorker{cancel: cancel}
	m.activeAnalysisWorkers[jobID] = w
	return w, true
}

func (m *Manager) unregisterAnalysisWorker(jobID string, w *analysisWorker) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeAnalysisWorkers[jobID] == w {
		delete(m.activeAnalysisWorkers, jobID)
	}
}

func (m *Manager) isAnalysisWorkerActive(jobID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, exists := m.activeAnalysisWorkers[jobID]
	return exists
}

func (m *Manager) recordPendingMediaAnalysis(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pendingMediaAnalysisResumptions = append(m.pendingMediaAnalysisResumptions, jobID)
}

func (m *Manager) dispatchPendingMediaAnalyses(ctx context.Context) {
	m.mu.Lock()
	jobIDs := make([]string, len(m.pendingMediaAnalysisResumptions))
	copy(jobIDs, m.pendingMediaAnalysisResumptions)
	m.pendingMediaAnalysisResumptions = nil
	m.mu.Unlock()

	for _, id := range jobIDs {
		j, err := m.repo.GetByID(ctx, id)
		if err != nil || j == nil || j.Status != StatusAnalyzing {
			continue
		}
		go m.analyzeMedia(ctx, j.ID, j.Source)
	}
}

type CreateOptions struct {
	Priority       JobPriority
	BatchID        string
	DeferSchedule  bool
	CategoryID     string
	DestinationDir string
	ConflictPolicy FilenameConflictPolicy
	NetworkPolicy  *networkpolicy.JobNetworkPolicyOverride
	SeedingPolicy  *networkpolicy.SeedingPolicy
	Trackers       []string
	// Name is shown until the server tells the real one.
	Name string
	// Subfolder is a folder in the destination, its elements divided by "/".
	Subfolder string
}

func (m *Manager) resolveJobStorage(ctx context.Context, categoryID, customDest string, policy FilenameConflictPolicy, jobID string, needsWorkDir bool) (*storage.StorageResolution, error) {
	if m.storageService != nil {
		return m.storageService.ResolveDestination(ctx, categoryID, customDest, storage.FilenameConflictPolicy(policy), jobID, needsWorkDir)
	}

	dest := m.downloadDir
	if customDest != "" {
		dest = customDest
	}
	pol := policy
	if pol == "" {
		pol = ConflictPolicyRename
	}
	workDir := ""
	if needsWorkDir {
		workDir = filepath.Join(m.dataDir, "tmp", jobID)
	}
	return &storage.StorageResolution{
		CategoryID:     categoryID,
		DestinationDir: dest,
		WorkDir:        workDir,
		ConflictPolicy: storage.FilenameConflictPolicy(pol),
	}, nil
}

// Create validates the URL, creates a job, and enqueues or starts it.
func (m *Manager) Create(ctx context.Context, source string, priority ...JobPriority) (*Job, error) {
	p := JobPriorityNormal
	if len(priority) > 0 && priority[0] != "" {
		if !ValidJobPriority(priority[0]) {
			return nil, &AppError{Code: ErrInvalidPriority, Message: fmt.Sprintf("invalid job priority: %s", priority[0])}
		}
		p = priority[0]
	}
	return m.CreateWithOptions(ctx, source, CreateOptions{Priority: p})
}

// CreateWithOptions creates a job with custom priority and batch settings.
func (m *Manager) CreateWithOptions(ctx context.Context, source string, opts CreateOptions) (*Job, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, &AppError{Code: ErrInvalidURL, Message: "source cannot be empty"}
	}
	if opts.Priority == "" {
		opts.Priority = JobPriorityNormal
	} else if !ValidJobPriority(opts.Priority) {
		return nil, &AppError{Code: ErrInvalidPriority, Message: fmt.Sprintf("invalid job priority: %s", opts.Priority)}
	}

	// Handle magnet URIs
	if strings.HasPrefix(strings.ToLower(source), "magnet:") {
		return m.createTorrentJobWithOptions(ctx, source, "", opts)
	}

	// Validate URL
	u, err := url.ParseRequestURI(source)
	if err != nil {
		// The reason would repeat the link, which can contain a password.
		return nil, &AppError{Code: ErrInvalidURL, Message: "The link is not valid. Check it and try again."}
	}
	switch u.Scheme {
	case "http", "https":
	case "ftp", "ftps":
		if u.Path == "" || strings.HasSuffix(u.Path, "/") {
			return nil, &AppError{Code: ErrInvalidURL, Message: "This link leads to a folder, not to a file."}
		}
	default:
		return nil, &AppError{Code: ErrInvalidURL, Message: "GoDownloader can download only web addresses (http and https), FTP addresses (ftp and ftps) and magnet links."}
	}
	if isTorrentFileLink(source, u) {
		return nil, &AppError{Code: ErrInvalidURL, Message: "This link points to a .torrent file. Download the file in your browser, then add it with the paperclip button next to the link box."}
	}

	if problem := sharelink.Problem(source); problem != "" {
		return nil, &AppError{Code: ErrInvalidURL, Message: problem}
	}

	// Detect engine
	engineName := m.engines.Detect(source)
	linkHasPassword := false
	if u.User != nil && engineName == string(EngineFamilyNativeHTTP) {
		// From here on only the link without name and password exists: in the job, its events, the log and the
		// resume data. The built-in engine sends them as a header.
		source = withoutLinkCredentials(source)
		var settingsHeaders []networkpolicy.HTTPHeader
		if m.settings != nil {
			current, settingsErr := m.settings.GetSettings(ctx)
			if settingsErr != nil {
				return nil, &AppError{Code: ErrInternalError, Message: "the network settings could not be read: " + settingsErr.Error()}
			}
			settingsHeaders = current.Network.HTTPHeaders
		}
		extended := withLinkCredentials(opts.NetworkPolicy, u.User, settingsHeaders)
		linkHasPassword = extended != opts.NetworkPolicy
		opts.NetworkPolicy = extended
		if linkHasPassword && m.settings == nil {
			return nil, &AppError{Code: ErrSecretStorageUnavailable, Message: linkPasswordNotStorable}
		}
	}

	jobID := "job_" + uuid.New().String()[:8]
	// Media and direct aria2 Jobs stage engine output in a Job-owned work directory (D-6): aria2 resumes from any
	// "<name>" + "<name>.aria2" pair at its output path, so a shared destination folder let an unrelated Job adopt
	// another Job's partial data. Completed output is published to DestinationDir by journaled finalization. Direct
	// staging needs the StorageService (ownership marker, preflight, cleanup), which every production runtime has.
	// The built-in HTTP engine (native_http) stages the same way: its checkpoint only trusts a file in the Job's own
	// work directory.
	res, resErr := m.resolveJobStorage(ctx, opts.CategoryID, opts.DestinationDir, opts.ConflictPolicy, jobID, engineName == "ytdlp" || (isDirectHTTPEngine(engineName) && m.storageService != nil))
	if resErr != nil {
		return nil, &AppError{Code: ErrInvalidStorageSelection, Message: resErr.Error()}
	}
	if subfolder := filename.SafeFolders(opts.Subfolder); subfolder != "" {
		res.DestinationDir = filepath.Join(res.DestinationDir, filepath.FromSlash(subfolder))
	}

	// Extract filename from URL
	name := path.Base(u.Path)
	if name == "" || name == "." || name == "/" {
		name = "download"
	}
	if sharelink.IsDriveFile(source) {
		name = "Google Drive file" // until Google tells its name
	}
	if given := filename.Safe(opts.Name); given != "" {
		name = given
	}

	now := time.Now()
	j := &Job{
		ID:             jobID,
		Source:         source,
		Name:           name,
		Status:         StatusQueued,
		Type:           TypeDownload,
		Engine:         engineName,
		Priority:       opts.Priority,
		BatchID:        opts.BatchID,
		CategoryID:     res.CategoryID,
		DestinationDir: res.DestinationDir,
		WorkDir:        res.WorkDir,
		ConflictPolicy: FilenameConflictPolicy(res.ConflictPolicy),
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	// For media engine, set type and start analysis
	if engineName == "ytdlp" {
		eng, ok := m.engines.Get("ytdlp")
		if !ok {
			return nil, &AppError{
				Code:    ErrYtDlpUnavailable,
				Message: "yt-dlp is unavailable. Install yt-dlp in Settings and restart GoDownloader to enable media downloads.",
			}
		}
		if avail, hasAvail := eng.(interface{ Available() bool }); hasAvail && !avail.Available() {
			return nil, &AppError{
				Code:    ErrYtDlpUnavailable,
				Message: "yt-dlp is unavailable. Install yt-dlp in Settings and restart GoDownloader to enable media downloads.",
			}
		}
		if err := ytdlpMaintenanceError(eng); err != nil {
			return nil, err
		}

		j.Type = TypeMedia
		j.Status = StatusAnalyzing
		j.Name = "Analyzing..."

		if err := m.attachCreationPolicy(ctx, j, opts); err != nil {
			return nil, err
		}
		if err := m.repo.Create(ctx, j); err != nil {
			return nil, fmt.Errorf("persist job: %w", err)
		}

		m.publish(EventJobCreated, j)
		go m.analyzeMedia(ctx, j.ID, source)
		return j, nil
	}

	// Standard download flow
	j.Type = TypeDownload
	if err := m.attachCreationPolicy(ctx, j, opts); err != nil {
		var appErr *AppError
		if linkHasPassword && errors.As(err, &appErr) && appErr.Code == ErrSecretStorageUnavailable {
			return nil, &AppError{Code: ErrSecretStorageUnavailable, Message: linkPasswordNotStorable}
		}
		return nil, err
	}

	if err := m.enqueueJob(ctx, j, QueueActionStart); err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to enqueue job: %v", err)}
	}

	if err := m.repo.Create(ctx, j); err != nil {
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, j.ID)
		}
		return nil, fmt.Errorf("persist job: %w", err)
	}

	// Fallback for test doubles created without scheduler
	if m.scheduler == nil {
		eng, ok := m.engines.Get(engineName)
		if !ok {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("engine %q not available", engineName)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			m.publish(EventJobFailed, j)
			return j, nil
		}

		if prepErr := m.prepareNetworkDispatch(ctx, j, eng); prepErr != nil {
			return nil, prepErr
		}
		engineID, err := eng.Start(ctx, j, m.fallbackExecDir(ctx, j))
		if err != nil {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("Failed to start download: %v", err)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			m.publish(EventJobFailed, j)
			return j, nil
		}

		j.EngineID = engineID
		if limitErr := m.applyJobLimits(ctx, j, eng, false); limitErr != nil {
			j.NetworkReconcilePending = true
		}
		j.Status = StatusDownloading
		j.UpdatedAt = time.Now()
		m.repo.Update(ctx, j)
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, j.ID)
		}
		m.addActive(j)
		m.publish(EventJobCreated, j)
		return j, nil
	}

	m.publish(EventJobCreated, j)

	if !opts.DeferSchedule && m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

// ListFolder lists the files of a shared folder, so that the user can choose which ones to download.
func (m *Manager) ListFolder(ctx context.Context, source string) (*sharelink.Folder, error) {
	if !sharelink.IsDriveFolder(source) {
		return nil, &AppError{Code: ErrInvalidURL, Message: "This is not the link of a folder on Google Drive."}
	}
	engine, _ := m.engines.Get(string(EngineFamilyNativeHTTP))
	reader, ok := engine.(interface {
		ListFolder(ctx context.Context, runtime *networkpolicy.RuntimePolicy, source string) (*sharelink.Folder, error)
	})
	if !ok {
		return nil, &AppError{Code: ErrEngineError, Message: "The built-in engine is not available."}
	}
	var runtime *networkpolicy.RuntimePolicy
	if m.settings != nil {
		var err error
		if runtime, err = m.settings.RuntimeGlobalNetworkPolicy(ctx); err != nil {
			return nil, &AppError{Code: ErrInternalError, Message: "the network settings could not be read: " + err.Error()}
		}
	}
	return reader.ListFolder(ctx, runtime, source)
}

// CreateBatch creates multiple jobs best-effort from a batch submission.
func (m *Manager) CreateBatch(ctx context.Context, req CreateBatchRequest) (*CreateBatchResponse, error) {
	if len(req.Inputs) == 0 && len(req.Sources) > 0 {
		req.Inputs = make([]BatchInput, len(req.Sources))
		for i, s := range req.Sources {
			req.Inputs[i] = BatchInput{
				Source:         s,
				Priority:       req.Priority,
				CategoryID:     req.CategoryID,
				DestinationDir: req.DestinationDir,
				ConflictPolicy: req.ConflictPolicy,
			}
		}
	}

	if len(req.Inputs) == 0 {
		return nil, &AppError{Code: ErrInvalidRequest, Message: "batch inputs cannot be empty"}
	}
	if len(req.Inputs) > 100 {
		return nil, &AppError{Code: ErrBatchLimitExceeded, Message: "batch inputs cannot exceed 100"}
	}

	batchID := fmt.Sprintf("batch_%s", uuid.New().String()[:8])
	resp := &CreateBatchResponse{
		BatchID: batchID,
		Items:   make([]BatchItemResult, 0, len(req.Inputs)),
	}

	for i, input := range req.Inputs {
		source := strings.TrimSpace(input.Source)
		if source == "" {
			resp.Failed++
			resp.Items = append(resp.Items, BatchItemResult{
				Index: i,
				Error: &AppError{Code: ErrInvalidURL, Message: "source input is empty"},
			})
			continue
		}

		catID := input.CategoryID
		if catID == "" {
			catID = req.CategoryID
		}
		destDir := input.DestinationDir
		if destDir == "" {
			destDir = req.DestinationDir
		}
		conflictPol := input.ConflictPolicy
		if conflictPol == "" {
			conflictPol = req.ConflictPolicy
		}
		p := input.Priority
		if p == "" {
			p = req.Priority
		}
		if p == "" {
			p = JobPriorityNormal
		}

		j, err := m.CreateWithOptions(ctx, source, CreateOptions{
			Priority:       p,
			BatchID:        batchID,
			DeferSchedule:  true,
			CategoryID:     catID,
			DestinationDir: destDir,
			ConflictPolicy: conflictPol,
			NetworkPolicy:  firstNonNilNetwork(input.NetworkPolicy, req.NetworkPolicy),
			SeedingPolicy:  firstNonNilSeeding(input.SeedingPolicy, req.SeedingPolicy),
			Trackers:       firstNonEmptyTrackers(input.Trackers, req.Trackers),
			Name:           input.Name,
			Subfolder:      input.Subfolder,
		})

		if err != nil {
			resp.Failed++
			appErr, ok := err.(*AppError)
			if !ok {
				appErr = &AppError{Code: ErrInternalError, Message: err.Error()}
			}
			resp.Items = append(resp.Items, BatchItemResult{
				Index: i,
				Error: appErr,
			})
		} else {
			resp.Created++
			resp.Items = append(resp.Items, BatchItemResult{
				Index: i,
				Job:   j,
			})
		}
	}

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return resp, nil
}

func firstNonNilNetwork(a, b *networkpolicy.JobNetworkPolicyOverride) *networkpolicy.JobNetworkPolicyOverride {
	if a != nil {
		return a
	}
	return b
}

func firstNonNilSeeding(a, b *networkpolicy.SeedingPolicy) *networkpolicy.SeedingPolicy {
	if a != nil {
		return a
	}
	return b
}

func firstNonEmptyTrackers(a, b []string) []string {
	if a != nil {
		return a
	}
	return b
}

func (m *Manager) attachCreationPolicy(ctx context.Context, j *Job, opts CreateOptions) error {
	if m.settings == nil {
		j.NetworkPolicy = networkpolicy.JobNetworkPolicy{
			Proxy:       networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled},
			RetryPolicy: networkpolicy.RetryPolicy{}, TimeoutPolicy: networkpolicy.TimeoutPolicy{},
		}
		if j.Type == TypeDownload {
			connections := networkpolicy.DefaultDirectConnections()
			j.NetworkPolicy.DirectConnections = &connections
		}
	} else {
		eng, ok := m.engines.Get(j.Engine)
		usesProxy := ok && (j.Type != TypeTorrent || eng.Capabilities().Proxy) // qBittorrent has its own proxy setting
		if usesProxy {
			// Before any secret of the job is stored.
			proxy := networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}
			if opts.NetworkPolicy != nil && opts.NetworkPolicy.Proxy != nil {
				proxy = *opts.NetworkPolicy.Proxy
			} else if current, err := m.settings.GetSettings(ctx); err == nil {
				proxy = current.Network.Proxy
			}
			if err := checkProxySupport(j.Engine, eng, proxy); err != nil {
				return err
			}
		}
		resolve := m.settings.ResolveJobPolicy
		if usesProxy && j.Type == TypeTorrent {
			resolve = m.settings.ResolveJobPolicyWithProxy
		}
		policy, runtime, err := resolve(ctx, j.ID, j.Type, opts.NetworkPolicy)
		if err != nil {
			code := ErrInvalidNetworkPolicy
			if errors.Is(err, securestore.ErrUnavailable) {
				code = ErrSecretStorageUnavailable
			}
			return &AppError{Code: code, Message: err.Error()}
		}
		j.NetworkPolicy = policy
		j.SetRuntimeNetworkPolicy(runtime)
	}
	if j.Type == TypeTorrent {
		seeding := networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}
		if m.settings != nil {
			if st, err := m.settings.GetSettings(ctx); err == nil {
				seeding = st.Torrent.SeedingPolicy
			}
		}
		if opts.SeedingPolicy != nil {
			seeding = *opts.SeedingPolicy
		}
		if err := networkpolicy.ValidateSeeding(seeding); err != nil {
			return &AppError{Code: ErrInvalidSeedingPolicy, Message: err.Error()}
		}
		trackers, err := networkpolicy.ValidateTrackerURLs(opts.Trackers, 256)
		if err != nil {
			return &AppError{Code: ErrInvalidTrackerURL, Message: err.Error()}
		}
		if m.trackerEntries != nil && m.settings != nil {
			if st, settingsErr := m.settings.GetSettings(ctx); settingsErr == nil && st.Torrent.ApplyTrackerSubscriptionsToNewTorrents {
				if subscribed, entryErr := m.trackerEntries.EnabledEntries(ctx); entryErr == nil {
					trackers, err = networkpolicy.ValidateTrackerURLs(append(trackers, subscribed...), 10000)
					if err != nil {
						return &AppError{Code: ErrInvalidTrackerURL, Message: err.Error()}
					}
				}
			}
		}
		j.SeedingPolicy = seeding
		j.SeedAfterComplete = seeding.Mode != networkpolicy.SeedingModeNone
		j.CustomTrackers = trackers
	}
	return nil
}

// ytdlpMaintenanceError returns a typed restart-required error while managed yt-dlp maintenance holds the
// engine's usage gate (an activated update awaits backend restart), so new media work is refused up front.
func ytdlpMaintenanceError(eng IEngine) error {
	if mp, ok := eng.(interface{ MaintenancePending() bool }); ok && mp.MaintenancePending() {
		return &AppError{
			Code:    ErrYtDlpRestartRequired,
			Message: "yt-dlp was updated. Quit GoDownloader completely and start it again to use media downloads (closing the window to the tray does not restart it).",
		}
	}
	return nil
}

// analyzeMedia runs yt-dlp analysis in the background and updates the job.
func (m *Manager) analyzeMedia(parentCtx context.Context, jobID, source string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker, registered := m.registerAnalysisWorker(jobID, cancel)
	if !registered {
		log.Printf("analyzeMedia: worker already active for job %s, aborting duplicate", jobID)
		return
	}
	defer m.unregisterAnalysisWorker(jobID, worker)

	j, err := m.repo.GetByID(ctx, jobID)
	if err != nil || j == nil {
		log.Printf("analyzeMedia: job %s not found", jobID)
		return
	}
	if j.Status != StatusAnalyzing {
		log.Printf("analyzeMedia: job %s is not in analyzing state (%s), aborting", jobID, j.Status)
		return
	}

	eng, ok := m.engines.Get("ytdlp")
	if !ok {
		m.failMediaAnalysis(ctx, jobID, "yt-dlp engine not available")
		return
	}

	analyzer, ok := eng.(IMediaAnalyzer)
	if !ok {
		m.failMediaAnalysis(ctx, jobID, "yt-dlp engine does not support media analysis")
		return
	}

	gov := m.GetResourceGovernor()
	govLeaseHeld := false
	var analysisLease *ResourceLease
	if gov != nil {
		var err error
		analysisLease, err = gov.WaitAcquireAnalysis(ctx, jobID)
		if err != nil {
			if ctx.Err() != nil {
				log.Printf("analyzeMedia: wait for analysis slot cancelled for job %s", jobID)
				return
			}
			if errors.Is(err, ErrGovernorClosed) {
				// Application shutdown: leave the job ANALYZING so startup recovery resumes it.
				log.Printf("analyzeMedia: governor closed while job %s waited for analysis admission", jobID)
				return
			}
			m.failMediaAnalysis(ctx, jobID, fmt.Sprintf("failed to acquire analysis slot: %v", err))
			return
		}
		govLeaseHeld = true
		defer func() {
			if govLeaseHeld && analysisLease != nil {
				gov.ReleaseLease(analysisLease)
			}
		}()

		// Verify durable DB state is still StatusAnalyzing immediately before executing probe.
		currentJob, err := m.repo.GetByID(ctx, jobID)
		if err != nil || currentJob == nil || currentJob.Status != StatusAnalyzing {
			log.Printf("analyzeMedia: job %s status changed while waiting for admission, aborting probe", jobID)
			gov.ReleaseLease(analysisLease)
			govLeaseHeld = false
			return
		}
	}

	execCtx, execCancel := context.WithTimeout(ctx, 180*time.Second)
	defer execCancel()

	var info *MediaInfo
	if policyAnalyzer, policyOK := eng.(INetworkMediaAnalyzer); policyOK {
		runtime, policyErr := m.runtimePolicyForJob(execCtx, j)
		if policyErr != nil {
			err = policyErr
		} else {
			info, err = policyAnalyzer.AnalyzeWithPolicy(execCtx, source, runtime)
		}
	} else {
		info, err = analyzer.Analyze(execCtx, source)
	}

	// Subprocess termination -> release governor lease immediately
	if govLeaseHeld && analysisLease != nil {
		gov.ReleaseLease(analysisLease)
		govLeaseHeld = false
	}

	if err != nil {
		if ctx.Err() != nil {
			log.Printf("analyzeMedia: job %s analysis was cancelled", jobID)
			return
		}
		if ytdlpMaintenanceError(eng) != nil {
			// A managed yt-dlp update was activated and awaits restart: leave the job ANALYZING so startup
			// recovery resumes it, rather than failing it because of the tool update.
			log.Printf("analyzeMedia: job %s deferred until restart (yt-dlp update pending)", jobID)
			return
		}
		m.failMediaAnalysis(ctx, jobID, fmt.Sprintf("Media analysis failed: %v", err))
		return
	}

	if info == nil {
		m.failMediaAnalysis(ctx, jobID, "Media analysis returned empty information")
		return
	}

	title := info.Title
	if title == "" {
		title = j.Name
	}

	won, updateErr := m.repo.CompleteMediaAnalysis(ctx, jobID, title, info)
	if updateErr != nil {
		log.Printf("analyzeMedia: failed to commit media analysis for job %s: %v", jobID, updateErr)
		return
	}
	if !won {
		log.Printf("analyzeMedia: job %s was cancelled or transitioned concurrently, aborting commit", jobID)
		return
	}

	if updatedJ, err := m.repo.GetByID(ctx, jobID); err == nil && updatedJ != nil {
		m.publish(EventJobUpdated, updatedJ)
	}

	log.Printf("analyzeMedia: job %s analyzed successfully: %s (%d formats)", jobID, title, len(info.Formats))
}

// failMediaAnalysis conditionally transitions an ANALYZING media job to FAILED.
// A concurrent cancellation or newer transition wins; in that case nothing is persisted or published.
func (m *Manager) failMediaAnalysis(ctx context.Context, jobID, reason string) {
	won, err := m.repo.FailMediaAnalysis(ctx, jobID, reason)
	if err != nil {
		log.Printf("analyzeMedia: failed to persist analysis failure for job %s: %v", jobID, err)
		return
	}
	if !won {
		log.Printf("analyzeMedia: job %s left analyzing state concurrently, not marking failed", jobID)
		return
	}
	if failed, getErr := m.repo.GetByID(ctx, jobID); getErr == nil && failed != nil {
		m.publish(EventJobFailed, failed)
	}
}

// SelectFormat selects a format for a media job and enqueues or starts the download.
func (m *Manager) SelectFormat(ctx context.Context, id, formatID string, subtitleOpts ...*SubtitleOptions) (*Job, error) {
	m.mu.Lock()
	if m.inFlightSelections[id] {
		m.mu.Unlock()
		return nil, &AppError{Code: ErrInvalidJobState, Message: "format selection is already in progress for this job"}
	}
	m.inFlightSelections[id] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.inFlightSelections, id)
		m.mu.Unlock()
	}()

	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Type != TypeMedia {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "format selection is only available for media jobs"}
	}

	if j.Status != StatusAwaitingSelection {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot select format for a %s job", j.Status)}
	}

	if j.MediaInfo == nil {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "media analysis not complete yet"}
	}
	if eng, ok := m.engines.Get("ytdlp"); ok {
		if err := ytdlpMaintenanceError(eng); err != nil {
			return nil, err
		}
	}

	// Validate format ID exists
	validFormat := false
	for _, f := range j.MediaInfo.Formats {
		if f.FormatID == formatID {
			validFormat = true
			break
		}
	}
	if !validFormat {
		return nil, &AppError{Code: ErrInvalidRequest, Message: "invalid format ID"}
	}

	// Validate subtitle options if provided
	var subOpts *SubtitleOptions
	if len(subtitleOpts) > 0 && subtitleOpts[0] != nil {
		subOpts = subtitleOpts[0]
		if err := ValidateSubtitleOptions(subOpts, j.MediaInfo.Subtitles); err != nil {
			return nil, &AppError{Code: ErrInvalidRequest, Message: err.Error()}
		}
	}

	// Record the selection and transition AWAITING_SELECTION -> QUEUED together with the queue entry in one
	// conditional transaction, so a concurrent Cancel either wins entirely or observes the queued job.
	selected := *j.MediaInfo
	selected.SelectedFmt = formatID
	selected.SubtitleOptions = subOpts

	now := time.Now()
	var entry *QueueEntry
	if m.queueRepo != nil {
		entry = &QueueEntry{JobID: j.ID, Action: QueueActionStart, EnqueuedAt: now, UpdatedAt: now}
	}
	won, err := m.repo.SelectMediaFormat(ctx, j.ID, &selected, entry)
	if err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to persist format selection: %v", err)}
	}
	if !won {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "job is no longer awaiting format selection"}
	}

	j.MediaInfo = &selected
	j.Status = StatusQueued
	j.UpdatedAt = now

	// Fallback for test doubles created without scheduler
	if m.scheduler == nil {
		eng, ok := m.engines.Get("ytdlp")
		if !ok {
			j.Status = StatusFailed
			j.Error = "yt-dlp engine not available"
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			m.publish(EventJobFailed, j)
			return j, nil
		}

		if prepErr := m.prepareNetworkDispatch(ctx, j, eng); prepErr != nil {
			return nil, prepErr
		}
		engineID, err := eng.Start(ctx, j, m.fallbackExecDir(ctx, j))
		if err != nil {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("Failed to start download: %v", err)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			m.publish(EventJobFailed, j)
			return j, nil
		}

		j.EngineID = engineID
		if limitErr := m.applyJobLimits(ctx, j, eng, false); limitErr != nil {
			j.NetworkReconcilePending = true
		}
		j.Status = StatusDownloading
		j.UpdatedAt = time.Now()
		m.repo.Update(ctx, j)
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, j.ID)
		}
		m.addActive(j)
		m.publish(EventJobUpdated, j)
		return j, nil
	}

	m.publish(EventJobUpdated, j)

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

func (m *Manager) createTorrentJob(ctx context.Context, source, torrentFilePath string) (*Job, error) {
	return m.createTorrentJobWithOptions(ctx, source, torrentFilePath, CreateOptions{Priority: JobPriorityNormal})
}

func (m *Manager) createTorrentJobWithOptions(ctx context.Context, source, torrentFilePath string, opts CreateOptions) (*Job, error) {
	jobID := "job_" + uuid.New().String()[:8]
	return m.createTorrentJobWithIDAndOptions(ctx, jobID, source, torrentFilePath, opts)
}

func (m *Manager) createTorrentJobWithID(ctx context.Context, jobID, source, torrentFilePath string) (*Job, error) {
	return m.createTorrentJobWithIDAndOptions(ctx, jobID, source, torrentFilePath, CreateOptions{Priority: JobPriorityNormal})
}

func (m *Manager) createTorrentJobWithIDAndOptions(ctx context.Context, jobID, source, torrentFilePath string, opts CreateOptions) (*Job, error) {
	if m.torrentRepo == nil {
		return nil, &AppError{Code: ErrInternalError, Message: "torrent repository unavailable"}
	}
	engineName := m.engines.Detect(source)
	if !isTorrentEngine(engineName) {
		return nil, torrentEngineMissing(m.torrentEngineName())
	}
	if _, ok := m.engines.Get(engineName); !ok {
		return nil, torrentEngineMissing(engineName)
	}

	if opts.Priority == "" {
		opts.Priority = JobPriorityNormal
	} else if !ValidJobPriority(opts.Priority) {
		return nil, &AppError{Code: ErrInvalidPriority, Message: fmt.Sprintf("invalid job priority: %s", opts.Priority)}
	}

	// Check for duplicate info hash if source is a magnet link
	if hash, err := ExtractMagnetHash(source); err == nil && hash != "" && m.torrentRepo != nil {
		rec, err := m.torrentRepo.GetActiveTorrentJobByInfoHash(ctx, hash)
		if err != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to verify torrent ownership: %v", err)}
		}
		if rec != nil {
			return nil, &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("a torrent with info hash %s is already managed by job %s", hash, rec.JobID)}
		}
	}

	res, resErr := m.resolveJobStorage(ctx, opts.CategoryID, opts.DestinationDir, ConflictPolicyEngineManaged, jobID, false)
	if resErr != nil {
		return nil, &AppError{Code: ErrInvalidStorageSelection, Message: resErr.Error()}
	}

	now := time.Now()
	j := &Job{
		ID:             jobID,
		Source:         source,
		Name:           "Fetching metadata...",
		Status:         StatusAnalyzing,
		Type:           TypeTorrent,
		Engine:         engineName,
		Priority:       opts.Priority,
		BatchID:        opts.BatchID,
		CategoryID:     res.CategoryID,
		DestinationDir: res.DestinationDir,
		WorkDir:        "",
		ConflictPolicy: ConflictPolicyEngineManaged,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := m.attachCreationPolicy(ctx, j, opts); err != nil {
		return nil, err
	}

	torrentRecord := &TorrentJobRecord{
		JobID:             jobID,
		TorrentFilePath:   torrentFilePath,
		SeedAfterComplete: j.SeedAfterComplete,
		SeedingPolicy:     j.SeedingPolicy,
		CustomTrackers:    j.CustomTrackers,
	}

	if err := m.torrentRepo.CreateTorrentJobAtomic(ctx, j, torrentRecord); err != nil {
		return nil, fmt.Errorf("persist torrent job: %w", err)
	}

	m.publish(EventJobCreated, j)

	// Run metadata acquisition in background
	go m.acquireTorrentMetadata(j.ID, source, torrentFilePath)

	return j, nil
}

// CreateTorrentFromFile creates a torrent job from an uploaded .torrent file and persists it in DATA_DIR.
func (m *Manager) CreateTorrentFromFile(ctx context.Context, torrentFilePath string) (*Job, error) {
	return m.CreateTorrentFromFileWithOptions(ctx, torrentFilePath, CreateOptions{Priority: JobPriorityNormal})
}

// CreateTorrentFromFileWithOptions copies the uploaded .torrent file and creates a torrent job with options.
func (m *Manager) CreateTorrentFromFileWithOptions(ctx context.Context, torrentFilePath string, opts CreateOptions) (*Job, error) {
	data, err := os.ReadFile(torrentFilePath)
	if err != nil {
		return nil, fmt.Errorf("read uploaded torrent file: %w", err)
	}

	if hash, err := ExtractTorrentInfoHash(data); err == nil && hash != "" && m.torrentRepo != nil {
		rec, err := m.torrentRepo.GetActiveTorrentJobByInfoHash(ctx, hash)
		if err != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to verify torrent ownership: %v", err)}
		}
		if rec != nil {
			return nil, &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("a torrent with info hash %s is already managed by job %s", hash, rec.JobID)}
		}
	}

	jobID := "job_" + uuid.New().String()[:8]
	persistedPath := filepath.Join(m.dataDir, "torrents", jobID+".torrent")

	if err := os.MkdirAll(filepath.Dir(persistedPath), 0755); err != nil {
		return nil, fmt.Errorf("create torrents data dir: %w", err)
	}

	if err := os.WriteFile(persistedPath, data, 0644); err != nil {
		return nil, fmt.Errorf("write persisted torrent file: %w", err)
	}

	_ = os.Remove(torrentFilePath)

	j, err := m.createTorrentJobWithIDAndOptions(ctx, jobID, "torrent://"+persistedPath, persistedPath, opts)
	if err != nil {
		if removeErr := os.Remove(persistedPath); removeErr != nil && !os.IsNotExist(removeErr) {
			log.Printf("CreateTorrentFromFileWithOptions: failed to cleanup persisted torrent file %s after DB error: %v", persistedPath, removeErr)
		}
		return nil, err
	}
	return j, nil
}

func sanitizeTrackerURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	for param := range q {
		lower := strings.ToLower(param)
		if strings.Contains(lower, "token") || strings.Contains(lower, "passkey") ||
			strings.Contains(lower, "key") || strings.Contains(lower, "auth") ||
			strings.Contains(lower, "secret") {
			q.Set(param, "[REDACTED]")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// acquireTorrentMetadata adds the torrent to the engine of the job and polls for metadata.
func (m *Manager) acquireTorrentMetadata(jobID, source, torrentFilePath string) {
	ctx, cancel := context.WithCancel(context.Background())
	m.registerCancel(jobID, cancel)
	defer m.unregisterCancel(jobID)
	defer m.retryChoices.Delete(jobID) // a retry choice not reused by the end of this acquisition is dropped

	j, err := m.repo.GetByID(ctx, jobID)
	if err != nil || j == nil {
		log.Printf("acquireTorrentMetadata: job %s not found", jobID)
		return
	}
	if j.Status != StatusAnalyzing {
		log.Printf("acquireTorrentMetadata: job %s is %s, nothing to fetch", jobID, j.Status)
		return
	}

	// Fetching the metadata can take minutes. A job that was cancelled or removed meanwhile stays as it is: save then
	// reports false.
	abandoned := false
	save := func() bool {
		j.UpdatedAt = time.Now()
		won, saveErr := m.saveIfStatus(ctx, j, StatusAnalyzing)
		if saveErr != nil {
			log.Printf("acquireTorrentMetadata: failed to save job %s: %v", jobID, saveErr)
			return ctx.Err() == nil
		}
		abandoned = !won
		return won
	}
	fail := func(reason string) {
		j.Status = StatusFailed
		j.Error = reason
		if save() && ctx.Err() == nil {
			m.publish(EventJobFailed, j)
		}
	}

	engineName := torrentEngineOf(j)
	eng, ok := m.engines.Get(engineName)
	if !ok {
		fail(torrentEngineMissing(engineName).Message)
		return
	}

	torrentEng, ok := eng.(ITorrentEngine)
	if !ok {
		fail(engineSentenceName(engineName) + " does not support torrent operations")
		return
	}

	if (strings.HasPrefix(source, "torrent://") || filepath.Ext(source) == ".torrent") && torrentFilePath == "" {
		fail("torrent metainfo file path missing; cannot acquire metadata")
		return
	}

	if err := m.prepareTorrentConnections(ctx, j, eng); err != nil {
		fail(shownError(err))
		return
	}

	saveDir := j.DestinationDir
	if saveDir == "" {
		saveDir = m.downloadDir
	}

	// 1. Determine canonical torrent info hash before attempting add (if possible)
	var expectedHash string
	if torrentFilePath != "" {
		if hash, hashErr := ExtractTorrentInfoHashFromFile(torrentFilePath); hashErr == nil {
			expectedHash = strings.ToLower(hash)
		}
	} else {
		if hash, hashErr := ExtractMagnetHash(source); hashErr == nil {
			expectedHash = strings.ToLower(hash)
		}
	}

	// Cancel can only remove a torrent the job already knows. One that the engine was just adding is removed here. When
	// the app closes it stays, and the next start goes on with it.
	var infoHash string
	defer func() {
		if !abandoned && (ctx.Err() == nil || m.stopping.Load()) {
			return
		}
		hash := infoHash
		if hash == "" {
			hash = expectedHash
		}
		m.removeOwnedTorrentAfterCancel(context.Background(), &Job{ID: jobID, Engine: engineName, EngineID: hash})
	}()

	reconcileOwnership := func(ownership *TorrentOwnership) (bool, error) {
		if ownership == nil {
			return false, nil
		}

		// 6. Externally-owned torrent: category != godownloader -> conflict
		if ownership.Category != "godownloader" {
			log.Printf("acquireTorrentMetadata: torrent %s already exists externally in %s with category %q", expectedHash, engineDisplayName(engineName), ownership.Category)
			return false, &AppError{
				Code:    ErrTorrentAlreadyExistsExternally,
				Message: fmt.Sprintf("This torrent already exists in %s outside GoDownloader.", engineDisplayName(engineName)),
			}
		}

		// Check tags for job ID
		var isSameJob bool
		var otherJobID string
		for _, tag := range ownership.Tags {
			if tag == jobID {
				isSameJob = true
				break
			}
			if strings.HasPrefix(tag, "job_") {
				otherJobID = tag
			} else if otherJobID == "" && tag != "" {
				otherJobID = tag
			}
		}

		// 3. Same-job existing torrent (e.g. Retry or restart recovery) -> idempotent success
		// Do NOT StopDownload here: metadata acquisition may still be in progress for magnets.
		// The final verifyTorrentStopped safety gate runs after metadata/files become available.
		if isSameJob {
			log.Printf("acquireTorrentMetadata: torrent %s already owned by current job %s, reusing existing torrent", expectedHash, jobID)
			return true, nil
		}

		// 5. Existing local owner: if tagged job ID still exists locally, do NOT steal ownership
		if otherJobID != "" {
			existingJob, _ := m.repo.GetByID(ctx, otherJobID)
			if existingJob != nil && existingJob.ID != jobID {
				log.Printf("acquireTorrentMetadata: torrent %s is already managed by local job %s", expectedHash, existingJob.ID)
				return false, &AppError{
					Code:    ErrTorrentAlreadyManaged,
					Message: fmt.Sprintf("This torrent is already managed by GoDownloader job %s.", existingJob.ID),
				}
			}
		}

		// Check if another active local job owns this hash in the repository
		if m.torrentRepo != nil {
			rec, _ := m.torrentRepo.GetActiveTorrentJobByInfoHash(ctx, expectedHash)
			if rec != nil && rec.JobID != jobID {
				log.Printf("acquireTorrentMetadata: torrent %s is already managed by active local job %s", expectedHash, rec.JobID)
				return false, &AppError{
					Code:    ErrTorrentAlreadyManaged,
					Message: fmt.Sprintf("This torrent is already managed by GoDownloader job %s.", rec.JobID),
				}
			}
		}

		// 4. Ambiguous / unowned GoDownloader torrent -> refuse by default.
		// Never adopt, retag, or recategorize an unowned or ambiguously-tagged torrent.
		log.Printf("acquireTorrentMetadata: torrent %s exists in %s with godownloader category but durable ownership cannot be proven for job %s; refusing by default", expectedHash, engineDisplayName(engineName), jobID)
		return false, &AppError{
			Code:    ErrTorrentAlreadyExistsExternally,
			Message: fmt.Sprintf("This torrent already exists in %s but is not managed by this GoDownloader instance.", engineDisplayName(engineName)),
		}
	}

	// 2. Check the engine before Add (if hash is known)
	if expectedHash != "" {
		ownership, checkErr := torrentEng.GetTorrentOwnership(ctx, expectedHash)
		if checkErr != nil {
			log.Printf("acquireTorrentMetadata: warning: preflight ownership check failed for %s: %v", expectedHash, checkErr)
		}

		if ownership != nil {
			reconciled, recErr := reconcileOwnership(ownership)
			if recErr != nil {
				fail(recErr.Error())
				return
			}
			if reconciled {
				infoHash = expectedHash
				if err := m.continueMetadataLookup(ctx, j, torrentEng, infoHash); err != nil {
					fail("The torrent could not be continued: " + shownError(err))
					return
				}
			}
		}
	}

	// 3. If not already present/reconciled, call Add
	if infoHash == "" {
		if ctx.Err() != nil {
			return
		}
		// Not interrupted by a cancellation: the engine could add the torrent all the same, after the check that
		// removes it.
		addCtx := context.WithoutCancel(ctx)
		var addErr error
		if torrentFilePath != "" {
			infoHash, addErr = torrentEng.AddTorrentFile(addCtx, torrentFilePath, saveDir, jobID)
		} else {
			infoHash, addErr = torrentEng.AddMagnet(addCtx, source, saveDir, jobID)
		}

		if addErr != nil {
			if ctx.Err() != nil {
				log.Printf("acquireTorrentMetadata: job %s cancelled during add", jobID)
				return
			}

			// 7. Handle race-time 409: re-query the engine once and classify ownership
			var apiErr *EngineAPIError
			isConflict := errors.As(addErr, &apiErr) && apiErr.StatusCode == http.StatusConflict
			if isConflict && expectedHash != "" {
				log.Printf("acquireTorrentMetadata: add returned HTTP 409 for %s, re-querying its ownership", expectedHash)
				postOwnership, queryErr := torrentEng.GetTorrentOwnership(ctx, expectedHash)
				if queryErr == nil && postOwnership != nil {
					reconciled, recErr := reconcileOwnership(postOwnership)
					if recErr != nil {
						fail(recErr.Error())
						return
					}
					if reconciled {
						infoHash = expectedHash
						addErr = nil
					}
				}
			}

			if addErr != nil {
				reason := addErr.Error()
				if IsEngineUnavailable(addErr) {
					reason = engineUnavailableReason(addErr) + "." // without the network error behind it
				}
				fail("Failed to add torrent: " + reason)
				return
			}
		}
	}

	infoHash = strings.ToLower(infoHash)
	j.EngineID = infoHash
	if !save() {
		log.Printf("acquireTorrentMetadata: job %s was cancelled while its torrent was added", jobID)
		return
	}

	// Authoritative duplicate check: verify if another active job owns this infoHash
	if m.torrentRepo != nil && infoHash != "" {
		rec, err := m.torrentRepo.GetActiveTorrentJobByInfoHash(ctx, infoHash)
		if err != nil {
			log.Printf("acquireTorrentMetadata: active job lookup failed for job %s (infoHash=%s): %v", jobID, infoHash, err)
			errText := fmt.Sprintf("failed to verify torrent ownership: %v", err)
			rec, _ := m.torrentRepo.GetTorrentJob(ctx, jobID)
			rec = cloneTorrentRecord(rec)
			if rec == nil {
				rec = &TorrentJobRecord{JobID: jobID, SeedingPolicy: networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}}
			}
			rec.InfoHash = infoHash
			rec.TorrentFilePath = torrentFilePath
			if createErr := m.torrentRepo.UpdateTorrentJob(ctx, rec); createErr != nil {
				log.Printf("acquireTorrentMetadata: failed to save torrent record for job %s: %v", jobID, createErr)
				errText = fmt.Sprintf("%s; failed to preserve torrent retry metadata: %v", errText, createErr)
			}
			fail(errText)
			return
		}
		if rec != nil && rec.JobID != jobID {
			log.Printf("acquireTorrentMetadata: duplicate info hash %s detected for job %s (already managed by active job %s)", infoHash, jobID, rec.JobID)
			errTxt := fmt.Sprintf("a torrent with info hash %s is already managed by job %s", infoHash, rec.JobID)
			rec, _ := m.torrentRepo.GetTorrentJob(ctx, jobID)
			rec = cloneTorrentRecord(rec)
			if rec == nil {
				rec = &TorrentJobRecord{JobID: jobID, SeedingPolicy: networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}}
			}
			rec.InfoHash = infoHash
			rec.TorrentFilePath = torrentFilePath
			if createErr := m.torrentRepo.UpdateTorrentJob(ctx, rec); createErr != nil {
				log.Printf("acquireTorrentMetadata: failed to preserve torrent retry metadata for job %s: %v", jobID, createErr)
				errTxt = fmt.Sprintf("%s (failed to preserve retry metadata: %v)", errTxt, createErr)
			}
			fail(errTxt)
			return
		}

		// Save/update the record for current job
		rec, _ = m.torrentRepo.GetTorrentJob(ctx, jobID)
		if rec != nil {
			rec = cloneTorrentRecord(rec)
			rec.InfoHash = infoHash
			rec.TorrentFilePath = torrentFilePath
			_ = m.torrentRepo.UpdateTorrentJob(ctx, rec)
		}
	}

	timeoutSecs := m.getMetadataTimeoutSeconds()
	timeoutCh := time.After(time.Duration(timeoutSecs) * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var metadata *TorrentInfo
	var lastState string
	var seeders int
	var leechers int
	var wasPaused bool
	var errorState string
	var disappeared bool
	var trackerError string

	// Perform initial state check immediately before ticker
	if rawProvider, ok := torrentEng.(ITorrentRawStateProvider); ok {
		if rawSt, errRaw := rawProvider.GetRawState(ctx, infoHash); errRaw == nil && rawSt != "" {
			lastState = rawSt
			if rawSt == "pausedDL" || rawSt == "stoppedDL" || rawSt == "pausedUP" || rawSt == "stoppedUP" {
				wasPaused = true
			}
			if rawSt == "error" || rawSt == "missingFiles" {
				errorState = rawSt
			}
		}
	}
	if lastState == "" {
		if status, errStatus := torrentEng.Status(ctx, j); errStatus == nil && status != nil {
			lastState = status.RawState
			if lastState == "pausedDL" || lastState == "stoppedDL" || status.Status == StatusPaused {
				wasPaused = true
			}
		}
	}

loop:
	for {
		select {
		case <-ctx.Done():
			log.Printf("acquireTorrentMetadata: job %s background task stopped on shutdown", jobID)
			return
		case <-timeoutCh:
			break loop
		case <-ticker.C:
			current, err := m.repo.GetByID(ctx, jobID)
			if err != nil || current == nil || current.Status == StatusCancelled {
				log.Printf("acquireTorrentMetadata: job %s cancelled in DB", jobID)
				abandoned = err == nil
				return
			}

			// Preserve raw state directly across engine boundary
			var rawSt string
			if rawProvider, ok := torrentEng.(ITorrentRawStateProvider); ok {
				rawSt, _ = rawProvider.GetRawState(ctx, infoHash)
			}
			if rawSt == "" {
				if status, errStatus := torrentEng.Status(ctx, j); errStatus == nil && status != nil {
					rawSt = status.RawState
				}
			}

			if rawSt != "" {
				lastState = rawSt
				if rawSt == "error" || rawSt == "missingFiles" {
					errorState = rawSt
					break loop
				}
				if rawSt == "pausedDL" || rawSt == "stoppedDL" || rawSt == "pausedUP" || rawSt == "stoppedUP" {
					wasPaused = true
				}
			}

			// Inspect tracker error diagnostics
			if trackerCtrl, ok := torrentEng.(ITrackerController); ok {
				if trackers, errTr := trackerCtrl.GetTrackers(ctx, j); errTr == nil {
					for _, tr := range trackers {
						u := tr.URL
						if strings.Contains(u, "[DHT]") || strings.Contains(u, "[PeX]") || strings.Contains(u, "[LSD]") {
							continue
						}
						if tr.Status == 4 || (tr.Msg != "" && !strings.EqualFold(tr.Msg, "Tracker was not contacted") && !strings.EqualFold(tr.Msg, "Updating...")) {
							cleanURL := sanitizeTrackerURL(u)
							msg := tr.Msg
							if msg == "" {
								msg = "tracker reported an error"
							}
							trackerError = fmt.Sprintf("%s (%s)", cleanURL, msg)
						}
					}
				}
			}

			info, err := torrentEng.GetTorrentInfo(ctx, infoHash)
			if err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "not found") {
					disappeared = true
					break loop
				}
				continue
			}

			if info != nil {
				seeders = info.Seeders
				leechers = info.Leechers

				if info.Name != "" && info.Name != infoHash {
					files, errFiles := torrentEng.GetFiles(ctx, infoHash)
					if errFiles == nil && len(files) > 0 {
						if stopErr := m.verifyTorrentStopped(ctx, j, torrentEng, infoHash, 3*time.Second); stopErr != nil {
							log.Printf("acquireTorrentMetadata: failed to verify torrent %s stopped after metadata acquisition: %v", infoHash, stopErr)
							if m.torrentRepo != nil && infoHash != "" {
								rec, _ := m.torrentRepo.GetTorrentJob(ctx, jobID)
								rec = cloneTorrentRecord(rec)
								if rec == nil {
									rec = &TorrentJobRecord{JobID: jobID, SeedingPolicy: j.SeedingPolicy, CustomTrackers: j.CustomTrackers}
								}
								rec.InfoHash = infoHash
								rec.TorrentFilePath = torrentFilePath
								_ = m.torrentRepo.UpdateTorrentJob(ctx, rec)
							}

							j.EngineID = infoHash
							fail(fmt.Sprintf("failed to verify torrent stopped after metadata acquisition: %v", stopErr))
							return
						}

						metadata = info
						break loop
					}
				}
			}
		}
	}

	if metadata == nil {
		var normErr string
		if disappeared {
			normErr = "torrent disappeared from " + engineDisplayName(engineName)
		} else if errorState != "" {
			normErr = fmt.Sprintf("%s returned error state: %s", engineSentenceName(engineName), errorState)
		} else if wasPaused || lastState == "pausedDL" || lastState == "stoppedDL" {
			normErr = "metadata timed out while torrent was paused"
		} else if trackerError != "" {
			normErr = fmt.Sprintf("tracker reported an error: %s", trackerError)
		} else {
			normErr = fmt.Sprintf("metadata timed out with zero connected peers (%d seeds, %d leechers)", seeders, leechers)
		}

		log.Printf("acquireTorrentMetadata: job %s metadata acquisition failed (infoHash=%s): %s", jobID, infoHash, normErr)

		// Persist retry info before removing the torrent from its engine
		if m.torrentRepo != nil && infoHash != "" {
			rec, _ := m.torrentRepo.GetTorrentJob(ctx, jobID)
			rec = cloneTorrentRecord(rec)
			if rec == nil {
				rec = &TorrentJobRecord{JobID: jobID, SeedingPolicy: j.SeedingPolicy, CustomTrackers: j.CustomTrackers}
			}
			rec.InfoHash = infoHash
			rec.TorrentFilePath = torrentFilePath
			_ = m.torrentRepo.UpdateTorrentJob(ctx, rec)
		}

		j.EngineID = infoHash
		fail(normErr)

		if infoHash != "" && !keepsTorrentData(ctx, torrentEng, infoHash) {
			_ = torrentEng.RemoveTorrent(ctx, infoHash, false)
		}
		return
	}

	// Verify job state before updating
	current, err := m.repo.GetByID(ctx, jobID)
	if err != nil || current == nil || current.Status == StatusCancelled {
		log.Printf("acquireTorrentMetadata: job %s was cancelled before completion", jobID)
		abandoned = err == nil
		return
	}

	// Save torrent info
	j.Name = metadata.Name
	j.TorrentInfo = metadata
	j.TotalBytes = metadata.TotalSize
	j.Status = StatusAwaitingSelection
	if !save() {
		log.Printf("acquireTorrentMetadata: job %s changed before completion", jobID)
		return
	}

	// Save torrent job record
	if m.torrentRepo != nil {
		rec, _ := m.torrentRepo.GetTorrentJob(ctx, jobID)
		rec = cloneTorrentRecord(rec)
		if rec == nil {
			rec = &TorrentJobRecord{JobID: jobID, SeedingPolicy: j.SeedingPolicy, CustomTrackers: j.CustomTrackers}
		}
		rec.InfoHash = infoHash
		rec.Name = metadata.Name
		rec.TotalSize = metadata.TotalSize
		rec.TorrentFilePath = torrentFilePath
		_ = m.torrentRepo.UpdateTorrentJob(ctx, rec)

		// Fetch and save file list
		files, err := torrentEng.GetFiles(ctx, infoHash)
		if err == nil && len(files) > 0 {
			var records []TorrentFileRecord
			for _, f := range files {
				records = append(records, TorrentFileRecord{
					JobID:     jobID,
					FileIndex: f.Index,
					Path:      f.Path,
					Size:      f.Size,
					Selected:  true,
					Priority:  string(PriorityNormal),
				})
			}
			m.torrentRepo.SaveTorrentFiles(ctx, jobID, records)
		}
	}
	if len(j.CustomTrackers) > 0 {
		if _, trackerErr := m.applyTorrentTrackerSnapshot(ctx, j); trackerErr != nil {
			log.Printf("acquireTorrentMetadata: custom trackers not applied for job %s: %v", jobID, trackerErr)
		}
	}

	m.publish(EventJobUpdated, j)
	log.Printf("acquireTorrentMetadata: metadata acquired for job %s (infoHash=%s): %s", jobID, infoHash, metadata.Name)

	if choice, ok := m.retryChoices.LoadAndDelete(jobID); ok {
		m.restartTorrentWithSavedChoice(ctx, jobID, choice.(*savedTorrentChoice))
	}
}

// StartTorrent starts a torrent download after file selection.
func (m *Manager) StartTorrent(ctx context.Context, id string, selections []TorrentFileSelection, seedAfterComplete bool) (*Job, error) {
	mode := networkpolicy.SeedingModeNone
	if seedAfterComplete {
		mode = networkpolicy.SeedingModeUnlimited
	}
	policy := networkpolicy.SeedingPolicy{Mode: mode}
	return m.StartTorrentWithPolicy(ctx, id, selections, policy)
}

// StartTorrentWithPolicy starts a selected torrent using a normalized seeding policy.
func (m *Manager) StartTorrentWithPolicy(ctx context.Context, id string, selections []TorrentFileSelection, policy networkpolicy.SeedingPolicy) (*Job, error) {
	if err := networkpolicy.ValidateSeeding(policy); err != nil {
		return nil, &AppError{Code: ErrInvalidSeedingPolicy, Message: err.Error()}
	}
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Type != TypeTorrent {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "torrent operations are only available for torrent jobs"}
	}

	if j.Status != StatusAwaitingSelection {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot start torrent from %s state", j.Status)}
	}

	eng, ok := m.engines.Get(torrentEngineOf(j))
	if !ok {
		return nil, torrentEngineMissing(torrentEngineOf(j))
	}

	torrentEng, ok := eng.(ITorrentEngine)
	if !ok {
		return nil, &AppError{Code: ErrEngineError, Message: "engine does not support torrent operations"}
	}

	// 1. Fetch available files from engine for index validation
	existingFiles, err := torrentEng.GetFiles(ctx, j.EngineID)
	if err != nil || len(existingFiles) == 0 {
		return nil, &AppError{Code: ErrEngineError, Message: "failed to retrieve torrent file list for validation"}
	}
	validIndices := make(map[int]bool)
	for _, f := range existingFiles {
		validIndices[f.Index] = true
	}

	// 2. Validate selections: index, duplicates, priorities, count >= 1
	if len(selections) != len(existingFiles) {
		return nil, &AppError{Code: ErrInvalidRequest, Message: "torrent selection must include every file exactly once"}
	}

	seenIndex := make(map[int]bool)
	hasSelected := false

	for _, s := range selections {
		if !validIndices[s.Index] {
			return nil, &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("unknown file index: %d", s.Index)}
		}
		if seenIndex[s.Index] {
			return nil, &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("duplicate file index: %d", s.Index)}
		}
		seenIndex[s.Index] = true

		if !ValidPriority(s.Priority) {
			return nil, &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("invalid priority %q for file index %d", s.Priority, s.Index)}
		}

		if s.Priority != PrioritySkip {
			hasSelected = true
		}
	}

	if len(seenIndex) != len(existingFiles) {
		return nil, &AppError{Code: ErrInvalidRequest, Message: "torrent selection must include every file exactly once"}
	}

	if !hasSelected {
		return nil, &AppError{Code: ErrNoFilesSelected, Message: "at least one file must be selected"}
	}

	// 3. Calculate selected payload bytes
	fileSizeMap := make(map[int]int64)
	for _, f := range existingFiles {
		fileSizeMap[f.Index] = f.Size
	}

	selectedBytes, loadedBytes := int64(0), int64(0) // a torrent can go on after an error
	for _, s := range selections {
		if s.Priority != PrioritySkip {
			selectedBytes += fileSizeMap[s.Index]
		}
	}
	if keepsTorrentData(ctx, torrentEng, j.EngineID) {
		loaded := make(map[int]int64)
		for _, f := range existingFiles {
			if f.Selected { // the data of another one is loaded again
				loaded[f.Index] = int64(float64(f.Size) * min(f.Progress, 100) / 100)
			}
		}
		for _, s := range selections {
			if s.Priority != PrioritySkip {
				loadedBytes += loaded[s.Index]
			}
		}
	}

	// 4. Perform disk preflight check BEFORE mutating engine file priorities or queueing
	targetDir := j.DestinationDir
	if targetDir == "" {
		targetDir = m.downloadDir
	}
	if m.storageService != nil {
		if preflightErr := m.storageService.Preflight(ctx, targetDir, j.WorkDir, selectedBytes, loadedBytes); preflightErr != nil {
			return nil, mapStorageError(preflightErr)
		}
	}

	// 5. Apply file priorities in the engine while torrent remains stopped
	if err := torrentEng.SetFilePriorities(ctx, j.EngineID, selections); err != nil {
		return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("failed to set file priorities: %v", err)}
	}

	// 5b. Verify file priorities in the engine before queueing or starting
	if err := m.verifyTorrentFilePriorities(ctx, torrentEng, j.EngineID, selections, 3*time.Second); err != nil {
		log.Printf("StartTorrentWithPolicy: file priority verification failed for job %s: %v", j.ID, err)
		return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("failed to verify file priorities in engine: %v", err)}
	}

	// 6. Apply seeding policy to engine while torrent remains stopped
	if controller, ok := eng.(ISeedingPolicyController); ok {
		if err := controller.ApplySeedingPolicy(ctx, j, policy); err != nil {
			return nil, &AppError{Code: ErrNetworkSettingApplicationFailed, Message: fmt.Sprintf("failed to apply seeding policy: %v", err)}
		}
	}

	// The engine work above takes a while: go on with the job as it is stored now. The lock keeps a cancellation out
	// until the selection is saved.
	stateLock, err := m.lockJobState(ctx, id, userActionWait)
	if err != nil {
		return nil, err
	}
	unlock := sync.OnceFunc(stateLock.Unlock)
	defer unlock()
	stored, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}
	if stored.Status != StatusAwaitingSelection {
		return nil, errJobChanged
	}
	copyUserSettings(j, stored)

	// 7. Retrieve torrent job record (stop immediately on real error)
	var rec *TorrentJobRecord
	if m.torrentRepo != nil {
		var getErr error
		rec, getErr = m.torrentRepo.GetTorrentJob(ctx, id)
		if getErr != nil && getErr.Error() != "not found" {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to get torrent job record: %v", getErr)}
		}
		if rec != nil {
			rec = cloneTorrentRecord(rec)
			rec.SeedAfterComplete = policy.Mode != networkpolicy.SeedingModeNone
			rec.SeedingPolicy = policy
		}
	}

	// 8. Retrieve next queue position (stop immediately on error)
	var pos int64
	if m.queueRepo != nil {
		prio := j.Priority
		if prio == "" {
			prio = JobPriorityNormal
		}
		var posErr error
		pos, posErr = m.queueRepo.NextPosition(ctx, prio)
		if posErr != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to calculate next queue position: %v", posErr)}
		}
	} else {
		pos = time.Now().UnixNano()
	}

	qe := &QueueEntry{
		JobID:      j.ID,
		Position:   pos,
		Action:     QueueActionStart,
		EnqueuedAt: time.Now(),
		UpdatedAt:  time.Now(),
	}

	j.TotalBytes = selectedBytes
	j.SeedingPolicy = policy
	j.SeedAfterComplete = policy.Mode != networkpolicy.SeedingModeNone
	j.Status = StatusQueued
	j.Error = ""
	j.UpdatedAt = time.Now()

	// 9. Transactionally persist selection, seeding policy, job state, and queue entry
	var records []TorrentFileRecord
	for _, s := range selections {
		records = append(records, TorrentFileRecord{
			JobID:     id,
			FileIndex: s.Index,
			Size:      fileSizeMap[s.Index],
			Selected:  s.Priority != PrioritySkip,
			Priority:  string(s.Priority),
		})
	}

	if m.torrentRepo != nil {
		if err := m.torrentRepo.PersistTorrentSelectionAndEnqueue(ctx, j, records, rec, qe); err != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to save torrent selection and queue: %v", err)}
		}
	} else {
		if err := m.enqueueJob(ctx, j, QueueActionStart); err != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to enqueue torrent job: %v", err)}
		}
		if err := m.repo.Update(ctx, j); err != nil {
			if m.queueRepo != nil {
				m.queueRepo.Delete(ctx, j.ID)
			}
			return nil, fmt.Errorf("update job status: %w", err)
		}
	}
	unlock()

	// Fallback for test doubles created without scheduler
	if m.scheduler == nil {
		if prepErr := m.prepareNetworkDispatch(ctx, j, eng); prepErr != nil {
			return nil, prepErr
		}
		if err := torrentEng.StartDownload(ctx, j.EngineID); err != nil {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("failed to start torrent: %v", err)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			if m.queueRepo != nil {
				m.queueRepo.Delete(ctx, j.ID)
			}
			m.publish(EventJobFailed, j)
			return j, nil
		}
		if err := m.confirmTorrentEngineActive(ctx, j, torrentEng, 3*time.Second); err != nil {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("failed to confirm torrent start: %v", err)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			if m.queueRepo != nil {
				m.queueRepo.Delete(ctx, j.ID)
			}
			m.publish(EventJobFailed, j)
			return j, nil
		}
		if limitErr := m.applyJobLimits(ctx, j, eng, false); limitErr != nil {
			j.NetworkReconcilePending = true
		}
		j.Status = StatusDownloading
		j.UpdatedAt = time.Now()
		m.repo.Update(ctx, j)
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, j.ID)
		}
		m.addActive(j)
		m.publish(EventJobUpdated, j)
		return j, nil
	}

	m.publish(EventJobUpdated, j)

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

// StopSeeding stops seeding a completed torrent and marks it completed.
func (m *Manager) StopSeeding(ctx context.Context, id string) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Type != TypeTorrent {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "stop seeding is only valid for torrent jobs"}
	}

	if j.Status != StatusSeeding {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot stop seeding from %s state", j.Status)}
	}

	stopped, err := m.stopSeedingWithReason(ctx, j, "manual")
	if err != nil {
		var finErr *TorrentFinalizeError
		if errors.As(err, &finErr) && finErr.Kind == TorrentFinalizeCleanupFailure {
			return j, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("torrent completed but its removal from %s is pending: %v", engineDisplayName(torrentEngineOf(j)), err)}
		}
		if !stopped {
			return nil, &AppError{Code: ErrEngineError, Message: "failed to stop torrent seeding"}
		}
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to persist completed status: %v", err)}
	}

	return j, nil
}

// GetTorrentFiles returns the file list for a torrent job.
func (m *Manager) GetTorrentFiles(ctx context.Context, id string) ([]TorrentFile, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Type != TypeTorrent {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "not a torrent job"}
	}

	if j.EngineID == "" {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "torrent metadata not yet available"}
	}

	eng, ok := m.engines.Get(torrentEngineOf(j))
	if !ok {
		return nil, torrentEngineMissing(torrentEngineOf(j))
	}

	torrentEng, ok := eng.(ITorrentEngine)
	if !ok {
		return nil, &AppError{Code: ErrEngineError, Message: "engine does not support torrent operations"}
	}

	return torrentEng.GetFiles(ctx, j.EngineID)
}

// errPauseTooLate answers a pause that arrives when the last bytes are there and the file is being saved.
var errPauseTooLate = &AppError{Code: ErrInvalidJobState, Message: "The download has finished and its file is being saved. It can no longer be paused."}

// Pause pauses an active or queued download.
func (m *Manager) Pause(ctx context.Context, id string) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if err := ValidateTransition(j.Status, StatusPaused); err != nil {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot pause a %s job", j.Status)}
	}

	if j.Status == StatusQueued {
		paused, err := m.transitionJob(ctx, id, StatusQueued, func(j *Job) {
			j.Status = StatusPaused
			j.Error = "" // the reason it was waiting ends here
			j.UpdatedAt = time.Now()
		})
		if err != nil {
			return nil, asAppError(err, "failed to save the paused state")
		}
		return paused, nil
	}

	// The engine is paused first and without the lock. The download can finish at the same moment; then nothing is
	// written here and the progress monitor completes the job.
	var last *EngineStatus
	if j.EngineID != "" {
		eng, ok := m.engines.Get(j.Engine)
		if !ok {
			return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine %q not available", j.Engine)}
		}
		pauseErr := eng.Pause(ctx, j)
		last = m.statusAfterPause(ctx, eng, j)
		if last != nil && last.Status == StatusCompleted {
			return m.finishedInsteadOfPaused(ctx, id)
		}
		if pauseErr != nil {
			var appErr *AppError
			if errors.As(pauseErr, &appErr) {
				return nil, appErr
			}
			return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine pause failed: %v", pauseErr)}
		}
	}

	stateLock, err := m.lockJobState(ctx, id, userActionWait)
	if errors.Is(err, errJobBusy) {
		return m.finishedInsteadOfPaused(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	defer stateLock.Unlock()
	j, err = m.mutateJobLocked(ctx, id, func(j *Job) (bool, error) {
		if j.Status == StatusCompleted || j.Status == StatusPaused {
			return false, nil // finished, or the monitor already recorded the pause
		}
		if ValidateTransition(j.Status, StatusPaused) != nil {
			return false, errJobChanged
		}
		j.Status = StatusPaused
		j.Error = "" // an active download carries only the reason it was waiting, which ends here

		// The engine knows more than what was stored last.
		if last != nil && last.Status == StatusPaused && last.CompletedBytes > 0 {
			j.Progress, j.CompletedBytes = last.Progress, last.CompletedBytes
			if last.TotalBytes > 0 {
				j.TotalBytes = last.TotalBytes
			}
		}
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		return true, nil
	})
	if err != nil {
		log.Printf("Pause: update job status for %s failed: %v", id, err)
		return nil, asAppError(err, "the download is paused, but this could not be saved")
	}
	if j.Status == StatusCompleted {
		return j, nil
	}

	if m.queueRepo != nil {
		if err := m.enqueueJob(ctx, j, QueueActionResume); err != nil {
			// Resume creates a missing entry itself.
			log.Printf("Pause: failed to add the queue entry of job %s: %v", id, err)
		}
	}
	m.removeActive(id)
	m.publish(EventJobUpdated, j)

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

// statusAfterPause asks the engine how far the download that was just paused has come; it can already have finished. A
// torrent keeps its place in the engine after it finished, so pausing it stays possible: the answer is nil then.
func (m *Manager) statusAfterPause(ctx context.Context, eng IEngine, j *Job) *EngineStatus {
	if j.Type == TypeTorrent {
		return nil
	}
	paused := *j
	paused.Status = StatusPaused // the built-in engine starts a DOWNLOADING job it does not know
	status, err := eng.Status(ctx, &paused)
	if err != nil {
		return nil
	}
	return status
}

func (m *Manager) finishedInsteadOfPaused(ctx context.Context, id string) (*Job, error) {
	if j, err := m.repo.GetByID(ctx, id); err == nil && j != nil && j.Status == StatusCompleted {
		return j, nil
	}
	return nil, errPauseTooLate
}

// asAppError keeps an error that is meant for the user and describes any other one as an internal problem.
func asAppError(err error, what string) error {
	var appErr *AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	return &AppError{Code: ErrInternalError, Message: fmt.Sprintf("%s: %v", what, err)}
}

// Resume resumes a paused download via the queue scheduler.
func (m *Manager) Resume(ctx context.Context, id string) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Status == StatusAwaitingSelection {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "cannot resume a job awaiting format selection"}
	}

	if err := ValidateTransition(j.Status, StatusQueued); err != nil {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot resume a %s job", j.Status)}
	}

	action := QueueActionResume
	if m.queueRepo != nil {
		entry, getErr := m.queueRepo.Get(ctx, id)
		if getErr != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to read queue entry: %v", getErr)}
		}
		if entry != nil {
			action = entry.Action
			entry.UpdatedAt = time.Now()
			if err := m.queueRepo.Enqueue(ctx, entry); err != nil {
				return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to update queue entry: %v", err)}
			}
		} else {
			if j.EngineID == "" {
				action = QueueActionStart // paused before it ever started
			}
			if err := m.enqueueJob(ctx, j, action); err != nil {
				return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to enqueue resume queue item: %v", err)}
			}
		}
	}

	j, err = m.transitionJob(ctx, id, j.Status, func(j *Job) {
		j.Status = StatusQueued
		j.Error = ""
		j.UpdatedAt = time.Now()
	})
	if err != nil {
		m.dropUnusedQueueEntry(ctx, id, err)
		return nil, asAppError(err, "failed to save the queued state")
	}

	// Fallback for test doubles created without scheduler
	if m.scheduler == nil {
		eng, ok := m.engines.Get(j.Engine)
		if !ok {
			return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine %q not available for resume", j.Engine)}
		}
		if action == QueueActionStart {
			if prepErr := m.prepareNetworkDispatch(ctx, j, eng); prepErr != nil {
				return nil, prepErr
			}
			if j.Type == TypeTorrent {
				torrentEng, ok := eng.(ITorrentEngine)
				if !ok {
					return nil, &AppError{Code: ErrEngineError, Message: "engine does not support torrent operations"}
				}
				if err := torrentEng.StartDownload(ctx, j.EngineID); err != nil {
					return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine start failed: %v", err)}
				}
				if err := m.confirmTorrentEngineActive(ctx, j, torrentEng, 3*time.Second); err != nil {
					return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("failed to confirm torrent start: %v", err)}
				}
			} else {
				engineID, err := eng.Start(ctx, j, m.fallbackExecDir(ctx, j))
				if err != nil {
					return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine start failed: %v", err)}
				}
				j.EngineID = engineID
			}
		} else {
			if prepErr := m.prepareTorrentConnections(ctx, j, eng); prepErr != nil {
				return nil, prepErr
			}
			if err := eng.Resume(ctx, j); err != nil {
				return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine resume failed: %v", err)}
			}
			if j.Type == TypeTorrent {
				if torrentEng, ok := eng.(ITorrentEngine); ok {
					if err := m.confirmTorrentEngineActive(ctx, j, torrentEng, 3*time.Second); err != nil {
						return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("failed to confirm torrent resume: %v", err)}
					}
				}
			}
		}
		if limitErr := m.applyJobLimits(ctx, j, eng, false); limitErr != nil {
			j.NetworkReconcilePending = true
		}
		j.Status = StatusDownloading
		j.UpdatedAt = time.Now()
		m.repo.Update(ctx, j)
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, j.ID)
		}
		m.addActive(j)
		m.publish(EventJobUpdated, j)
		return j, nil
	}

	m.scheduler.Kick()

	return j, nil
}

// Cancel cancels a download.
func (m *Manager) cleanupTerminalEngineState(j *Job) {
	if j == nil || j.Engine == "" {
		return
	}
	if eng, ok := m.engines.Get(j.Engine); ok && eng != nil {
		if cleanupEng, ok := eng.(ICleanupableEngine); ok {
			cleanupEng.Cleanup(j.ID)
		}
	}
}

// maxCancelAttempts bounds re-evaluation when a conditional cancel loses a race to a concurrent transition.
const maxCancelAttempts = 3

func (m *Manager) Cancel(ctx context.Context, id string) (*Job, error) {
	return m.cancel(ctx, id, 1)
}

func (m *Manager) cancel(ctx context.Context, id string, attempt int) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if err := ValidateTransition(j.Status, StatusCancelled); err != nil {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot cancel a %s job", j.Status)}
	}

	if j.Status == StatusAwaitingSelection {
		return m.cancelAwaitingSelection(ctx, j, attempt)
	}
	// The cancellation commits only if the job is still in the state observed here. A concurrent dispatch that
	// moved QUEUED -> DOWNLOADING first makes the conditional write fail; the cancel is then re-evaluated from the
	// authoritative state, which now carries the engine ID to cancel.
	observed := j.Status

	// Checked before the engine is told: a file that is being saved cannot be cancelled any more, and a copy to a slow
	// drive takes too long to wait for it.
	if stateLock, err := m.lockJobState(ctx, id, userActionWait); err != nil {
		return nil, err
	} else {
		stateLock.Unlock()
	}

	// If job has an EngineID, cancel in engine first and enforce success
	if j.EngineID != "" {
		eng, ok := m.engines.Get(j.Engine)
		if !ok {
			return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine %q not available for cancellation", j.Engine)}
		}
		if err := eng.Cancel(ctx, j); IsEngineUnavailable(err) && isDirectHTTPEngine(j.Engine) && (observed == StatusPaused || observed == StatusQueued) {
			// aria2 is closed and did not work on the download anyway.
			log.Printf("job %s is cancelled without its engine: %v", id, err)
		} else if err != nil {
			log.Printf("engine cancel failed for job %s: %v", id, err)
			return nil, &AppError{Code: ErrEngineError, Message: fmt.Sprintf("engine cancel failed: %v", err)}
		}
	} else if j.Type == TypeTorrent && m.torrentRepo != nil {
		rec, _ := m.torrentRepo.GetTorrentJob(ctx, id)
		if rec != nil && rec.InfoHash != "" {
			if eng, ok := m.engines.Get(torrentEngineOf(j)); ok {
				_ = eng.Cancel(ctx, &Job{ID: id, Engine: j.Engine, EngineID: rec.InfoHash})
			}
		}
	}

	m.triggerCancel(id)

	j.Status = StatusCancelled
	j.Error = "" // what the job was waiting for no longer matters
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = time.Now()

	// Persist CANCELLED status FIRST before deleting queue entry or publishing event. The commit, active-set
	// removal and announcement run under the job's state lock so a concurrent engine observation (monitor tick) is
	// applied entirely before or entirely after them, never in between.
	stateLock := m.jobStateLock(id)
	stateLock.Lock()
	won, err := m.repo.UpdateIfStatus(ctx, j, observed)
	if err != nil {
		stateLock.Unlock()
		log.Printf("Cancel: external cancellation succeeded for job %s but CANCELLED state persistence failed: %v", id, err)
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to persist cancel state: %v", err)}
	}
	if !won {
		stateLock.Unlock()
		if finished, err := m.finishedInsteadOfCancelled(ctx, id); finished != nil || err != nil {
			return finished, err
		}
		if attempt >= maxCancelAttempts {
			return nil, &AppError{Code: ErrInvalidJobState, Message: "job state changed during cancellation; retry the cancel"}
		}
		return m.cancel(ctx, id, attempt+1)
	}

	if m.queueRepo != nil {
		if delErr := m.queueRepo.Delete(ctx, id); delErr != nil {
			log.Printf("Cancel: queue delete failed for job %s: %v", id, delErr)
		}
	}

	m.releaseCancelledJob(id, observed)
	log.Printf("job %s cancelled by user request (was %s, type %s, engine %s)", id, observed, j.Type, j.Engine)
	m.publish(EventJobCancelled, j)
	stateLock.Unlock()
	m.cleanupTerminalEngineState(j)

	if j.Type == TypeMedia && m.storageService != nil && j.WorkDir != "" {
		if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
			log.Printf("Cancel: cleanup workdir error for job %s: %v", j.ID, err)
		}
	}
	// D-6: CANCELLED is terminal, so the staged partial and its aria2 control file can never be legitimately resumed;
	// they live only in this Job's own work directory and are removed (never another Job's or a user's file).
	m.cleanupStagedDirectWorkDir(ctx, j)

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

// cancelAwaitingSelection cancels a job observed in AWAITING_SELECTION with a conditional transaction that
// cannot be overwritten by SelectFormat. If selection (or another transition) won first, the cancel is
// re-evaluated from the authoritative state, e.g. as an ordinary QUEUED cancellation that removes the queue entry.
func (m *Manager) cancelAwaitingSelection(ctx context.Context, j *Job, attempt int) (*Job, error) {
	stateLock := m.jobStateLock(j.ID)
	stateLock.Lock()
	won, err := m.repo.CancelAwaitingSelection(ctx, j.ID)
	stateLock.Unlock()
	if err != nil {
		log.Printf("Cancel: CANCELLED state persistence failed for awaiting-selection job %s: %v", j.ID, err)
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to persist cancel state: %v", err)}
	}
	if !won {
		if attempt >= maxCancelAttempts {
			return nil, &AppError{Code: ErrInvalidJobState, Message: "job state changed during cancellation; retry the cancel"}
		}
		return m.cancel(ctx, j.ID, attempt+1)
	}

	cancelled, getErr := m.repo.GetByID(ctx, j.ID)
	if getErr != nil || cancelled == nil {
		cancelled = j
		cancelled.Status = StatusCancelled
		cancelled.SpeedBytesPerSecond = 0
		cancelled.ETASeconds = 0
		cancelled.UpdatedAt = time.Now()
	}

	m.removeActive(cancelled.ID)
	// Every transition to CANCELLED is logged with its source (Stage B saw an unexplained second cancelled job).
	log.Printf("job %s cancelled by user request while awaiting format/file selection (type %s, engine %s)", cancelled.ID, cancelled.Type, cancelled.Engine)
	m.publish(EventJobCancelled, cancelled)
	m.cleanupTerminalEngineState(cancelled)
	if cancelled.Type == TypeTorrent {
		// C2b (Stage C): the torrent GoDownloader added for metadata stayed in its engine after this cancel.
		m.removeOwnedTorrentAfterCancel(ctx, cancelled)
	}

	if cancelled.Type == TypeMedia && m.storageService != nil && cancelled.WorkDir != "" {
		if err := m.storageService.CleanupWorkDir(ctx, cancelled.ID, cancelled.WorkDir); err != nil {
			log.Printf("Cancel: cleanup workdir error for job %s: %v", cancelled.ID, err)
		}
	}

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return cancelled, nil
}

// DeleteJobOptions configures the job deletion operation.
type DeleteJobOptions struct {
	DeleteFiles bool
}

// isPathInsideDir reports whether targetPath resides strictly inside baseDir (and is not baseDir itself).
func isPathInsideDir(targetPath, baseDir string) bool {
	if targetPath == "" || baseDir == "" {
		return false
	}
	cleanBase, err := filepath.Abs(baseDir)
	if err != nil {
		cleanBase = filepath.Clean(baseDir)
	}
	cleanTarget, err := filepath.Abs(targetPath)
	if err != nil {
		cleanTarget = filepath.Clean(targetPath)
	}
	if cleanTarget == cleanBase {
		return false
	}
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return false
	}
	return true
}

// Delete removes a terminal download job from GoDownloader, optionally deleting owned user files from storage.
func (m *Manager) Delete(ctx context.Context, id string, opts DeleteJobOptions) error {
	// A download is stored as completed a moment before its work folder is gone. Whoever ended it holds the state lock
	// until then, and a job that has ended under the lock is not touched by the engine side any more.
	stateLock, err := m.lockJobState(ctx, id, userActionWait)
	if err != nil {
		return err
	}
	j, err := m.getJobOrError(ctx, id)
	stateLock.Unlock()
	if err != nil {
		return err
	}

	// 1. Validate terminal state
	switch j.Status {
	case StatusCompleted, StatusCancelled, StatusFailed:
		// Terminal status: deletion allowed
	default:
		return &AppError{
			Code:    ErrInvalidJobState,
			Message: "Cancel the download before deleting it.",
		}
	}

	// 2. Load authoritative metadata before deleting any database records
	engineID := j.EngineID
	var torrentRec *TorrentJobRecord
	var torrentFiles []TorrentFileRecord
	if m.torrentRepo != nil && isTorrentJob(j) {
		var err error
		torrentRec, err = m.torrentRepo.GetTorrentJob(ctx, id)
		if err != nil {
			log.Printf("Delete: failed to get torrent record for job %s: %v", id, err)
			return &AppError{
				Code:    ErrInternalError,
				Message: fmt.Sprintf("failed to get torrent record: %v", err),
			}
		}
		if engineID == "" && torrentRec != nil && torrentRec.InfoHash != "" {
			engineID = torrentRec.InfoHash
		}
		torrentFiles, err = m.torrentRepo.GetTorrentFiles(ctx, id)
		if err != nil {
			log.Printf("Delete: failed to get torrent files for job %s: %v", id, err)
			return &AppError{
				Code:    ErrInternalError,
				Message: fmt.Sprintf("failed to get torrent files: %v", err),
			}
		}
	}

	var directTargetFile string
	if j.Type == TypeDownload || j.Engine == "aria2" {
		directTargetFile = j.FinalPath
		// A staged direct Job publishes to the destination only through finalization; before that its partial
		// lives in its work directory (removed below), so there is no destination file to resolve from the engine.
		if directTargetFile == "" && j.EngineID != "" && !isStagedDirect(j) {
			if eng, ok := m.engines.Get(j.Engine); ok && eng != nil {
				if st, err := eng.Status(ctx, j); err == nil && st != nil && st.OutputPath != "" {
					directTargetFile = st.OutputPath
				}
			}
		}
	}

	// 3. Pre-validate ALL file paths BEFORE performing any destructive engine or file side effects
	if opts.DeleteFiles {
		if isTorrentJob(j) {
			if len(torrentFiles) > 0 && j.DestinationDir != "" {
				for _, f := range torrentFiles {
					if !f.Selected || f.Path == "" {
						continue
					}
					fullPath := filepath.Join(j.DestinationDir, f.Path)
					if !isPathInsideDir(fullPath, j.DestinationDir) {
						log.Printf("Delete: refusing to delete unsafe torrent file path %q for job %s", fullPath, id)
						return &AppError{
							Code:    ErrStorageError,
							Message: fmt.Sprintf("refusing to delete unsafe file path %q outside destination", f.Path),
						}
					}
				}
			}
			if j.FinalPath != "" && filepath.Clean(j.FinalPath) != filepath.Clean(j.DestinationDir) {
				if !isPathInsideDir(j.FinalPath, j.DestinationDir) {
					log.Printf("Delete: refusing to delete unsafe final path %q for job %s", j.FinalPath, id)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("refusing to delete unsafe final path %q outside destination", j.FinalPath),
					}
				}
			}
		} else if j.Type == TypeDownload || j.Engine == "aria2" {
			if directTargetFile == "" && !isStagedDirect(j) {
				log.Printf("Delete: cannot safely determine authoritative direct download path for job %s", id)
				return &AppError{
					Code:    ErrStorageError,
					Message: "cannot safely determine output path to delete",
				}
			}
			if directTargetFile != "" && !isPathInsideDir(directTargetFile, j.DestinationDir) {
				log.Printf("Delete: refusing to delete unsafe direct download file path %q for job %s", directTargetFile, id)
				return &AppError{
					Code:    ErrStorageError,
					Message: fmt.Sprintf("refusing to delete unsafe file path %q outside destination", directTargetFile),
				}
			}
		} else if j.Type == TypeMedia {
			if j.FinalPath != "" && !isPathInsideDir(j.FinalPath, j.DestinationDir) {
				log.Printf("Delete: refusing to delete unsafe media path %q for job %s", j.FinalPath, id)
				return &AppError{
					Code:    ErrStorageError,
					Message: fmt.Sprintf("refusing to delete unsafe file path %q outside destination", j.FinalPath),
				}
			}
		}
	}

	var filesInUse map[string]bool
	if opts.DeleteFiles && len(torrentFiles) > 0 {
		if filesInUse, err = m.torrentFilesInUse(ctx, j); err != nil {
			return &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to check the files of other torrents: %v", err)}
		}
	}

	// 4. External engine cleanup
	filesDeleted := false
	if isTorrentJob(j) {
		if engineID != "" {
			eng, ok := m.engines.Get(torrentEngineOf(j))
			if !ok || eng == nil {
				log.Printf("Delete: engine %s unavailable for torrent job %s (hash %s)", torrentEngineOf(j), id, engineID)
				return &AppError{
					Code:    ErrEngineError,
					Message: "torrent engine is unavailable",
				}
			}
			torrentEng, ok := eng.(ITorrentEngine)
			if !ok || torrentEng == nil {
				log.Printf("Delete: registered engine for %s does not implement ITorrentEngine for job %s", torrentEngineOf(j), id)
				return &AppError{
					Code:    ErrEngineError,
					Message: "registered engine does not implement torrent interface",
				}
			}
			own, foreign, err := m.torrentOwner(ctx, torrentEng, engineID, id)
			if err != nil {
				log.Printf("Delete: could not check who owns torrent %s: %v", engineID, err)
			} else if foreign {
				log.Printf("Delete: torrent %s belongs to another job than %s, left in its engine", engineID, id)
			} else {
				// The built-in engine knows which files it made. Any other one is never asked to delete files.
				_, keepsRecord := eng.(ITorrentPolicyReceiver)
				shared := slices.ContainsFunc(torrentFiles, func(f TorrentFileRecord) bool { return filesInUse[torrentPathKey(j.DestinationDir, f.Path)] })
				filesDeleted = opts.DeleteFiles && own && keepsRecord && !shared
				err = torrentEng.RemoveTorrent(ctx, engineID, filesDeleted)
			}
			if err != nil {
				errLower := strings.ToLower(err.Error())
				if !strings.Contains(errLower, "not found") && !strings.Contains(errLower, "torrent_not_found") {
					log.Printf("Delete: engine RemoveTorrent failed for job %s (hash %s): %v", id, engineID, err)
					return &AppError{
						Code:    ErrEngineError,
						Message: fmt.Sprintf("failed to remove torrent from engine: %v", err),
					}
				}
			}
		}
	}
	m.cleanupTerminalEngineState(j)

	// 5. Safe user file deletion (if opts.DeleteFiles == true)
	if opts.DeleteFiles {
		if isTorrentJob(j) && filesDeleted {
			log.Printf("Delete: the engine deleted the files of job %s", id)
		} else if isTorrentJob(j) {
			if len(torrentFiles) > 0 && j.DestinationDir != "" {
				for _, f := range torrentFiles {
					if !f.Selected || f.Path == "" {
						continue
					}
					fullPath := filepath.Join(j.DestinationDir, f.Path)
					if filesInUse[torrentPathKey(j.DestinationDir, f.Path)] || !madeByTorrent(j, fullPath, f.Size) {
						continue
					}
					if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
						log.Printf("Delete: failed to delete torrent file %q for job %s: %v", fullPath, id, err)
						return &AppError{
							Code:    ErrStorageError,
							Message: fmt.Sprintf("failed to delete file %q: %v", fullPath, err),
						}
					}
					// Walk upward and safely remove empty parent directories within destination
					parent := filepath.Dir(fullPath)
					for isPathInsideDir(parent, j.DestinationDir) {
						if err := os.Remove(parent); err != nil {
							break
						}
						parent = filepath.Dir(parent)
					}
				}
			}
			if j.FinalPath != "" && filepath.Clean(j.FinalPath) != filepath.Clean(j.DestinationDir) && isPathInsideDir(j.FinalPath, j.DestinationDir) &&
				!filesInUse[torrentPathKey(j.FinalPath, "")] && j.Status == StatusCompleted {
				_ = os.Remove(j.FinalPath)
			}
		} else if j.Type == TypeDownload || j.Engine == "aria2" {
			if directTargetFile != "" {
				if err := os.Remove(directTargetFile); err != nil && !os.IsNotExist(err) {
					log.Printf("Delete: failed to delete direct download final file %q for job %s: %v", directTargetFile, id, err)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("failed to delete file %q: %v", directTargetFile, err),
					}
				}
				aria2File := directTargetFile + ".aria2"
				if isPathInsideDir(aria2File, j.DestinationDir) {
					_ = os.Remove(aria2File)
				}
			}
		} else if j.Type == TypeMedia {
			if j.FinalPath != "" {
				if err := os.Remove(j.FinalPath); err != nil && !os.IsNotExist(err) {
					log.Printf("Delete: failed to delete media final file %q for job %s: %v", j.FinalPath, id, err)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("failed to delete file %q: %v", j.FinalPath, err),
					}
				}
			}
		}
	}

	// 6. Internal GoDownloader metadata cleanup (always executed regardless of opts.DeleteFiles)
	if j.WorkDir != "" {
		if m.storageService != nil {
			if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil && !os.IsNotExist(err) {
				log.Printf("Delete: failed to clean workdir %s for job %s: %v", j.WorkDir, id, err)
				return &AppError{
					Code:    ErrStorageError,
					Message: fmt.Sprintf("failed to clean workdir %s: %v", j.WorkDir, err),
				}
			}
		} else {
			fi, err := os.Stat(j.WorkDir)
			if err != nil {
				if !os.IsNotExist(err) {
					log.Printf("Delete: failed to stat workdir %s for job %s: %v", j.WorkDir, id, err)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("failed to stat workdir %s: %v", j.WorkDir, err),
					}
				}
			} else {
				if !fi.IsDir() {
					log.Printf("Delete: workdir %s is not a directory for job %s", j.WorkDir, id)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("workdir %s is not a directory", j.WorkDir),
					}
				}
				if err := storage.ValidateWorkDirMarker(j.WorkDir, j.ID); err != nil {
					log.Printf("Delete: refusing workdir cleanup for job %s: %v", id, err)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("refusing workdir cleanup for job %s: %v", id, err),
					}
				}
				if err := os.RemoveAll(j.WorkDir); err != nil && !os.IsNotExist(err) {
					log.Printf("Delete: failed to clean workdir %s for job %s: %v", j.WorkDir, id, err)
					return &AppError{
						Code:    ErrStorageError,
						Message: fmt.Sprintf("failed to clean workdir %s: %v", j.WorkDir, err),
					}
				}
			}
		}
	}
	if torrentRec != nil && torrentRec.TorrentFilePath != "" {
		if err := os.Remove(torrentRec.TorrentFilePath); err != nil && !os.IsNotExist(err) {
			log.Printf("Delete: failed to remove torrent file %s for job %s: %v", torrentRec.TorrentFilePath, id, err)
			return &AppError{
				Code:    ErrStorageError,
				Message: fmt.Sprintf("failed to remove torrent file %s: %v", torrentRec.TorrentFilePath, err),
			}
		}
	}

	// 7. Transactional Database Deletion
	if err := m.repo.DeleteJobCascade(ctx, j.ID); err != nil {
		log.Printf("Delete: DB cascade deletion failed for job %s: %v", id, err)
		return &AppError{
			Code:    ErrInternalError,
			Message: "The download could not be removed from the list. Delete it again.",
		}
	}

	// 8. Remove active in-memory tracking, publish EventJobDeleted and kick scheduler
	m.removeActive(j.ID)
	m.publish(EventJobDeleted, j)
	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return nil
}

// Retry retries a failed job with a fresh engine execution via the scheduler.
func (m *Manager) Retry(ctx context.Context, id string) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Status == StatusAnalyzing || m.isAnalysisWorkerActive(j.ID) {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "cannot retry a job that is currently analyzing"}
	}
	if j.Status == StatusAwaitingSelection {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "cannot retry a job awaiting format selection"}
	}

	if err := ValidateTransition(j.Status, StatusQueued); err != nil {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot retry a %s job", j.Status)}
	}

	// For media jobs, restart analysis
	if j.Type == TypeMedia {
		if eng, ok := m.engines.Get("ytdlp"); ok {
			if err := ytdlpMaintenanceError(eng); err != nil {
				return nil, err
			}
		}
		if j.WorkDir != "" {
			if _, err := os.Stat(j.WorkDir); err == nil {
				if validateErr := storage.ValidateWorkDirMarker(j.WorkDir, j.ID); validateErr != nil {
					log.Printf("Retry: unsafe workdir marker validation failed for job %s: %v", j.ID, validateErr)
					return nil, &AppError{Code: ErrStorageError, Message: fmt.Sprintf("cannot retry media job: workdir safety marker invalid or missing: %v", validateErr)}
				}
				if m.storageService != nil {
					if cleanupErr := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); cleanupErr != nil {
						log.Printf("Retry: cleanup workdir failed for job %s: %v", j.ID, cleanupErr)
						return nil, &AppError{Code: ErrStorageError, Message: fmt.Sprintf("cannot retry media job: cleanup workdir failed: %v", cleanupErr)}
					}
				}
			}
		}
		j, err = m.transitionJob(ctx, id, j.Status, func(j *Job) {
			j.Status = StatusAnalyzing
			j.Name = "Analyzing..."
			j.MediaInfo = nil
			resetForRetry(j)
		})
		if err != nil {
			log.Printf("Retry: failed to persist ANALYZING state for job %s: %v", id, err)
			return nil, asAppError(err, "failed to persist retry state")
		}

		go m.analyzeMedia(ctx, j.ID, j.Source)
		return j, nil
	}

	// For torrent jobs, restart metadata acquisition
	if j.Type == TypeTorrent {
		torrentFilePath := ""
		if m.torrentRepo != nil {
			rec, err := m.torrentRepo.GetTorrentJob(ctx, j.ID)
			if err != nil {
				return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to load torrent metadata: %v", err)}
			}
			if rec != nil {
				torrentFilePath = rec.TorrentFilePath
			}
		}

		if strings.HasPrefix(j.Source, "torrent://") || filepath.Ext(j.Source) == ".torrent" {
			if torrentFilePath == "" {
				return nil, &AppError{Code: ErrInvalidJobState, Message: "torrent metainfo record missing; retry not possible"}
			}
			if _, err := os.Stat(torrentFilePath); os.IsNotExist(err) {
				return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("torrent metainfo file no longer exists at %s; retry not possible", torrentFilePath)}
			}
		}

		choice := m.captureTorrentChoiceForRetry(ctx, j)
		j, err = m.transitionJob(ctx, id, j.Status, func(j *Job) {
			j.Status = StatusAnalyzing
			j.Name = "Fetching metadata..."
			j.TorrentInfo = nil
			j.EngineID = ""
			resetForRetry(j)
		})
		if err != nil {
			log.Printf("Retry: failed to persist ANALYZING state for torrent job %s: %v", id, err)
			return nil, asAppError(err, "failed to persist retry state")
		}

		if choice != nil {
			m.retryChoices.Store(j.ID, choice)
		} else {
			m.retryChoices.Delete(j.ID)
		}
		go m.acquireTorrentMetadata(j.ID, j.Source, torrentFilePath)
		return j, nil
	}

	// Standard download retry
	retryCount := 1
	if m.queueRepo != nil {
		if prevEntry, err := m.queueRepo.Get(ctx, j.ID); err == nil && prevEntry != nil && prevEntry.RetryCount > 0 {
			retryCount = prevEntry.RetryCount + 1
		}
	}
	if retryCount == 1 && m.execRepo != nil {
		if exec, err := m.execRepo.GetLatestExecution(ctx, j.ID); err == nil && exec != nil && exec.AttemptNumber > 0 {
			retryCount = exec.AttemptNumber
		}
	}

	if err := m.enqueueJobWithMetadata(ctx, j, QueueActionStart, retryCount, nil); err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to enqueue retry job: %v", err)}
	}

	j, err = m.transitionJob(ctx, id, j.Status, func(j *Job) {
		j.Status = StatusQueued
		resetForRetry(j)
	})
	if err != nil {
		m.dropUnusedQueueEntry(ctx, id, err)
		return nil, asAppError(err, "failed to persist retry state")
	}

	// Fallback for test doubles created without scheduler
	if m.scheduler == nil {
		eng, ok := m.engines.Get(j.Engine)
		if !ok {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("engine %q not available", j.Engine)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			m.publish(EventJobFailed, j)
			return j, nil
		}

		if prepErr := m.prepareNetworkDispatch(ctx, j, eng); prepErr != nil {
			return nil, prepErr
		}
		engineID, err := eng.Start(ctx, j, m.fallbackExecDir(ctx, j))
		if err != nil {
			j.Status = StatusFailed
			j.Error = fmt.Sprintf("Failed to start download: %v", err)
			j.UpdatedAt = time.Now()
			m.repo.Update(ctx, j)
			m.publish(EventJobFailed, j)
			return j, nil
		}

		j.EngineID = engineID
		if limitErr := m.applyJobLimits(ctx, j, eng, false); limitErr != nil {
			j.NetworkReconcilePending = true
		}
		j.Status = StatusDownloading
		j.UpdatedAt = time.Now()
		m.repo.Update(ctx, j)
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, j.ID)
		}
		m.addActive(j)
		m.publish(EventJobUpdated, j)
		return j, nil
	}

	m.scheduler.Kick()

	return j, nil
}

// dropUnusedQueueEntry removes the entry of a job that could not be queued. When another request changed the job
// meanwhile, the entry can be the one that request needs and stays.
func (m *Manager) dropUnusedQueueEntry(ctx context.Context, id string, cause error) {
	if m.queueRepo != nil && !errors.Is(cause, errJobChanged) && !errors.Is(cause, errJobBusy) {
		m.queueRepo.Delete(ctx, id)
	}
}

// resetForRetry prepares j for a new start. The part of a file that is already downloaded stays known: the engine continues
// after it, and until then the user must be asked before Cancel deletes it.
func resetForRetry(j *Job) {
	j.Error = ""
	if j.Type != TypeDownload && !(j.Type == TypeTorrent && j.Engine == string(EngineFamilyTorrent)) { // these two go on with what is there
		j.Progress = 0
		j.CompletedBytes = 0
	}
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = time.Now()
}

// ScheduleRetry enqueues a failed, paused, or queued job for retry with a future not_before time.
func (m *Manager) ScheduleRetry(ctx context.Context, id string, delay time.Duration) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Status != StatusFailed && j.Status != StatusPaused && j.Status != StatusQueued {
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot schedule retry for job in status %s", j.Status)}
	}

	retryCount := 1
	if m.queueRepo != nil {
		if prevEntry, err := m.queueRepo.Get(ctx, j.ID); err == nil && prevEntry != nil && prevEntry.RetryCount > 0 {
			retryCount = prevEntry.RetryCount + 1
		}
	}
	if retryCount == 1 && m.execRepo != nil {
		if exec, err := m.execRepo.GetLatestExecution(ctx, j.ID); err == nil && exec != nil && exec.AttemptNumber > 0 {
			retryCount = exec.AttemptNumber
		}
	}

	notBefore := time.Now().Add(delay)
	action := QueueActionStart
	if j.EngineID != "" {
		action = QueueActionResume
	}

	if err := m.enqueueJobWithMetadata(ctx, j, action, retryCount, &notBefore); err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to enqueue delayed retry: %v", err)}
	}

	j, err = m.transitionJob(ctx, id, j.Status, func(j *Job) {
		j.Error = ""
		j.Status = StatusQueued
		j.UpdatedAt = time.Now()
	})
	if err != nil {
		return nil, asAppError(err, "failed to save the queued state")
	}

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

// Get retrieves a job by ID.
func (m *Manager) Get(ctx context.Context, id string) (*Job, error) {
	j, err := m.repo.GetByID(ctx, id)
	if err != nil || j == nil {
		return j, err
	}
	m.hydrateJob(ctx, j)
	return j, nil
}

// List retrieves all jobs.
func (m *Manager) List(ctx context.Context) ([]Job, error) {
	jobs, err := m.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		m.hydrateJob(ctx, &jobs[i])
	}
	return jobs, nil
}

// SyncSnapshot provides an authoritative snapshot of server jobs and queue state
// along with the monotonic cursor watermark.
type SyncSnapshot struct {
	Cursor    int64          `json:"cursor"`
	Jobs      []Job          `json:"jobs"`
	Queue     *QueueSnapshot `json:"queue"`
	Timestamp time.Time      `json:"timestamp"`
}

// GetSyncSnapshot retrieves an authoritative snapshot of all jobs and queue state
// along with the monotonic cursor watermark, using conservative lower-bound optimistic reading.
func (m *Manager) GetSyncSnapshot(ctx context.Context) (*SyncSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var finalCursor int64
	var jobs []Job
	var queue *QueueSnapshot
	var err error

	for attempt := 0; attempt < 3; attempt++ {
		c1 := m.GetCurrentCursor(ctx)
		jobs, err = m.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("snapshot list jobs: %w", err)
		}
		queue, err = m.GetQueueSnapshot(ctx)
		if err != nil {
			return nil, fmt.Errorf("snapshot get queue: %w", err)
		}
		c2 := m.GetCurrentCursor(ctx)

		if c1 == c2 {
			finalCursor = c1
			break
		}
		// If cursor changed during read, c1 is the conservative lower-bound watermark
		finalCursor = c1
	}

	if jobs == nil {
		jobs = []Job{}
	}

	return &SyncSnapshot{
		Cursor:    finalCursor,
		Jobs:      jobs,
		Queue:     queue,
		Timestamp: time.Now().UTC(),
	}, nil
}

func (m *Manager) hydrateTorrentState(ctx context.Context, j *Job) error {
	if j == nil || j.Type != TypeTorrent || m.torrentRepo == nil {
		return nil
	}
	rec, err := m.torrentRepo.GetTorrentJob(ctx, j.ID)
	if err != nil {
		return fmt.Errorf("failed to fetch torrent record for job %s: %w", j.ID, err)
	}
	if rec == nil {
		return fmt.Errorf("required torrent record missing for job %s", j.ID)
	}
	clonedRec := cloneTorrentRecord(rec)
	synchronizeJobSeedingState(j, clonedRec)
	j.CustomTrackers = append([]string(nil), clonedRec.CustomTrackers...)
	if j.TorrentInfo == nil && (clonedRec.Name != "" || clonedRec.TotalSize > 0) {
		j.TorrentInfo = &TorrentInfo{
			Name:      clonedRec.Name,
			InfoHash:  clonedRec.InfoHash,
			TotalSize: clonedRec.TotalSize,
		}
	}
	return nil
}

func (m *Manager) hydrateJob(ctx context.Context, j *Job) {
	if j == nil {
		return
	}
	if j.DestinationDir == "" {
		effDir := m.GetEffectiveDefaultDownloadDir(ctx)
		j.DestinationDir = effDir
		_, _ = m.mutateJob(ctx, j.ID, 0, func(stored *Job) (bool, error) {
			missing := stored.DestinationDir == ""
			stored.DestinationDir = effDir
			return missing, nil
		})
	}
	_ = m.hydrateTorrentState(ctx, j)
}

// GetActiveJobs returns a snapshot of all active jobs.
func (m *Manager) GetActiveJobs() map[string]*Job {
	m.mu.RLock()
	defer m.mu.RUnlock()

	snapshot := make(map[string]*Job, len(m.activeJobs))
	for k, v := range m.activeJobs {
		jobCopy := cloneJobSeedingState(v)
		snapshot[k] = &jobCopy
	}
	return snapshot
}

// GetEngine returns the engine for a given name.
func (m *Manager) GetEngine(name string) (IEngine, bool) {
	return m.engines.Get(name)
}

// UpdateJobFromEngine updates a job with engine status and persists/publishes.
func (m *Manager) UpdateJobFromEngine(ctx context.Context, j *Job, status *EngineStatus, persistNow bool) {
	if j == nil || status == nil {
		return
	}
	stateLock := m.jobStateLock(j.ID)
	stateLock.Lock()
	defer stateLock.Unlock()
	m.applyEngineStatus(ctx, j, status, persistNow, nil)
}

// saveFinished applies a status that completes j and moves its file to its folder. Files for the same folder take turns.
// While j waits for its turn, its state lock is free and it can still be cancelled. During the move the lock is held, as
// for every other observation.
func (m *Manager) saveFinished(ctx context.Context, stop <-chan struct{}, j *Job, status *EngineStatus) {
	m.forgetEarlierFile(ctx, j, status)
	turn := &savingTurn{rec: m.noteFinished(ctx, j, status)}
	if j.FinalPath == "" {
		m.announceSaving(j, status.OutputPath)
	}
	turn.unlockFolder = storage.LockFolder(j.DestinationDir)
	defer turn.unlockFolder()
	stateLock := m.jobStateLock(j.ID)
	stateLock.Lock()
	defer stateLock.Unlock()
	select {
	case <-stop:
		return
	default:
	}
	defer m.closeUnused(ctx, turn.rec)
	if current, err := m.repo.GetByID(ctx, j.ID); err != nil || current == nil || !engineObservable(current.Status) {
		log.Printf("saveFinished: job %s has ended before its file was saved (%v)", j.ID, err)
		return
	}
	m.applyEngineStatus(ctx, j, status, true, turn)
}

// applyEngineStatus is UpdateJobFromEngine for a caller that holds the job's state lock. turn is not nil when the caller has
// reserved the job's folder.
func (m *Manager) applyEngineStatus(ctx context.Context, j *Job, status *EngineStatus, persistNow bool, turn *savingTurn) {
	// j is a snapshot taken by the monitor; observed is the lifecycle state that snapshot saw. Every write below is
	// conditional on the persisted state (see persistObservedState), and the whole observation is applied under the
	// job's state lock so it cannot interleave with a cancellation's commit, active-set removal and announcement.
	m.refreshFromActive(j)
	observed := j.Status
	persist := func() bool {
		won, err := m.persistObservedState(ctx, j, observed)
		if err != nil {
			log.Printf("UpdateJobFromEngine: failed to persist %s for job %s: %v", j.Status, j.ID, err)
			return false
		}
		if !won {
			log.Printf("UpdateJobFromEngine: job %s left %s concurrently; stale %s observation dropped", j.ID, observed, j.Status)
		}
		return won
	}
	if j.Type == TypeTorrent && j.Status != StatusAwaitingSelection {
		if j.TorrentInfo != nil && j.TorrentInfo.TotalSize > 0 && status.TotalBytes == j.TorrentInfo.TotalSize && j.TotalBytes > 0 && j.TotalBytes != j.TorrentInfo.TotalSize {
			// Retain authoritative selected TotalBytes instead of reverting to full torrent size
		} else if status.TotalBytes > 0 {
			j.TotalBytes = status.TotalBytes
		}
	} else {
		j.TotalBytes = status.TotalBytes
	}
	j.CompletedBytes = status.CompletedBytes
	j.SpeedBytesPerSecond = status.SpeedBytesPerSecond
	j.ETASeconds = status.ETASeconds
	j.Progress = status.Progress
	if j.Type == TypeDownload && status.OutputPath != "" && !isStagedDirect(j) {
		j.FinalPath = status.OutputPath
		j.Name = filepath.Base(status.OutputPath)
	} else if status.FileName != "" {
		j.Name = status.FileName
	}

	updateTorrentRuntimeStats(j, status)

	// The built-in engine says why an active download is not progressing (for example while the network is gone). The
	// reason comes and goes with the engine's state, so a change is stored at once; a failure replaces it below.
	if j.Engine == string(EngineFamilyNativeHTTP) && j.Error != status.Notice {
		j.Error = status.Notice
		persistNow = true
	}

	prevStatus := j.Status

	switch status.Status {
	case StatusCompleted:
		// For torrent jobs, handle seeding or removal
		if j.Type == TypeTorrent {
			if m.enterSeeding(ctx, j, status) {
				return
			}
			if prevStatus != StatusSeeding {
				if !persist() {
					return
				}
				if gov := m.GetResourceGovernor(); gov != nil {
					gov.Release(j.ID)
				}
				m.replaceActiveIfPresent(j)
				m.publish(EventJobUpdated, j)
				if m.scheduler != nil {
					m.scheduler.Kick()
				}
			}
			m.continueSeeding(ctx, j)
			return
		}
		m.forgetEarlierFile(ctx, j, status)
		// The file was saved before, but that could not be stored. The engine still names the place it was moved from.
		if j.FinalPath != "" && j.WorkDir != "" && (j.Type == TypeMedia || isStagedDirect(j)) {
			var size int64
			if fi, statErr := os.Stat(j.FinalPath); statErr == nil {
				size = fi.Size()
			}
			m.commitPublished(ctx, j, m.recordOfSavedFile(ctx, j), size, observed)
			return
		}
		// Handle media finalization before marking StatusCompleted
		if j.Type == TypeMedia && j.WorkDir != "" && j.FinalPath == "" {
			srcFile := status.OutputPath
			if srcFile == "" {
				log.Printf("UpdateJobFromEngine: media completed but engine output path was not provided for job %s", j.ID)
				j.Status = StatusFailed
				j.Error = "media completed but engine output path was not provided"
				j.UpdatedAt = time.Now()
				if !persist() {
					return
				}
				m.removeActive(j.ID)
				m.publish(EventJobFailed, j)
				m.cleanupTerminalEngineState(j)
				if m.scheduler != nil {
					m.scheduler.Kick()
				}
				return
			}

			// Validate containment inside WorkDir and regular file status
			cleanWorkDir := filepath.Clean(j.WorkDir)
			cleanSrc := filepath.Clean(srcFile)
			rel, relErr := filepath.Rel(cleanWorkDir, cleanSrc)
			if relErr != nil || strings.HasPrefix(rel, "..") {
				log.Printf("UpdateJobFromEngine: media output path %s is outside workdir %s for job %s", srcFile, j.WorkDir, j.ID)
				j.Status = StatusFailed
				j.Error = fmt.Sprintf("media output path %s is outside work directory", srcFile)
				j.UpdatedAt = time.Now()
				if !persist() {
					return
				}
				m.removeActive(j.ID)
				m.publish(EventJobFailed, j)
				m.cleanupTerminalEngineState(j)
				if m.scheduler != nil {
					m.scheduler.Kick()
				}
				return
			}

			fi, statErr := os.Stat(srcFile)
			if statErr != nil || fi.IsDir() {
				log.Printf("UpdateJobFromEngine: media output path %s is invalid or non-regular for job %s: %v", srcFile, j.ID, statErr)
				j.Status = StatusFailed
				j.Error = fmt.Sprintf("media output path %s does not exist or is a directory", srcFile)
				j.UpdatedAt = time.Now()
				if !persist() {
					return
				}
				m.removeActive(j.ID)
				m.publish(EventJobFailed, j)
				m.cleanupTerminalEngineState(j)
				if m.scheduler != nil {
					m.scheduler.Kick()
				}
				return
			}
			m.publishArtifact(ctx, j, srcFile, fi.Size(), turn)
			return
		}

		// D-6: a staged direct download completed in its Job-owned work directory. Only that exact file is
		// published to the destination, through the journaled finalization path (collision policy, recovery).
		if isStagedDirect(j) && j.FinalPath == "" {
			size, stagedErr := stagedOutputFile(j.WorkDir, status.OutputPath)
			if stagedErr != nil {
				log.Printf("UpdateJobFromEngine: staged direct download of job %s cannot be finalized: %v", j.ID, stagedErr)
				j.Status = StatusFailed
				j.Error = fmt.Sprintf("download completed but its file cannot be finalized: %v", stagedErr)
				j.UpdatedAt = time.Now()
				if !persist() {
					return
				}
				m.removeActive(j.ID)
				m.publish(EventJobFailed, j)
				m.cleanupTerminalEngineState(j)
				if m.scheduler != nil {
					m.scheduler.Kick()
				}
				return
			}
			m.publishArtifact(ctx, j, status.OutputPath, size, turn)
			return
		}

		if j.Type == TypeDownload {
			if status.OutputPath != "" {
				j.FinalPath = status.OutputPath
			} else if status.FileName != "" && j.FinalPath == "" {
				j.FinalPath = filepath.Join(j.DestinationDir, status.FileName)
			}
		} else if j.Type == TypeTorrent {
			j.FinalPath = j.DestinationDir
		}

		// Normal completion
		j.Status = StatusCompleted
		j.Progress = 100
		if (j.TotalBytes <= 0 || j.CompletedBytes <= 0) && j.FinalPath != "" {
			if fi, statErr := os.Stat(j.FinalPath); statErr == nil && fi.Size() > 0 {
				j.TotalBytes = fi.Size()
				j.CompletedBytes = fi.Size()
			}
		}
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if !persist() {
			return
		}
		m.removeActive(j.ID)
		m.publish(EventJobCompleted, j)
		m.cleanupTerminalEngineState(j)

		if j.Type == TypeMedia && m.storageService != nil && j.WorkDir != "" {
			if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
				log.Printf("UpdateJobFromEngine: cleanup workdir error for completed job %s: %v", j.ID, err)
			}
		}
		if m.scheduler != nil {
			m.scheduler.Kick()
		}
		return

	case StatusFailed:
		j.Status = StatusFailed
		j.Error = status.Error
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if !persist() {
			return
		}
		m.removeActive(j.ID)
		m.publish(EventJobFailed, j)
		m.cleanupTerminalEngineState(j)

		if j.Type == TypeMedia && m.storageService != nil && j.WorkDir != "" {
			if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
				log.Printf("UpdateJobFromEngine: cleanup workdir error for failed job %s: %v", j.ID, err)
			}
		}
		if m.scheduler != nil {
			m.scheduler.Kick()
		}
		return

	case StatusCancelled:
		j.Status = StatusCancelled
		j.SpeedBytesPerSecond = 0
		j.ETASeconds = 0
		j.UpdatedAt = time.Now()
		if !persist() {
			return
		}
		m.removeActive(j.ID)
		log.Printf("job %s reported cancelled by engine %s (type %s)", j.ID, j.Engine, j.Type)
		m.publish(EventJobCancelled, j)
		m.cleanupTerminalEngineState(j)

		if j.Type == TypeMedia && m.storageService != nil && j.WorkDir != "" {
			if err := m.storageService.CleanupWorkDir(ctx, j.ID, j.WorkDir); err != nil {
				log.Printf("UpdateJobFromEngine: cleanup workdir error for cancelled job %s: %v", j.ID, err)
			}
		}
		// Cancelled is terminal: the staged partial can never be resumed and is the Job's own, so it is removed.
		// (A FAILED staged download keeps its work directory: Retry resumes from it.)
		m.cleanupStagedDirectWorkDir(ctx, j)
		if m.scheduler != nil {
			m.scheduler.Kick()
		}
		return

	case StatusPaused:
		if prevStatus != StatusPaused {
			j.Status = StatusPaused
			if status.Error != "" { // it could not go on
				j.Error = status.Error
			}
			j.SpeedBytesPerSecond = 0
			j.ETASeconds = 0
			j.UpdatedAt = time.Now()
			if !persist() {
				return
			}
			m.removeActive(j.ID)
			m.publish(EventJobUpdated, j)
			if m.scheduler != nil {
				m.scheduler.Kick()
			}
		}
		return

	case StatusProcessing:
		if prevStatus != StatusProcessing {
			j.Status = StatusProcessing
			j.SpeedBytesPerSecond = 0
			j.ETASeconds = 0
			j.UpdatedAt = time.Now()
			if !persist() {
				return
			}
			m.replaceActiveIfPresent(j)
			m.publish(EventJobUpdated, j)
			if m.scheduler != nil {
				m.scheduler.Kick()
			}
		}
		return

	case StatusSeeding:
		if m.enterSeeding(ctx, j, status) {
			return
		}

		if prevStatus != StatusSeeding {
			if !persist() {
				return
			}
			if gov := m.GetResourceGovernor(); gov != nil {
				gov.Release(j.ID)
			}
			m.replaceActiveIfPresent(j)
			m.publish(EventJobUpdated, j)
			if m.scheduler != nil {
				m.scheduler.Kick()
			}
		} else {
			if persistNow {
				if persist() && m.replaceActiveIfPresent(j) {
					m.publish(EventJobUpdated, j)
				}
			} else if m.replaceActiveIfPresent(j) {
				m.publishProgress(j)
			}
		}
		return
	}

	// Still downloading — update in-memory and optionally persist
	j.Status = StatusDownloading
	j.UpdatedAt = time.Now()

	// A progress observation refreshes only a job that is still active and never re-inserts one; a persisted tick
	// additionally requires the row to still be in an engine-observable state.
	if persistNow {
		if persist() && m.replaceActiveIfPresent(j) {
			m.publish(EventJobUpdated, j)
		}
	} else if m.replaceActiveIfPresent(j) {
		m.publishProgress(j)
	}
}

// --- V0.5 Queue & Settings APIs ---

// GetQueueSnapshot returns the snapshot of all queued/paused jobs and runtime capacity stats.
func (m *Manager) GetQueueSnapshot(ctx context.Context) (*QueueSnapshot, error) {
	effectiveMax := 3
	if m.settings != nil {
		effectiveMax = m.settings.EffectiveMaxConcurrentDownloads(ctx)
	}

	runningCount, err := m.repo.CountDownloading(ctx)
	if err != nil {
		return nil, fmt.Errorf("count downloading: %w", err)
	}

	var queuedItems []QueuedJob
	if m.queueRepo != nil {
		var err error
		queuedItems, err = m.queueRepo.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("list queue: %w", err)
		}
	}

	jobs, err := m.jobsOfQueue(ctx, queuedItems)
	if err != nil {
		return nil, err
	}
	queuedCount := 0
	pausedCount := 0
	held := false
	items := make([]QueuedJob, 0, len(queuedItems))

	for _, item := range queuedItems {
		j, ok := jobs[item.JobID]
		if !ok {
			continue
		}
		item.Job = j
		if j.Status == StatusQueued {
			queuedCount++
			item.WaitingReason = "waiting_for_slot"
			if m.scheduler != nil && m.heldByHours(&item, m.scheduler.now()) {
				item.WaitingReason = "waiting_for_hours"
				held = true
			} else if m.scheduler != nil && m.scheduler.EngineHoldReason(j.Engine) != "" {
				// OBS-1: the job's engine is in an outage hold; it is retried automatically.
				item.WaitingReason = "waiting_for_engine"
			}
			items = append(items, item)
		} else if j.Status == StatusPaused {
			pausedCount++
			item.WaitingReason = "paused_by_user"
			items = append(items, item)
		}
	}

	snapshot := &QueueSnapshot{
		MaxConcurrentDownloads: effectiveMax,
		RunningDownloads:       runningCount,
		QueuedDownloads:        queuedCount,
		PausedDownloads:        pausedCount,
		Items:                  items,
	}
	if held {
		if next := m.settings.DownloadHours(ctx).Next(m.scheduler.now()); !next.IsZero() {
			snapshot.HoursBeginAt = &next
		}
	}
	return snapshot, nil
}

// jobsOfQueue reads the jobs of all queue entries, in one go when the repository can.
func (m *Manager) jobsOfQueue(ctx context.Context, entries []QueuedJob) (map[string]Job, error) {
	jobs := make(map[string]Job, len(entries))
	if repo, ok := m.repo.(interface {
		GetByIDs(ctx context.Context, ids []string) ([]Job, error)
	}); ok {
		ids := make([]string, len(entries))
		for i := range entries {
			ids[i] = entries[i].JobID
		}
		found, err := repo.GetByIDs(ctx, ids)
		if err != nil {
			return nil, fmt.Errorf("read the queued jobs: %w", err)
		}
		for _, j := range found {
			jobs[j.ID] = j
		}
		return jobs, nil
	}
	for _, entry := range entries {
		if j, err := m.repo.GetByID(ctx, entry.JobID); err == nil && j != nil {
			jobs[entry.JobID] = *j
		}
	}
	return jobs, nil
}

// ReorderQueue updates position ordering for all jobs within a priority lane.
func (m *Manager) ReorderQueue(ctx context.Context, priority JobPriority, jobIDs []string) error {
	if !ValidJobPriority(priority) {
		return &AppError{Code: ErrInvalidPriority, Message: fmt.Sprintf("invalid priority: %s", priority)}
	}

	if m.queueRepo == nil {
		return nil
	}

	// Fetch all current queue items in this priority lane for full-lane validation
	allQueueItems, err := m.queueRepo.List(ctx)
	if err != nil {
		return fmt.Errorf("list queue for reorder validation: %w", err)
	}

	var expectedLaneIDs []string
	expectedSet := make(map[string]bool)
	for _, item := range allQueueItems {
		j, err := m.repo.GetByID(ctx, item.JobID)
		if err == nil && j != nil && j.Priority == priority && (j.Status == StatusQueued || j.Status == StatusPaused) {
			expectedLaneIDs = append(expectedLaneIDs, item.JobID)
			expectedSet[item.JobID] = true
		}
	}

	if len(jobIDs) != len(expectedLaneIDs) {
		return &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("reorder list length (%d) must match total jobs in priority lane (%d)", len(jobIDs), len(expectedLaneIDs))}
	}

	seen := make(map[string]bool)
	for _, id := range jobIDs {
		if seen[id] {
			return &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("duplicate job ID in reorder list: %s", id)}
		}
		seen[id] = true

		if !expectedSet[id] {
			return &AppError{Code: ErrInvalidRequest, Message: fmt.Sprintf("job %s does not belong to priority lane %s", id, priority)}
		}
	}

	if err := m.queueRepo.Reorder(ctx, priority, jobIDs); err != nil {
		return fmt.Errorf("reorder queue lane %s: %w", priority, err)
	}

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	if len(jobIDs) > 0 {
		if j, err := m.repo.GetByID(ctx, jobIDs[0]); err == nil && j != nil {
			m.publish(EventJobUpdated, j)
		} else {
			m.AdvanceEventCursor(ctx)
		}
	} else {
		m.AdvanceEventCursor(ctx)
	}
	return nil
}

// SetJobPriority changes a job's priority and moves its queue entry to the end of the new lane atomically.
func (m *Manager) SetJobPriority(ctx context.Context, id string, p JobPriority) (*Job, error) {
	if !ValidJobPriority(p) {
		return nil, &AppError{Code: ErrInvalidPriority, Message: fmt.Sprintf("invalid job priority: %s", p)}
	}

	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	if j.Priority == p {
		return j, nil
	}
	stateLock, err := m.lockJobState(ctx, id, userActionWait)
	if err != nil {
		return nil, err
	}
	defer stateLock.Unlock()

	// Read queue entry position if present
	var entry *QueueEntry
	if m.queueRepo != nil {
		var getErr error
		entry, getErr = m.queueRepo.Get(ctx, id)
		if getErr != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to read queue state: %v", getErr)}
		}
	}

	if entry != nil {
		// Job has a queue entry - calculate next position in target lane and update atomically
		nextPos, posErr := m.queueRepo.NextPosition(ctx, p)
		if posErr != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to calculate next position: %v", posErr)}
		}
		if err := m.repo.UpdateJobPriorityAndQueuePosition(ctx, id, p, nextPos); err != nil {
			return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("atomic priority update failed: %v", err)}
		}
		if j, err = m.getJobOrError(ctx, id); err != nil {
			return nil, err
		}
		m.copyUserSettingsToActive(j)
	} else {
		// Job without queue entry (running or terminal)
		j, err = m.mutateJobLocked(ctx, id, func(j *Job) (bool, error) {
			j.Priority = p
			j.UpdatedAt = time.Now()
			return true, nil
		})
		if err != nil {
			return nil, asAppError(err, "failed to save the priority")
		}
	}

	m.publish(EventJobUpdated, j)
	if m.scheduler != nil {
		m.scheduler.Kick()
	}
	return j, nil
}

// RunNow promotes a queued or paused download to immediate dispatch precedence.
// It sets position = 0, clears any retry delay (not_before = nil), updates paused jobs to queued,
// sequences StateSync event emissions, and kicks the scheduler.
// It returns an error if the job is already active or in a terminal state.
func (m *Manager) RunNow(ctx context.Context, id string) (*Job, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}

	switch j.Status {
	case StatusQueued:
		// Valid state
	case StatusPaused:
		// Valid state, will transition to queued
	case StatusDownloading, StatusProcessing, StatusSeeding:
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("job %s is already active (status=%s)", id, j.Status)}
	case StatusCompleted, StatusCancelled:
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot run %s job", j.Status)}
	case StatusFailed:
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot run failed job %s; use retry", id)}
	default:
		return nil, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot run job %s in status %s", id, j.Status)}
	}

	if m.queueRepo == nil {
		return j, nil
	}
	m.ignoreHours(ctx, id)

	entry, err := m.queueRepo.Get(ctx, id)
	if err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to get queue entry: %v", err)}
	}

	now := time.Now()
	if entry == nil {
		action := QueueActionStart
		if j.Status == StatusPaused && j.EngineID != "" {
			action = QueueActionResume
		}
		entry = &QueueEntry{
			JobID:      id,
			Position:   RunNowPositionSentinel,
			Action:     action,
			EnqueuedAt: now,
			UpdatedAt:  now,
		}
	} else {
		if j.Status == StatusPaused && j.EngineID != "" {
			entry.Action = QueueActionResume
		}
		entry.Position = RunNowPositionSentinel
		entry.NotBefore = nil
		entry.UpdatedAt = now
	}

	if err := m.queueRepo.Enqueue(ctx, entry); err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: fmt.Sprintf("failed to update queue entry: %v", err)}
	}

	if j.Status == StatusPaused {
		j, err = m.transitionJob(ctx, id, StatusPaused, func(j *Job) {
			j.Status = StatusQueued
			j.Error = "" // a queued job shows job.error as its waiting reason (OBS-1); drop a stale pause-time error
			j.UpdatedAt = now
		})
		if err != nil {
			return nil, asAppError(err, "failed to update job status")
		}
	} else {
		m.publish(EventJobUpdated, j)
	}

	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	return j, nil
}

// BulkAction performs an operation (pause, resume, cancel, retry, run_now, delete) best-effort on up to 100 job IDs.
// "delete" removes finished, failed and cancelled downloads from the list; their files stay.
func (m *Manager) BulkAction(ctx context.Context, req BulkActionRequest) (*BulkActionResponse, error) {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action != "pause" && action != "resume" && action != "cancel" && action != "retry" && action != "run_now" && action != "run-now" && action != "delete" {
		return nil, &AppError{Code: ErrUnsupportedAction, Message: fmt.Sprintf("unsupported bulk action: %s", req.Action)}
	}
	if len(req.JobIDs) == 0 {
		return nil, &AppError{Code: ErrInvalidRequest, Message: "jobIds cannot be empty"}
	}
	if len(req.JobIDs) > 100 {
		return nil, &AppError{Code: ErrBatchLimitExceeded, Message: "bulk operation cannot exceed 100 job IDs"}
	}

	seen := make(map[string]bool)
	uniqueIDs := make([]string, 0, len(req.JobIDs))
	for _, id := range req.JobIDs {
		if !seen[id] && id != "" {
			seen[id] = true
			uniqueIDs = append(uniqueIDs, id)
		}
	}

	resp := &BulkActionResponse{
		Action:  action,
		Results: make([]BulkItemResult, 0, len(uniqueIDs)),
	}

	for _, id := range uniqueIDs {
		var updatedJ *Job
		var err error

		switch action {
		case "pause":
			updatedJ, err = m.Pause(ctx, id)
		case "resume":
			updatedJ, err = m.Resume(ctx, id)
		case "cancel":
			updatedJ, err = m.Cancel(ctx, id)
		case "retry":
			updatedJ, err = m.Retry(ctx, id)
		case "run_now", "run-now":
			updatedJ, err = m.RunNow(ctx, id)
		case "delete":
			err = m.removeFromList(ctx, id)
		}

		if err != nil {
			resp.Failed++
			appErr, ok := err.(*AppError)
			if !ok {
				appErr = &AppError{Code: ErrInternalError, Message: err.Error()}
			}
			resp.Results = append(resp.Results, BulkItemResult{
				JobID:   id,
				Success: false,
				Error:   appErr,
			})
		} else {
			resp.Succeeded++
			resp.Results = append(resp.Results, BulkItemResult{
				JobID:   id,
				Success: true,
				Job:     updatedJ,
			})
		}
	}

	return resp, nil
}

func (m *Manager) removeFromList(ctx context.Context, id string) error {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return err
	}
	if !isTerminalStatus(j.Status) {
		return &AppError{Code: ErrInvalidJobState, Message: "Only finished, failed or cancelled downloads can be removed."}
	}
	return m.Delete(ctx, id, DeleteJobOptions{})
}

// GetScheduler returns the wired Scheduler instance.
func (m *Manager) GetScheduler() *Scheduler {
	return m.scheduler
}

// GetEngineRegistry returns the wired engine registry.
func (m *Manager) GetEngineRegistry() IEngineRegistry {
	return m.engines
}

func (m *Manager) calculatePersistedSelectedTorrentBytes(ctx context.Context, jobID string) (int64, error) {
	if m.torrentRepo == nil {
		return 0, fmt.Errorf("torrent repository not available")
	}
	files, err := m.torrentRepo.GetTorrentFiles(ctx, jobID)
	if err != nil {
		return 0, fmt.Errorf("failed to get torrent files for job %s: %w", jobID, err)
	}
	if len(files) == 0 {
		return 0, fmt.Errorf("no torrent file records found for job %s", jobID)
	}
	var selectedBytes int64
	hasSelected := false
	for _, f := range files {
		isSkipPriority := (f.Priority == string(PrioritySkip) || f.Priority == "skip")
		if !f.Selected && !isSkipPriority {
			return 0, fmt.Errorf("inconsistent selection record for job %s file index %d: Selected=false but Priority=%s", jobID, f.FileIndex, f.Priority)
		}
		if f.Selected && isSkipPriority {
			return 0, fmt.Errorf("inconsistent selection record for job %s file index %d: Selected=true but Priority=skip", jobID, f.FileIndex)
		}
		if f.Selected && !isSkipPriority {
			selectedBytes += f.Size
			hasSelected = true
		}
	}
	if !hasSelected {
		return 0, fmt.Errorf("no files selected in torrent selection record for job %s", jobID)
	}
	if selectedBytes <= 0 {
		return 0, fmt.Errorf("invalid total selected bytes %d for job %s", selectedBytes, jobID)
	}
	return selectedBytes, nil
}

func (m *Manager) persistDispatchFailure(ctx context.Context, j *Job, qj *QueuedJob, targetStatus JobStatus, dispatchErr error) error {
	// 1. Explicitly stop/pause external torrent engine to ensure no background downloading continues
	reconcileNeeded := false
	if j.EngineID != "" {
		if eng, ok := m.engines.Get(j.Engine); ok {
			if pauseErr := pauseOrCancel(ctx, eng, j); pauseErr != nil {
				log.Printf("persistDispatchFailure: Pause returned error for job %s: %v", j.ID, pauseErr)
				reconcileNeeded = true
			}
			if torrentEng, ok := eng.(ITorrentEngine); ok {
				if stopErr := torrentEng.StopDownload(ctx, j.EngineID); stopErr != nil {
					log.Printf("persistDispatchFailure: StopDownload returned error for job %s: %v", j.ID, stopErr)
					reconcileNeeded = true
				}
				rawState, rawErr := torrentEng.GetRawState(ctx, j.EngineID)
				if rawErr != nil {
					log.Printf("persistDispatchFailure: GetRawState returned error for job %s: %v", j.ID, rawErr)
					reconcileNeeded = true
				} else if rawState == "" {
					log.Printf("persistDispatchFailure: GetRawState returned empty string for job %s", j.ID)
					reconcileNeeded = true
				} else {
					switch rawState {
					case "stoppedDL", "pausedDL", "stoppedUP", "pausedUP", "paused", "stopped":
						// Confirmed stopped/paused raw state
					default:
						log.Printf("persistDispatchFailure: torrent %s raw state %q after stop attempt", j.EngineID, rawState)
						reconcileNeeded = true
					}
				}
			}
		}
	}
	if reconcileNeeded {
		j.NetworkReconcilePending = true
	}

	// Conditional on the state the dispatch observed: a cancellation that committed meanwhile is not overwritten.
	expected := j.Status
	j.Status = targetStatus
	j.Error = shownError(dispatchErr)
	j.SpeedBytesPerSecond = 0
	j.ETASeconds = 0
	j.UpdatedAt = time.Now()

	won, err := m.saveIfStatus(ctx, j, expected)
	if err == nil && !won {
		log.Printf("persistDispatchFailure: job %s changed state during dispatch; %s not persisted", j.ID, targetStatus)
		return &DispatchHandledError{Err: dispatchErr}
	}
	if err != nil {
		log.Printf("persistDispatchFailure: failed to persist %s for job %s: %v", targetStatus, j.ID, err)
		return &DispatchPersistenceError{
			JobID:        j.ID,
			Action:       qj.Action,
			Kind:         DispatchFailureStatePersistence,
			TargetStatus: targetStatus,
			TargetError:  j.Error,
			Err:          err,
		}
	}

	if qj.Action == QueueActionStart {
		if m.queueRepo != nil {
			if delErr := m.queueRepo.Delete(ctx, j.ID); delErr != nil {
				log.Printf("persistDispatchFailure: delete queue entry for %s failed: %v", j.ID, delErr)
			}
		}
		m.publish(EventJobFailed, j)
	} else {
		// QueueActionResume: retain QueueActionResume row, publish update
		m.publish(EventJobUpdated, j)
	}

	return &DispatchHandledError{Err: dispatchErr}
}

// pauseOrCancel stops the work of eng for j, also when it cannot be paused.
func pauseOrCancel(ctx context.Context, eng IEngine, j *Job) error {
	err := eng.Pause(ctx, j)
	var refused *AppError
	if errors.As(err, &refused) && refused.Code == ErrInvalidJobState {
		return eng.Cancel(ctx, j)
	}
	return err
}

// abandonLostDispatch stops the engine work a dispatch started after another transition won the job. A cancelled
// or deleted job is cancelled in the engine; a job moved to another live state (e.g. PAUSED) is paused, keeping its
// partial data. Failures are logged and flagged for network reconciliation; they never resurrect the job.
func (m *Manager) abandonLostDispatch(ctx context.Context, started *Job, eng IEngine) {
	latest, _ := m.repo.GetByID(ctx, started.ID)
	if started.EngineID != "" {
		var stopErr error
		if latest == nil || latest.Status == StatusCancelled || latest.Status == StatusFailed {
			stopErr = eng.Cancel(ctx, started)
		} else {
			stopErr = pauseOrCancel(ctx, eng, started)
		}
		if stopErr != nil {
			log.Printf("dispatchQueuedJob: stopping engine for job %s after lost transition failed: %v", started.ID, stopErr)
		}
	}
	if latest != nil && latest.Status == StatusCancelled && latest.Type == TypeMedia && m.storageService != nil && latest.WorkDir != "" {
		// The cancel cleaned the work directory before the engine started writing into it.
		if err := m.storageService.CleanupWorkDir(ctx, latest.ID, latest.WorkDir); err != nil {
			log.Printf("dispatchQueuedJob: cleanup workdir after lost transition for job %s: %v", latest.ID, err)
		}
	}
	if latest != nil && latest.Status == StatusCancelled {
		m.cleanupStagedDirectWorkDir(ctx, latest)
	}
}

// DispatchQueuedJob dispatches a queued job to its target engine.
func (m *Manager) DispatchQueuedJob(ctx context.Context, qj *QueuedJob) error {
	return m.dispatchQueuedJob(ctx, qj)
}

func (m *Manager) dispatchQueuedJob(ctx context.Context, qj *QueuedJob) error {
	if qj == nil {
		return fmt.Errorf("queued job is nil")
	}

	// Registered before the job is read, so a cancellation that commits at any point after this read hands the
	// transfer-lease release to endDispatch (after any engine started here is stopped).
	m.beginDispatch(qj.JobID)
	defer m.endDispatch(ctx, qj.JobID)

	j, err := m.repo.GetByID(ctx, qj.JobID)
	if err != nil || j == nil {
		if m.queueRepo != nil {
			m.queueRepo.Delete(ctx, qj.JobID)
		}
		return fmt.Errorf("job %s not found: %v", qj.JobID, err)
	}
	if j.Status != StatusQueued {
		// Paused, cancelled or finished after the scheduler selected it: nothing to start.
		return &DispatchHandledError{Err: fmt.Errorf("job %s is %s; dispatch skipped", j.ID, j.Status)}
	}
	// Linearization point: every state write below is conditional on the job still being in this observed state.
	// Whichever of dispatch (-> DOWNLOADING / FAILED / PAUSED) and cancel (-> CANCELLED) commits first wins.
	observed := j.Status

	if err := m.hydrateTorrentState(ctx, j); err != nil {
		log.Printf("dispatchQueuedJob: failed to hydrate torrent state for job %s: %v", j.ID, err)
		return err
	}

	eng, ok := m.engines.Get(j.Engine)
	if !ok {
		return fmt.Errorf("engine %q not available", j.Engine)
	}
	// Race backstop for the scheduler's skip: if a tool update was activated after selection, leave the job
	// queued and unchanged (it dispatches after restart) instead of failing it on a refused engine start.
	if maintErr := ytdlpMaintenanceError(eng); maintErr != nil {
		return &DispatchHandledError{Err: maintErr}
	}

	targetDir := j.DestinationDir
	if targetDir == "" {
		targetDir = m.downloadDir
	}

	// D-6 legacy direct Jobs (created before Job-owned staging) get their own work directory on a fresh engine
	// start. Their earlier partial data in the shared destination folder cannot be proven to be theirs, so it is
	// neither adopted nor deleted; the transfer restarts in the Job's staging directory. A resume of a live engine
	// task (QueueActionResume) keeps writing where it already writes.
	if qj.Action == QueueActionStart && j.Type == TypeDownload && j.Engine == "aria2" && j.WorkDir == "" && m.storageService != nil {
		if res, resErr := m.resolveJobStorage(ctx, "", targetDir, j.ConflictPolicy, j.ID, true); resErr == nil && res.WorkDir != "" {
			j.WorkDir = res.WorkDir
			won, updErr := m.saveIfStatus(ctx, j, observed)
			if updErr != nil {
				return m.persistDispatchFailure(ctx, j, qj, StatusFailed, fmt.Errorf("failed to persist staging directory: %w", updErr))
			}
			if !won {
				return &DispatchHandledError{Err: fmt.Errorf("job %s changed state during dispatch", j.ID)}
			}
		} else if resErr != nil {
			return m.persistDispatchFailure(ctx, j, qj, StatusFailed, fmt.Errorf("failed to resolve staging directory: %w", resErr))
		}
	}

	preflightTotal := j.TotalBytes
	preflightCompleted := j.CompletedBytes

	if j.Type == TypeTorrent {
		selBytes, selErr := m.calculatePersistedSelectedTorrentBytes(ctx, j.ID)
		if selErr != nil {
			log.Printf("dispatchQueuedJob: persisted selection validation failed for job %s: %v", j.ID, selErr)
			targetStatus := StatusPaused
			if qj.Action == QueueActionStart {
				targetStatus = StatusFailed
			}
			return m.persistDispatchFailure(ctx, j, qj, targetStatus, fmt.Errorf("invalid or missing persisted file selections: %w", selErr))
		}
		if selBytes <= 0 {
			log.Printf("dispatchQueuedJob: invalid selected bytes for job %s: %d", j.ID, selBytes)
			targetStatus := StatusPaused
			if qj.Action == QueueActionStart {
				targetStatus = StatusFailed
			}
			return m.persistDispatchFailure(ctx, j, qj, targetStatus, fmt.Errorf("invalid total selected bytes %d", selBytes))
		}
		if j.TotalBytes != selBytes {
			j.TotalBytes = selBytes
			if won, err := m.saveIfStatus(ctx, j, observed); err == nil && !won {
				return &DispatchHandledError{Err: fmt.Errorf("job %s changed state during dispatch", j.ID)}
			} else if err != nil {
				log.Printf("dispatchQueuedJob: failed to persist repaired TotalBytes for job %s: %v", j.ID, err)
				targetStatus := StatusPaused
				if qj.Action == QueueActionStart {
					targetStatus = StatusFailed
				}
				return m.persistDispatchFailure(ctx, j, qj, targetStatus, fmt.Errorf("failed to persist repaired selected total bytes: %w", err))
			}
		}
		preflightTotal = selBytes

		if qj.Action == QueueActionStart || preflightCompleted > preflightTotal {
			preflightCompleted = 0
		}
		if _, ok := eng.(ITorrentPolicyReceiver); ok {
			// A retry goes on with what is on the drive, and files can be gone since the last time.
			if st, statusErr := eng.Status(ctx, j); statusErr == nil && st != nil {
				preflightCompleted = min(max(st.CompletedBytes, 0), preflightTotal)
			}
		}
	}

	if m.storageService != nil {
		if preflightErr := m.preflight(ctx, j, targetDir, preflightTotal, preflightCompleted); preflightErr != nil {
			log.Printf("dispatchQueuedJob: storage preflight failed for job %s (action=%s): %v", j.ID, qj.Action, preflightErr)
			targetStatus := StatusPaused
			if qj.Action == QueueActionStart {
				targetStatus = StatusFailed
			}
			return m.persistDispatchFailure(ctx, j, qj, targetStatus, preflightErr)
		}

		if j.WorkDir != "" {
			if prepareErr := m.storageService.PrepareWorkDir(ctx, j.ID, j.WorkDir); prepareErr != nil {
				log.Printf("dispatchQueuedJob: prepare workdir failed for job %s (action=%s): %v", j.ID, qj.Action, prepareErr)
				targetStatus := StatusPaused
				if qj.Action == QueueActionStart {
					targetStatus = StatusFailed
				}
				return m.persistDispatchFailure(ctx, j, qj, targetStatus, prepareErr)
			}
		}
	}

	execDir := engineExecDir(j, targetDir)

	if m.dispatchCancelled(j.ID) {
		// Cancelled while preflight ran: do not start an engine for a job that is already CANCELLED.
		return &DispatchHandledError{Err: fmt.Errorf("job %s cancelled during dispatch", j.ID)}
	}

	if qj.Action != QueueActionStart {
		// A download continues with the current network settings. The runtime policy also carries what the stored one
		// does not: the proxy password, sensitive header values and effective limits. qBittorrent has its own settings.
		prepare := m.prepareNetworkDispatch
		if j.Type == TypeTorrent {
			prepare = m.prepareTorrentConnections
		}
		if err := prepare(ctx, j, eng); err != nil {
			return err
		}
	}
	if qj.Action == QueueActionStart {
		if err := m.prepareNetworkDispatch(ctx, j, eng); err != nil {
			return err
		}
		if j.Type == TypeTorrent {
			torrentEng, ok := eng.(ITorrentEngine)
			if !ok {
				return fmt.Errorf("engine %q does not support torrent operations", j.Engine)
			}
			if err := torrentEng.StartDownload(ctx, j.EngineID); err != nil {
				if IsEngineUnavailable(err) {
					// OBS-1: the engine itself is unreachable; nothing was started. The scheduler keeps the job
					// QUEUED and holds the engine instead of failing it.
					return err
				}
				log.Printf("dispatchQueuedJob: torrent start failed for job %s: %v", j.ID, err)
				targetStatus := StatusFailed
				return m.persistDispatchFailure(ctx, j, qj, targetStatus, err)
			}
			if err := m.confirmTorrentEngineActive(ctx, j, torrentEng, 3*time.Second); err != nil {
				log.Printf("dispatchQueuedJob: confirm torrent start failed for job %s: %v", j.ID, err)
				targetStatus := StatusFailed
				return m.persistDispatchFailure(ctx, j, qj, targetStatus, err)
			}
		} else {
			engineID, err := eng.Start(ctx, j, execDir)
			if err != nil {
				return err
			}
			j.EngineID = engineID
		}
		// Always sent: after a retry the engine works on a new task that has no limit yet.
		if err := m.applyJobLimits(ctx, j, eng, true); err != nil {
			j.NetworkReconcilePending = true
			return err
		}
	} else {
		// QueueActionResume
		if err := eng.Resume(ctx, j); err != nil {
			return err
		}
		if j.Type == TypeTorrent {
			if torrentEng, ok := eng.(ITorrentEngine); ok {
				if err := m.confirmTorrentEngineActive(ctx, j, torrentEng, 3*time.Second); err != nil {
					log.Printf("dispatchQueuedJob: confirm torrent resume failed for job %s: %v", j.ID, err)
					targetStatus := StatusPaused
					return m.persistDispatchFailure(ctx, j, qj, targetStatus, err)
				}
			}
		}
	}

	globalLimit := m.globalDownloadLimit(ctx)
	stateLock := m.jobStateLock(j.ID)
	stateLock.Lock()
	if stored, getErr := m.repo.GetByID(ctx, j.ID); getErr == nil && stored != nil {
		copyUserSettings(j, stored) // the user may have changed them while the engine started
	}
	setEffectiveLimits(j, globalLimit)
	j.Status = StatusDownloading
	j.Error = ""
	j.UpdatedAt = time.Now()
	won, err := m.repo.UpdateIfStatus(ctx, j, observed)
	stateLock.Unlock()
	if err != nil {
		log.Printf("dispatchQueuedJob: update job %s status to DOWNLOADING failed: %v", j.ID, err)
		return &DispatchPersistenceError{
			JobID:    j.ID,
			EngineID: j.EngineID,
			Action:   qj.Action,
			Kind:     DispatchFailureExternalExecutionPersistence,
			Err:      err,
		}
	}
	if !won {
		// A concurrent transition (cancel, pause, delete) committed while the engine was starting. That
		// transition is authoritative: stop the engine this dispatch started before the lease is released.
		m.abandonLostDispatch(ctx, j, eng)
		return &DispatchHandledError{Err: fmt.Errorf("job %s changed state during dispatch; engine start abandoned", j.ID)}
	}

	if m.execRepo != nil {
		attemptNum := 1
		if qj.RetryCount > 0 {
			attemptNum = qj.RetryCount + 1
		} else if latest, err := m.execRepo.GetLatestExecution(ctx, j.ID); err == nil && latest != nil && latest.AttemptNumber > 0 {
			attemptNum = latest.AttemptNumber + 1
			if j.Type == TypeMedia && qj.Action == QueueActionResume {
				attemptNum = latest.AttemptNumber // a pause does not count towards maxVideoStarts
			}
		}
		exec := &JobExecution{
			ID:                  uuid.New().String(),
			JobID:               j.ID,
			AttemptNumber:       attemptNum,
			EngineFamily:        EngineFamily(j.Engine),
			RuntimeMode:         RuntimeModeManaged,
			EngineCorrelationID: j.EngineID,
			Status:              ExecutionStatusActive,
			StartedAt:           time.Now(),
		}
		if err := m.execRepo.CreateExecution(ctx, exec); err != nil {
			log.Printf("dispatchQueuedJob: failed to record execution attempt for job %s: %v", j.ID, err)
		}
	}

	if m.queueRepo != nil {
		if delErr := m.queueRepo.Delete(ctx, j.ID); delErr != nil {
			log.Printf("dispatchQueuedJob: delete queue entry for %s failed: %v", j.ID, delErr)
		}
	}

	// Register and announce the running job under the state lock, from the stored row: a cancellation, pause or change
	// of a limit that committed after the DOWNLOADING write is visible here. A job that no longer runs is never put
	// into the active set or announced as DOWNLOADING.
	stateLock.Lock()
	stored, getErr := m.repo.GetByID(ctx, j.ID)
	if getErr != nil {
		// The engine runs: without the registration nobody would notice the end of the download.
		log.Printf("dispatchQueuedJob: job %s could not be read again after its start: %v", j.ID, getErr)
		stored = j
	}
	running := stored != nil && engineObservable(stored.Status) && !m.dispatchCancelled(j.ID)
	if running {
		copyUserSettings(j, stored)
		active := *j
		m.addActive(&active)
		m.publish(EventJobUpdated, j)
	}
	stateLock.Unlock()
	if running {
		// Only a limit changed while the engine started is sent again; the reconciler repeats a failed attempt.
		if err := m.applyJobLimits(ctx, j, eng, false); err != nil {
			log.Printf("dispatchQueuedJob: limits of job %s not applied yet: %v", j.ID, err)
		}
	}
	return nil
}

// confirmTorrentEngineActive polls the torrent engine for a bounded duration
// to confirm that the torrent has transitioned to an active/downloading/seeding/completed state
// and is no longer in transient stoppedDL/pausedDL state.
func (m *Manager) confirmTorrentEngineActive(ctx context.Context, j *Job, torrentEng ITorrentEngine, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastState string
	pollInterval := 50 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		status, err := torrentEng.Status(ctx, j)
		if err == nil && status != nil {
			lastState = status.RawState
			if lastState == "" {
				lastState = string(status.Status)
			}

			// Active startup states:
			// StatusDownloading includes: downloading, forcedDL, stalledDL, queuedDL, checkingDL, allocating, checkingResumeData, moving.
			// StatusSeeding includes: uploading, forcedUP, stalledUP, queuedUP, checkingUP.
			// StatusCompleted includes: stoppedUP, pausedUP.
			if status.Status == StatusDownloading || status.Status == StatusSeeding || status.Status == StatusCompleted {
				return nil
			}

			// Terminal failure states:
			if status.Status == StatusFailed || status.Status == StatusCancelled {
				errMsg := status.Error
				if errMsg == "" {
					errMsg = fmt.Sprintf("torrent engine reported %s state during startup", lastState)
				}
				return errors.New(errMsg)
			}
		}

		if time.Now().After(deadline) {
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}

	if lastState == "" {
		lastState = "stopped/paused"
	}
	return fmt.Errorf("torrent engine did not transition to active state within %v (last state=%s)", timeout, lastState)
}

// verifyTorrentStopped commands the torrent engine to stop the torrent and polls
// for a bounded duration to confirm that the torrent is in stoppedDL or pausedDL state.
func (m *Manager) verifyTorrentStopped(ctx context.Context, j *Job, torrentEng ITorrentEngine, infoHash string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	stopErr := torrentEng.StopDownload(ctx, infoHash)
	deadline := time.Now().Add(timeout)
	pollInterval := 50 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		var currentRaw string
		if rawProvider, ok := torrentEng.(ITorrentRawStateProvider); ok {
			currentRaw, _ = rawProvider.GetRawState(ctx, infoHash)
		}
		if currentRaw == "" {
			if st, errSt := torrentEng.Status(ctx, j); errSt == nil && st != nil {
				currentRaw = st.RawState
			}
		}

		if currentRaw == "pausedDL" || currentRaw == "stoppedDL" || currentRaw == "pausedUP" || currentRaw == "stoppedUP" {
			return nil
		}

		if time.Now().After(deadline) {
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}

	if stopErr != nil {
		return fmt.Errorf("failed to stop torrent: %w", stopErr)
	}
	return fmt.Errorf("torrent %s is not in stopped or paused state", infoHash)
}

// verifyTorrentFilePriorities reads the authoritative file list back from the engine
// using GetFiles and verifies every submitted TorrentFileSelection within a bounded timeout.
func (m *Manager) verifyTorrentFilePriorities(ctx context.Context, torrentEng ITorrentEngine, engineID string, selections []TorrentFileSelection, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	deadline := time.Now().Add(timeout)
	pollInterval := 50 * time.Millisecond

	var lastErr error
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		files, err := torrentEng.GetFiles(ctx, engineID)
		if err != nil {
			lastErr = err
		} else {
			fileMap := make(map[int]TorrentFile, len(files))
			for _, f := range files {
				fileMap[f.Index] = f
			}

			allMatch := true
			for _, s := range selections {
				f, exists := fileMap[s.Index]
				if !exists {
					allMatch = false
					lastErr = fmt.Errorf("file index %d not found in engine file list", s.Index)
					break
				}
				if s.Priority == PrioritySkip {
					if f.Priority != PrioritySkip || f.Selected {
						allMatch = false
						lastErr = fmt.Errorf("file %d expected skip/unselected, got priority=%s, selected=%v", s.Index, f.Priority, f.Selected)
						break
					}
				} else {
					if f.Priority != s.Priority || !f.Selected {
						allMatch = false
						lastErr = fmt.Errorf("file %d expected priority=%s, got priority=%s, selected=%v", s.Index, s.Priority, f.Priority, f.Selected)
						break
					}
				}
			}

			if allMatch {
				return nil
			}
		}

		if time.Now().After(deadline) {
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}

	if lastErr != nil {
		return fmt.Errorf("torrent file priorities verification failed: %w", lastErr)
	}
	return fmt.Errorf("torrent file priorities could not be verified within %v", timeout)
}

func (m *Manager) cleanupQueueOnStartup(ctx context.Context) {
	if m.queueRepo == nil {
		return
	}
	items, err := m.queueRepo.List(ctx)
	if err != nil {
		log.Printf("cleanupQueueOnStartup: failed to list queue entries: %v", err)
		return
	}
	for _, item := range items {
		j, err := m.repo.GetByID(ctx, item.JobID)
		if err != nil || j == nil {
			m.queueRepo.Delete(ctx, item.JobID)
			continue
		}
		if j.Status == StatusCompleted || j.Status == StatusFailed || j.Status == StatusCancelled || j.Status == StatusDownloading || j.Status == StatusProcessing || j.Status == StatusSeeding {
			log.Printf("cleanupQueueOnStartup: removing stale queue entry for job %s (status=%s)", j.ID, j.Status)
			m.queueRepo.Delete(ctx, j.ID)
		}
	}
}

// --- helpers ---

func (m *Manager) getJobOrError(ctx context.Context, id string) (*Job, error) {
	j, err := m.repo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get job: %w", err)
	}
	if j == nil {
		return nil, &AppError{Code: ErrJobNotFound, Message: "job not found"}
	}
	return j, nil
}

func (m *Manager) addActive(j *Job) {
	m.mu.Lock()
	m.activeJobs[j.ID] = j
	ended := m.ended[j.ID] // a small file can be there before the job is stored as started
	m.mu.Unlock()
	if ended {
		m.wakeMonitor()
	}
}

// listenForFinishes has the outcome of a download read as soon as its engine has it.
func (m *Manager) listenForFinishes() {
	if m.engines == nil {
		return
	}
	engine, _ := m.engines.Get(string(EngineFamilyNativeHTTP))
	if notifier, ok := engine.(IFinishNotifier); ok {
		notifier.NotifyFinished(m.downloadEnded)
	}
}

func (m *Manager) downloadEnded(jobID string) {
	m.mu.Lock()
	if m.ended == nil {
		m.ended = make(map[string]bool)
	}
	m.ended[jobID] = true
	_, active := m.activeJobs[jobID]
	m.mu.Unlock()
	if active {
		m.wakeMonitor()
	}
}

func (m *Manager) wakeMonitor() {
	select {
	case m.checkNow <- struct{}{}:
	default: // it is about to look anyway
	}
}

// takeEnded reports, once, that the engine has the outcome of the job.
func (m *Manager) takeEnded(jobID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	ended := m.ended[jobID]
	delete(m.ended, jobID)
	return ended
}

func (m *Manager) removeActive(id string) bool {
	m.mu.Lock()
	_, hadActive := m.activeJobs[id]
	delete(m.activeJobs, id)
	delete(m.ended, id)
	gov := m.resourceGovernor
	m.mu.Unlock()
	released := false
	if gov != nil {
		// Analysis permits are released only by the owning analysis worker after its probe terminates.
		released = gov.ReleaseTransfer(id)
	}
	return hadActive || released
}

// jobStateLock returns the per-job lock that serializes applying an engine observation (monitor tick) with
// committing and announcing a cancellation or dispatch for the same job. It orders in-memory active-set changes and
// published events; it is never held while an engine is started or cancelled.
func (m *Manager) jobStateLock(jobID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stateLocks == nil {
		m.stateLocks = make(map[string]*sync.Mutex)
	}
	lock := m.stateLocks[jobID]
	if lock == nil {
		lock = &sync.Mutex{}
		m.stateLocks[jobID] = lock
	}
	return lock
}

// engineObservable reports whether a persisted state belongs to a running, engine-owned execution whose row an
// engine observation (progress, processing, seeding, completion, failure) may update.
func engineObservable(s JobStatus) bool {
	return s == StatusDownloading || s == StatusProcessing || s == StatusSeeding
}

// persistObservedState writes j (built from a snapshot whose lifecycle state was observed) only while the persisted
// state still equals observed. If the row moved to another engine-observable state meanwhile (an in-memory snapshot
// lagging a DOWNLOADING -> PROCESSING write, for example) the write is retried once against that state. It never
// overwrites CANCELLED, COMPLETED, FAILED, PAUSED, QUEUED or a deleted row: it returns false and writes nothing.
func (m *Manager) persistObservedState(ctx context.Context, j *Job, observed JobStatus) (bool, error) {
	won, err := m.repo.UpdateIfStatus(ctx, j, observed)
	if err != nil || won || !engineObservable(observed) {
		return won, err
	}
	latest, getErr := m.repo.GetByID(ctx, j.ID)
	if getErr != nil || latest == nil || latest.Status == observed || !engineObservable(latest.Status) {
		return false, nil
	}
	return m.repo.UpdateIfStatus(ctx, j, latest.Status)
}

// addActiveIfLive registers j as active only if its persisted state is still engine-observable, checked under the
// job's state lock. The scheduler's reconciler uses it after its conditional write, so a cancellation that commits
// between that write and the registration can never leave a cancelled job in the active set.
func (m *Manager) addActiveIfLive(j *Job) {
	stateLock := m.jobStateLock(j.ID)
	stateLock.Lock()
	defer stateLock.Unlock()
	if latest, err := m.repo.GetByID(context.Background(), j.ID); err == nil && latest != nil && engineObservable(latest.Status) {
		active := *j
		copyUserSettings(&active, latest)
		m.addActive(&active)
	}
}

// replaceActiveIfPresent refreshes the in-memory active entry with j only if the job is still active, so a stale
// observation can never re-insert a job that a cancellation (or any other transition) already removed.
func (m *Manager) replaceActiveIfPresent(j *Job) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.activeJobs[j.ID]; !ok {
		return false
	}
	m.activeJobs[j.ID] = j
	return true
}

// beginDispatch registers jobID as being dispatched; every call is paired with endDispatch.
func (m *Manager) beginDispatch(jobID string) {
	m.mu.Lock()
	if m.dispatching == nil {
		m.dispatching = make(map[string]bool)
	}
	m.dispatching[jobID] = true
	m.mu.Unlock()
}

// endDispatch closes the dispatch of jobID. If a cancellation committed while it was in flight, that cancel left the
// transfer-lease release to this point, after the dispatch stopped any engine it started; it is released here. The
// dispatch never announces a job whose cancellation it observed (see the state-locked tail of dispatchQueuedJob), so
// the cancellation event published by Cancel remains the job's last event.
func (m *Manager) endDispatch(ctx context.Context, jobID string) {
	m.mu.Lock()
	delete(m.dispatching, jobID)
	cancelled := m.cancelledDuringDispatch[jobID]
	delete(m.cancelledDuringDispatch, jobID)
	m.mu.Unlock()
	if cancelled {
		m.removeActive(jobID)
	}
}

// dispatchCancelled reports whether a cancellation committed while jobID's dispatch is in flight.
func (m *Manager) dispatchCancelled(jobID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cancelledDuringDispatch[jobID]
}

// releaseCancelledJob drops a just-cancelled job from the active set and releases its transfer lease, unless an
// unfinished dispatch still owns that lease:
//   - its dispatch is still in flight: the dispatch may have started (or be starting) an engine that it stops only
//     after observing the lost transition, so the release is handed to endDispatch;
//   - the cancellation won against a state that was not yet running (observed QUEUED/PAUSED) while the scheduler
//     still holds the job's reservation: the dispatch already returned without committing DOWNLOADING (handled,
//     failed, or with an unpersisted engine start awaiting reconciliation), and every such scheduler outcome releases
//     the lease itself — the reconciler only after stopping the engine the dispatch started.
func (m *Manager) releaseCancelledJob(jobID string, observed JobStatus) {
	m.mu.Lock()
	sched := m.scheduler
	m.mu.Unlock()
	schedulerOwnsLease := sched != nil && !engineObservable(observed) && sched.isInFlight(jobID)

	m.mu.Lock()
	if schedulerOwnsLease && !m.dispatching[jobID] {
		delete(m.activeJobs, jobID)
		m.mu.Unlock()
		return
	}
	if m.dispatching[jobID] {
		if m.cancelledDuringDispatch == nil {
			m.cancelledDuringDispatch = make(map[string]bool)
		}
		m.cancelledDuringDispatch[jobID] = true
		delete(m.activeJobs, jobID)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	m.removeActive(jobID)
}

func (m *Manager) updateActiveJobFinalization(jobID, finalPath, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if active := m.activeJobs[jobID]; active != nil {
		updated := *active
		updated.FinalPath = finalPath
		updated.Name = name
		m.activeJobs[jobID] = &updated
	}
}

func (m *Manager) updateActiveJobSeedingState(jobID string, record *TorrentJobRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if active := m.activeJobs[jobID]; active != nil {
		updated := *active
		synchronizeJobSeedingState(&updated, record)
		m.activeJobs[jobID] = &updated
	}
}

func (m *Manager) removeCompletedTorrent(ctx context.Context, j *Job) error {
	eng, ok := m.engines.Get(j.Engine)
	if !ok {
		return fmt.Errorf("engine %q not available", j.Engine)
	}

	torrentEng, ok := eng.(ITorrentEngine)
	if !ok {
		return fmt.Errorf("engine %q does not support torrent operations", j.Engine)
	}

	_, foreign, err := m.torrentOwner(ctx, torrentEng, j.EngineID, j.ID)
	if err != nil {
		return fmt.Errorf("could not check who owns the torrent: %w", err)
	}
	if foreign {
		return nil
	}
	err = torrentEng.RemoveTorrent(ctx, j.EngineID, false)
	if err != nil {
		errStr := strings.ToLower(err.Error())
		if strings.Contains(errStr, "not found") || strings.Contains(errStr, "404") || strings.Contains(errStr, "already") {
			return nil
		}
		return err
	}
	return nil
}

func (m *Manager) finalizeCompletedTorrent(ctx context.Context, j *Job) error {
	return m.finalizeCompletedTorrentWithReason(ctx, j, "policy_none")
}

func (m *Manager) finalizeCompletedTorrentWithReason(ctx context.Context, j *Job, stopReason string) error {
	lock := m.terminalLock(j.ID)
	lock.Lock()
	defer lock.Unlock()
	return m.finalizeCompletedTorrentWithReasonLocked(ctx, j, stopReason)
}

func (m *Manager) finalizeCompletedTorrentWithReasonLocked(ctx context.Context, j *Job, stopReason string) error {
	candidate := *j
	if current, err := m.repo.GetByID(ctx, j.ID); err == nil && current != nil {
		if (current.Status == StatusCompleted && !current.EngineCleanupPending) || current.Status == StatusCancelled || current.Status == StatusFailed {
			*j = *current
			return nil
		}
		copyUserSettings(&candidate, current)
	}
	candidate.FinalPath = candidate.DestinationDir
	candidate.Status = StatusCompleted
	candidate.Progress = 100
	candidate.SpeedBytesPerSecond = 0
	candidate.ETASeconds = 0
	candidate.EngineCleanupPending = true
	candidate.UpdatedAt = time.Now()

	var persistErr error
	if m.torrentRepo != nil {
		persistErr = m.torrentRepo.FinalizeTorrent(ctx, &candidate, stopReason)
	} else {
		persistErr = m.repo.Update(ctx, &candidate)
	}
	if persistErr != nil {
		log.Printf("finalizeCompletedTorrent: failed to update job %s to COMPLETED: %v", j.ID, persistErr)
		return &TorrentFinalizeError{
			Kind: TorrentFinalizePersistenceFailure,
			Err:  fmt.Errorf("persist completed status: %w", persistErr),
		}
	}

	*j = candidate
	j.SeedingStopReason = stopReason
	m.removeActive(j.ID)
	if m.scheduler != nil {
		m.scheduler.Kick()
	}

	err := m.removeCompletedTorrent(ctx, j)
	if err != nil {
		log.Printf("finalizeCompletedTorrent: removal from %s pending for job %s: %v", engineDisplayName(j.Engine), j.ID, err)
		return &TorrentFinalizeError{
			Kind: TorrentFinalizeCleanupFailure,
			Err:  fmt.Errorf("torrent completed but daemon cleanup is pending: %w", err),
		}
	}

	candidate.EngineCleanupPending = false
	candidate.UpdatedAt = time.Now()
	if updateErr := m.repo.Update(ctx, &candidate); updateErr != nil {
		log.Printf("finalizeCompletedTorrent: failed to clear engine_cleanup_pending for job %s: %v", j.ID, updateErr)
		return &TorrentFinalizeError{
			Kind: TorrentFinalizePersistenceFailure,
			Err:  fmt.Errorf("failed to clear engine_cleanup_pending: %w", updateErr),
		}
	}

	*j = candidate
	m.publish(EventJobCompleted, j)
	return nil
}

func (m *Manager) stopSeedingWithReason(ctx context.Context, j *Job, stopReason string) (bool, error) {
	lock := m.terminalLock(j.ID)
	lock.Lock()
	defer lock.Unlock()

	current, err := m.repo.GetByID(ctx, j.ID)
	if err != nil {
		return false, err
	}
	if current == nil {
		return false, &AppError{Code: ErrJobNotFound, Message: "job not found"}
	}
	if current.Status != StatusSeeding {
		return false, &AppError{Code: ErrInvalidJobState, Message: fmt.Sprintf("cannot stop seeding a %s job", current.Status)}
	}
	current.SeedingPolicy = cloneSeedingPolicy(j.SeedingPolicy)
	current.SeedAfterComplete = j.SeedAfterComplete
	current.SeedingStartedAt = cloneTimePointer(j.SeedingStartedAt)
	current.SeedingStopReason = j.SeedingStopReason
	eng, ok := m.engines.Get(current.Engine)
	if !ok {
		return false, fmt.Errorf("engine not available")
	}
	torrentEng, ok := eng.(ITorrentEngine)
	if !ok {
		return false, fmt.Errorf("engine does not support torrent operations")
	}
	if err := torrentEng.StopDownload(ctx, current.EngineID); err != nil {
		return false, err
	}

	candidate := *current
	candidate.SeedAfterComplete = false
	candidate.SeedingPolicy = networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone}
	if err := m.finalizeCompletedTorrentWithReasonLocked(ctx, &candidate, stopReason); err != nil {
		if candidate.Status == StatusCompleted {
			*j = candidate
		}
		return true, err
	}
	*j = candidate
	return true, nil
}

func (m *Manager) terminalLock(jobID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock := m.terminalLocks[jobID]
	if lock == nil {
		lock = &sync.Mutex{}
		m.terminalLocks[jobID] = lock
	}
	return lock
}

func (m *Manager) retryPendingEngineCleanup(ctx context.Context, j *Job) error {
	if !j.EngineCleanupPending || j.Status != StatusCompleted {
		return nil
	}

	err := m.removeCompletedTorrent(ctx, j)
	if err != nil {
		log.Printf("retryPendingEngineCleanup: cleanup failed for job %s: %v", j.ID, err)
		return err
	}

	candidate := *j
	candidate.EngineCleanupPending = false
	candidate.UpdatedAt = time.Now()
	if updateErr := m.repo.Update(ctx, &candidate); updateErr != nil {
		log.Printf("retryPendingEngineCleanup: failed to clear engine_cleanup_pending for job %s: %v", j.ID, updateErr)
		return updateErr
	}

	*j = candidate
	m.removeActive(j.ID)
	if m.scheduler != nil {
		m.scheduler.Kick()
	}
	return nil
}

func (m *Manager) processPendingEngineCleanups(ctx context.Context) {
	if m.repo == nil {
		return
	}
	pendingJobs, err := m.repo.ListPendingEngineCleanups(ctx)
	if err != nil {
		log.Printf("processPendingEngineCleanups: failed to query pending cleanups: %v", err)
		return
	}

	for i := range pendingJobs {
		j := &pendingJobs[i]
		_ = m.retryPendingEngineCleanup(ctx, j)
	}
}

// GetCurrentCursor returns the latest monotonic sequence number for global events.
func (m *Manager) GetCurrentCursor(ctx context.Context) int64 {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.execRepo != nil {
		seq, err := m.execRepo.GetEventCursor(ctx, "global")
		if err == nil {
			return seq
		}
		log.Printf("GetCurrentCursor: failed to query execRepo cursor: %v", err)
	}
	return atomic.LoadInt64(&m.fallbackCursor)
}

// AdvanceEventCursor atomically increments and returns the next monotonic sequence number for global events.
func (m *Manager) AdvanceEventCursor(ctx context.Context) int64 {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.execRepo != nil {
		seq, err := m.execRepo.AdvanceEventCursor(ctx, "global")
		if err == nil {
			return seq
		}
		log.Printf("AdvanceEventCursor: failed to advance execRepo cursor: %v", err)
	}
	return atomic.AddInt64(&m.fallbackCursor, 1)
}

// publishProgress publishes an ephemeral (unsequenced) progress update tick to the event bus.
// It does NOT write to SQLite and does NOT advance the durable event cursor or enter the replay buffer.
func (m *Manager) publishProgress(j *Job) {
	if j == nil || m.bus == nil {
		return
	}
	jobCopy := cloneJobSeedingState(j)
	m.bus.Publish(Event{
		Sequence: 0,
		Type:     EventJobUpdated,
		Job:      jobCopy,
	})
}

// publish publishes a durable state mutation event with a monotonically increasing cursor.
func (m *Manager) publish(eventType string, j *Job) {
	m.publishWithData(eventType, j, nil)
}

// publishWithData publishes a durable state mutation event with custom payload and a monotonic cursor.
func (m *Manager) publishWithData(eventType string, j *Job, data any) {
	if m.bus == nil {
		return
	}
	seq := m.AdvanceEventCursor(context.Background())
	var jobCopy Job
	if j != nil {
		jobCopy = cloneJobSeedingState(j)
	}
	m.bus.Publish(Event{
		Sequence: seq,
		Type:     eventType,
		Job:      jobCopy,
		Data:     data,
	})
}

func (m *Manager) enqueueJob(ctx context.Context, j *Job, action QueueAction) error {
	return m.enqueueJobWithMetadata(ctx, j, action, 0, nil)
}

func (m *Manager) enqueueJobWithMetadata(ctx context.Context, j *Job, action QueueAction, retryCount int, notBefore *time.Time) error {
	if m.queueRepo == nil {
		return nil
	}
	nextPos, err := m.queueRepo.NextPosition(ctx, j.Priority)
	if err != nil {
		return fmt.Errorf("calculate next queue position: %w", err)
	}
	now := time.Now()
	err = m.queueRepo.Enqueue(ctx, &QueueEntry{
		JobID:      j.ID,
		Position:   nextPos,
		Action:     action,
		RetryCount: retryCount,
		NotBefore:  notBefore,
		EnqueuedAt: now,
		UpdatedAt:  now,
	})
	if err != nil {
		return fmt.Errorf("enqueue queue entry: %w", err)
	}
	return nil
}

// isContainedPath checks whether targetPath is strictly inside baseDir without escaping via parent directory traversal.
func isContainedPath(baseDir, targetPath string) bool {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(targetPath)

	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	if filepath.IsAbs(rel) {
		return false
	}
	if rel == "." || rel == ".." {
		return false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// validateSubtitleSidecar validates that a candidate in cleanWorkDir is a legitimate, regular, non-symlink subtitle artifact safely contained within workDir.
func validateSubtitleSidecar(cleanWorkDir, realWorkDir, name, eligibleExt, primaryBase string) (string, bool) {
	if name == primaryBase {
		return "", false
	}
	if name == storage.WorkDirMarkerFilename {
		return "", false
	}
	if name == "." || name == ".." {
		return "", false
	}

	nameLower := strings.ToLower(name)
	// Exclude temporary/metadata files
	if strings.HasSuffix(nameLower, ".part") ||
		strings.HasSuffix(nameLower, ".ytdl") ||
		strings.HasSuffix(nameLower, ".tmp") ||
		strings.HasSuffix(nameLower, ".temp") ||
		strings.HasSuffix(nameLower, ".info.json") ||
		strings.HasSuffix(nameLower, ".jpg") ||
		strings.HasSuffix(nameLower, ".jpeg") ||
		strings.HasSuffix(nameLower, ".png") ||
		strings.HasSuffix(nameLower, ".webp") ||
		strings.HasSuffix(nameLower, ".description") {
		return "", false
	}

	// Constrain strictly to the requested subtitle format extension (.srt or .vtt)
	if !strings.HasSuffix(nameLower, eligibleExt) {
		return "", false
	}

	subPath := filepath.Join(cleanWorkDir, name)
	cleanSub := filepath.Clean(subPath)

	// 1. Lexical containment check on raw path
	if !isContainedPath(cleanWorkDir, cleanSub) {
		return "", false
	}

	// 2. Lstat check before following any link
	lfi, lstatErr := os.Lstat(cleanSub)
	if lstatErr != nil {
		return "", false
	}

	// Reject symlinks directly (safest policy, no product need for subtitle symlinks)
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", false
	}

	// Must be a regular file at the entry level
	if lfi.IsDir() || !lfi.Mode().IsRegular() {
		return "", false
	}

	// 3. Resolve canonical path
	realSub, evalErr := filepath.EvalSymlinks(cleanSub)
	if evalErr != nil {
		return "", false
	}
	realSub = filepath.Clean(realSub)

	// 4. Resolved containment check against real workdir
	if !isContainedPath(realWorkDir, realSub) {
		return "", false
	}

	// 5. Stat the resolved target to verify it is regular
	rfi, statErr := os.Stat(realSub)
	if statErr != nil || rfi.IsDir() || !rfi.Mode().IsRegular() {
		return "", false
	}

	return cleanSub, true
}

// finalizeMediaSubtitles discovers and promotes standalone subtitle sidecar artifacts from WorkDir to DestinationDir.
func (m *Manager) finalizeMediaSubtitles(ctx context.Context, j *Job, primarySrcFile string) error {
	if j == nil || j.MediaInfo == nil || j.MediaInfo.SubtitleOptions == nil {
		return nil
	}

	opts := j.MediaInfo.SubtitleOptions
	if len(opts.Languages) == 0 && !opts.EnglishTranslation {
		return nil
	}

	mode := opts.Mode
	if mode == "" {
		mode = SubtitleModeSeparate
	}

	// Only Separate and Both modes retain standalone subtitle files in the destination directory
	if mode != SubtitleModeSeparate && mode != SubtitleModeBoth {
		return nil
	}

	if j.WorkDir == "" {
		return nil
	}

	cleanWorkDir := filepath.Clean(j.WorkDir)
	realWorkDir, evalErr := filepath.EvalSymlinks(cleanWorkDir)
	if evalErr != nil {
		realWorkDir = cleanWorkDir
	}
	realWorkDir = filepath.Clean(realWorkDir)

	entries, err := os.ReadDir(cleanWorkDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read workdir %s: %w", j.WorkDir, err)
	}

	// Determine eligible subtitle extension based on requested format
	eligibleExt := ".srt"
	if opts.Format == SubtitleFormatVTT {
		eligibleExt = ".vtt"
	}

	primaryBase := filepath.Base(primarySrcFile)

	var sidecars []string
	for _, entry := range entries {
		if validPath, ok := validateSubtitleSidecar(cleanWorkDir, realWorkDir, entry.Name(), eligibleExt, primaryBase); ok {
			sidecars = append(sidecars, validPath)
		}
	}

	// Sort sidecars deterministically
	sort.Strings(sidecars)

	for _, subFile := range sidecars {
		if m.storageService != nil {
			_, err := m.storageService.FinalizeFile(ctx, subFile, j.DestinationDir, storage.FilenameConflictPolicy(j.ConflictPolicy))
			if err != nil {
				return fmt.Errorf("failed to finalize subtitle file %s: %w", filepath.Base(subFile), err)
			}
		} else {
			destPath := filepath.Join(j.DestinationDir, filepath.Base(subFile))
			if err := storage.MoveOrCopyFile(subFile, destPath); err != nil {
				return fmt.Errorf("failed to move subtitle file %s: %w", filepath.Base(subFile), err)
			}
		}
	}

	return nil
}
