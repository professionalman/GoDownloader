package ytdlp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/process"
	"downloader/internal/storage"
)

// downloadState tracks an active yt-dlp download process.
type downloadState struct {
	cancel              context.CancelFunc
	proc                *process.ManagedProcess
	progress            progressInfo
	mu                  sync.Mutex
	done                bool
	cancelled           bool
	keep                bool          // paused, or GoDownloader ends: the unfinished files are used again
	continued           bool          // began with the unfinished files of an earlier process
	live                bool          // a running live stream, which cannot be continued
	kept                int64         // bytes of the fragments that this download began with
	keptSeen            bool          // yt-dlp has reached the file they belong to
	workDir             string        // of the job; "" when it has none
	finished            chan struct{} // closed when the process has ended and its outcome is known
	err                 string
	postProc            bool // true when FFmpeg is post-processing
	candidateOutputPath string
	finalOutputPath     string
}

var (
	_ job.IEngine             = (*Engine)(nil)
	_ job.IMediaAnalyzer      = (*Engine)(nil)
	_ job.IShutdownableEngine = (*Engine)(nil)
)

// Engine implements job.IEngine and job.IMediaAnalyzer for yt-dlp.
type Engine struct {
	ytdlpPath  string
	ffmpegPath string
	// jsRuntimeDir is the folder of a managed JavaScript runtime (Deno) put first on yt-dlp's PATH ("" = none).
	jsRuntimeDir string
	authProvider job.IMediaAuthProvider
	supervisor   process.ISupervisor
	usageGate    *UsageGate

	mu        sync.RWMutex
	downloads map[string]*downloadState // keyed by job ID
}

// NewEngine creates a new yt-dlp engine.
func NewEngine(ytdlpPath, ffmpegPath string) *Engine {
	return &Engine{
		ytdlpPath:  ytdlpPath,
		ffmpegPath: ffmpegPath,
		downloads:  make(map[string]*downloadState),
		supervisor: process.NewSupervisor(),
		usageGate:  NewUsageGate(),
	}
}

// SetJavaScriptRuntimeDir makes yt-dlp find the managed Deno in dir (it searches PATH for a JavaScript runtime).
func (e *Engine) SetJavaScriptRuntimeDir(dir string) {
	e.jsRuntimeDir = dir
}

// withRuntimeEnv puts the managed JavaScript runtime folder first on the child's PATH.
func (e *Engine) withRuntimeEnv(cmd *exec.Cmd) *exec.Cmd {
	if e.jsRuntimeDir == "" {
		return cmd
	}
	env := os.Environ()
	for i, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			env[i] = k + "=" + e.jsRuntimeDir + string(os.PathListSeparator) + v
			cmd.Env = env
			return cmd
		}
	}
	cmd.Env = append(env, "PATH="+e.jsRuntimeDir)
	return cmd
}

// UsageGate returns the tool usage gate for coordinating shared execution and maintenance.
func (e *Engine) UsageGate() *UsageGate {
	return e.usageGate
}

// InUse returns true if any yt-dlp downloads or analyses are actively executing.
func (e *Engine) InUse() bool {
	if e.usageGate == nil {
		return false
	}
	return e.usageGate.InUse()
}

// AcquireUse acquires a shared execution reservation on the engine's usage gate.
func (e *Engine) AcquireUse() (func(), error) {
	if e.usageGate == nil {
		return func() {}, nil
	}
	return e.usageGate.AcquireUse()
}

// MaintenancePending reports whether managed-tool maintenance holds the gate exclusively, which after a
// successful activation lasts until restart. New yt-dlp use is refused while it is true.
func (e *Engine) MaintenancePending() bool {
	return e.usageGate != nil && e.usageGate.IsExclusive()
}

// TryExclusive attempts to acquire exclusive maintenance access on the engine's usage gate.
func (e *Engine) TryExclusive() (func(), error) {
	if e.usageGate == nil {
		return func() {}, nil
	}
	return e.usageGate.TryExclusive()
}

// RequiresProcessing implements job.IProcessingResourceAdvisor.
func (e *Engine) RequiresProcessing(j *job.Job) bool {
	return RequiresFFmpeg(j)
}

// SetProcessSupervisor configures the process supervisor for child process trees.
func (e *Engine) SetProcessSupervisor(s process.ISupervisor) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.supervisor = s
}

// SetAuthProvider configures the media authentication provider.
func (e *Engine) SetAuthProvider(provider job.IMediaAuthProvider) {
	e.mu.Lock()
	e.authProvider = provider
	e.mu.Unlock()
}

func (e *Engine) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{
		Pause: true, Resume: true, Cancel: true, Retry: true, GlobalDownloadLimit: true,
		PerJobDownloadLimit: true, Proxy: true, UserAgent: true,
		CustomHeaders: true, RetryPolicy: true, TimeoutPolicy: true,
		ProxyProtocols: []networkpolicy.ProxyProtocol{
			networkpolicy.ProxyProtocolHTTP,
			networkpolicy.ProxyProtocolHTTPS,
			networkpolicy.ProxyProtocolSOCKS5,
		},
		StartupOnly: map[string]bool{
			"globalDownloadLimit": true, "downloadLimit": true, "proxy": true,
			"userAgent": true, "customHeaders": true, "retryPolicy": true, "timeoutPolicy": true,
		},
	}
}

// Available checks if yt-dlp path is configured and exists on the filesystem or system PATH without executing it.
func (e *Engine) Available() bool {
	if e == nil || e.ytdlpPath == "" {
		return false
	}
	if filepath.IsAbs(e.ytdlpPath) || strings.ContainsRune(e.ytdlpPath, os.PathSeparator) || strings.ContainsRune(e.ytdlpPath, '/') {
		info, err := os.Stat(e.ytdlpPath)
		return err == nil && !info.IsDir()
	}
	_, err := exec.LookPath(e.ytdlpPath)
	return err == nil
}

// Start begins a new yt-dlp download. The engine ID is the job ID itself.
func (e *Engine) Start(ctx context.Context, j *job.Job, downloadDir string) (string, error) {
	continues := false
	if j.WorkDir != "" && downloadDir == j.WorkDir {
		if err := e.waitUntilEnded(j.ID); err != nil {
			return "", err
		}
		sealAfterCrash(j)
		var err error
		if continues, err = storage.OpenWorkDir(j.WorkDir, j.ID); err != nil {
			return "", fmt.Errorf("the folder for the unfinished video cannot be used: %w", err)
		}
	}
	engineID, err := e.start(ctx, j, downloadDir, continues)
	if err != nil && continues {
		seal(j.WorkDir, j.ID) // nothing was written: the next attempt can still continue
	}
	return engineID, err
}

func (e *Engine) start(ctx context.Context, j *job.Job, downloadDir string, continues bool) (string, error) {
	usageRelease, err := e.AcquireUse()
	if err != nil {
		return "", fmt.Errorf("cannot start media download: %w", err)
	}

	var authArgs []string
	cleanup := func() {}
	e.mu.RLock()
	provider := e.authProvider
	e.mu.RUnlock()

	if provider != nil {
		var err error
		authArgs, cleanup, err = provider.PrepareAuthArgs(ctx)
		if err != nil {
			usageRelease()
			return "", fmt.Errorf("media auth preparation failed: %w", err)
		}
	}

	// Build command arguments
	args := []string{
		"--newline", // Force progress on new lines
		"--progress",
		"--progress-delta", "0.25",
		"--progress-template", "download:__GODOWNLOADER_PROGRESS__:%(progress._percent_str)s|%(progress.downloaded_bytes)s|%(progress.total_bytes)s|%(progress.total_bytes_estimate)s|%(progress.speed)s|%(progress.eta)s|%(progress.fragment_index)s|%(progress.fragment_count)s",
		"--print", "after_move:" + finalPathPrefix + "%(filepath)s",
		"--no-playlist", // Single video only
		"--no-overwrites",
		"-o", filepath.Join(downloadDir, "%(title)s.%(ext)s"),
	}

	if e.ffmpegPath != "" {
		args = append(args, "--ffmpeg-location", e.ffmpegPath)
	}
	args = appendNetworkArgs(args, j.RuntimeNetworkPolicy())
	args = append(args, authArgs...)

	// Apply format selection if specified (pairing video-only selections with bestaudio)
	args = append(args, "-f", buildFormatSelector(j))

	// Apply subtitle options if specified
	if j.MediaInfo != nil && j.MediaInfo.SubtitleOptions != nil {
		var err error
		args, err = appendSubtitleArgs(args, j.MediaInfo.SubtitleOptions, j.MediaInfo.Subtitles)
		if err != nil {
			cleanup()
			usageRelease()
			return "", fmt.Errorf("invalid subtitle options: %w", err)
		}
	}

	if !isLive(j) {
		// Otherwise yt-dlp leaves out the fragments that it cannot load, for example without a network, and reports success.
		args = append(args, "--abort-on-unavailable-fragments")
	}
	if j.WorkDir != "" && downloadDir == j.WorkDir && !isLive(j) {
		args = append(args, "--keep-fragments") // see fragmentRe
		if err := storage.NoteWorkDirUse(j.WorkDir, j.ID); err != nil {
			log.Printf("ytdlp: job %s would start over after a crash of GoDownloader: %v", j.ID, err)
		}
	}
	if continues {
		// yt-dlp takes a file that was already complete as it is. It may have been stopped before it corrected the file.
		args = append(args, "--fixup", "force")
	}

	args = append(args, j.Source)

	// Create application-owned cancellable context (survives HTTP request)
	dlCtx, cancel := context.WithCancel(context.Background())

	state := &downloadState{
		cancel:    cancel,
		workDir:   j.WorkDir,
		continued: continues,
		live:      isLive(j),
		finished:  make(chan struct{}),
	}
	if continues { // yt-dlp says nothing about the part it has until more data arrives
		state.progress = progressInfo{Percent: j.Progress, DownloadedBytes: j.CompletedBytes, TotalBytes: j.TotalBytes}
		state.kept = keptBytes(j.WorkDir)
	}

	e.mu.Lock()
	e.downloads[j.ID] = state
	e.mu.Unlock()

	// Launch download in background goroutine
	go func() {
		defer close(state.finished)
		e.runDownload(dlCtx, j.ID, state, downloadDir, args, cleanup, usageRelease)
		if state.workDir == "" {
			return
		}
		// This was no crash: files that were not sealed must not be used.
		if err := storage.EndWorkDirUse(state.workDir); err != nil {
			log.Printf("ytdlp: job %s: %v", j.ID, err)
		}
	}()

	return j.ID, nil
}

func appendNetworkArgs(args []string, runtime *networkpolicy.RuntimePolicy) []string {
	if runtime == nil {
		return args
	}
	p := runtime.Policy
	switch p.Proxy.Mode {
	case networkpolicy.ProxyModeDisabled:
		args = append(args, "--proxy", "")
	case networkpolicy.ProxyModeCustom:
		args = append(args, "--proxy", proxyURL(p.Proxy, runtime.ProxyPassword))
	}
	if p.DownloadLimitBytesPerSecond > 0 {
		args = append(args, "--limit-rate", strconv.FormatInt(p.DownloadLimitBytesPerSecond, 10))
	}
	if p.TimeoutPolicy.RequestTimeoutSeconds > 0 {
		args = append(args, "--socket-timeout", strconv.Itoa(p.TimeoutPolicy.RequestTimeoutSeconds))
	}
	if p.RetryPolicy.MaxAttempts > 0 {
		retries := strconv.Itoa(p.RetryPolicy.MaxAttempts - 1)
		args = append(args, "--retries", retries, "--fragment-retries", retries)
	}
	if p.RetryPolicy.RetryWaitSeconds > 0 {
		args = append(args, "--retry-sleep", strconv.Itoa(p.RetryPolicy.RetryWaitSeconds))
	}
	if p.UserAgent != "" {
		args = append(args, "--user-agent", p.UserAgent)
	}
	for _, h := range p.HTTPHeaders {
		value := h.Value
		if h.Sensitive {
			value = runtime.HeaderValues[strings.ToLower(h.Name)]
		}
		if value != "" {
			args = append(args, "--add-header", h.Name+":"+value)
		}
	}
	return args
}

// proxyURL is the address of a custom proxy with its sign-in in the escaped form.
func proxyURL(p networkpolicy.ProxyPolicy, password string) string {
	u := url.URL{Scheme: string(p.Protocol), Host: p.Address()}
	if password != "" && p.Username != "" {
		u.User = url.UserPassword(p.Username, password)
	} else if p.Username != "" {
		u.User = url.User(p.Username)
	}
	// yt-dlp reads a plus sign in the sign-in of a SOCKS proxy as a space.
	return strings.ReplaceAll(u.String(), "+", "%2B")
}

// stopWait is how long a stopped yt-dlp may take to end and its files to reach the disk.
const stopWait = 30 * time.Second

// Pause ends yt-dlp and keeps what it has loaded. Resume starts it again, and it continues with these files.
func (e *Engine) Pause(_ context.Context, j *job.Job) error {
	e.mu.RLock()
	state := e.downloads[j.ID]
	e.mu.RUnlock()
	if state == nil {
		return nil // nothing is running
	}
	state.mu.Lock()
	if state.live && !state.done {
		state.mu.Unlock()
		return &job.AppError{Code: job.ErrInvalidJobState, Message: "A live stream cannot be paused, because it cannot be continued where it stopped."}
	}
	state.keep = true
	state.mu.Unlock()

	state.stop()
	return e.waitUntilEnded(j.ID)
}

// Resume starts yt-dlp again. It continues with the unfinished files when Pause, Shutdown or a crash left usable ones.
func (e *Engine) Resume(ctx context.Context, j *job.Job) error {
	dir := j.WorkDir
	if dir == "" {
		dir = j.DestinationDir
	}
	_, err := e.Start(ctx, j, dir)
	return err
}

// stop ends the process of a download; finished is closed when it is gone.
func (s *downloadState) stop() {
	s.cancel()
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if proc != nil {
		_ = proc.Terminate()
	}
}

func (e *Engine) waitUntilEnded(jobID string) error {
	e.mu.RLock()
	state := e.downloads[jobID]
	e.mu.RUnlock()
	if state == nil || state.finished == nil {
		return nil
	}
	select {
	case <-state.finished:
		return nil
	case <-time.After(stopWait):
		return errors.New("yt-dlp does not end")
	}
}

func isLive(j *job.Job) bool { return j.MediaInfo != nil && j.MediaInfo.IsLive }

// Cancel stops a running yt-dlp download by cancelling its context and terminating its process tree.
func (e *Engine) Cancel(ctx context.Context, j *job.Job) error {
	e.mu.RLock()
	state, exists := e.downloads[j.ID]
	e.mu.RUnlock()

	if !exists {
		return nil // Already cleaned up
	}

	state.cancel()
	state.mu.Lock()
	proc := state.proc
	if proc != nil {
		_ = proc.Terminate()
	}
	state.mu.Unlock()

	if proc != nil {
		_ = proc.Wait()
	}
	return e.waitUntilEnded(j.ID) // its files may still be in use until then
}

// Status returns the current progress of a yt-dlp download.
func (e *Engine) Status(ctx context.Context, j *job.Job) (*job.EngineStatus, error) {
	e.mu.RLock()
	state, exists := e.downloads[j.ID]
	e.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("no active download for job %s", j.ID)
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	var outputPath string
	if state.finalOutputPath != "" {
		outputPath = state.finalOutputPath
	} else if state.candidateOutputPath != "" {
		outputPath = state.candidateOutputPath
	}

	var fileName string
	if outputPath != "" {
		fileName = filepath.Base(outputPath)
	}

	if state.done {
		if state.cancelled {
			ended, reason := job.StatusCancelled, ""
			if state.keep {
				ended, reason = job.StatusPaused, state.err
			}
			return &job.EngineStatus{
				Status:         ended,
				Error:          reason,
				Progress:       state.progress.Percent,
				TotalBytes:     state.progress.TotalBytes,
				CompletedBytes: state.progress.DownloadedBytes,
				FileName:       fileName,
				OutputPath:     outputPath,
			}, nil
		}
		if state.err != "" {
			return &job.EngineStatus{
				Status:     job.StatusFailed,
				Error:      state.err,
				Progress:   state.progress.Percent,
				FileName:   fileName,
				OutputPath: outputPath,
			}, nil
		}
		return &job.EngineStatus{
			Status:         job.StatusCompleted,
			Progress:       100,
			TotalBytes:     state.progress.TotalBytes,
			CompletedBytes: state.progress.TotalBytes,
			FileName:       fileName,
			OutputPath:     outputPath,
		}, nil
	}

	if state.postProc {
		return &job.EngineStatus{
			Status:         job.StatusProcessing,
			Progress:       state.progress.Percent,
			TotalBytes:     state.progress.TotalBytes,
			CompletedBytes: state.progress.DownloadedBytes,
			FileName:       fileName,
			OutputPath:     outputPath,
		}, nil
	}

	return &job.EngineStatus{
		Status:              job.StatusDownloading,
		Progress:            state.progress.Percent,
		TotalBytes:          state.progress.TotalBytes,
		CompletedBytes:      state.progress.DownloadedBytes,
		SpeedBytesPerSecond: state.progress.Speed,
		ETASeconds:          state.progress.ETASeconds,
		FileName:            fileName,
		OutputPath:          outputPath,
	}, nil
}

// validateFinalPath validates that path is non-empty, exists, is a regular file, and resides inside workDir.
func validateFinalPath(workDir, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("empty path")
	}
	if len(path) >= 2 {
		if (path[0] == '"' && path[len(path)-1] == '"') || (path[0] == '\'' && path[len(path)-1] == '\'') {
			path = path[1 : len(path)-1]
		}
	}
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) && workDir != "" {
		path = filepath.Join(workDir, path)
	}

	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("failed to get abs workDir: %v", err)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to get abs path: %v", err)
	}

	rel, err := filepath.Rel(absWorkDir, absPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("path %s escapes work directory %s", absPath, absWorkDir)
	}

	fi, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("file does not exist: %v", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("path %s is not a regular file", absPath)
	}

	base := strings.ToLower(filepath.Base(absPath))
	if base == ".godownloader-workdir" ||
		strings.HasSuffix(base, ".part") ||
		strings.HasSuffix(base, ".ytdl") ||
		strings.HasSuffix(base, ".tmp") ||
		strings.HasSuffix(base, ".temp") {
		return "", fmt.Errorf("path %s is a temporary or partial file", absPath)
	}

	return absPath, nil
}

// discoverFinalMediaFile scans workDir for plausible media files when no authoritative after_move path was captured.
func discoverFinalMediaFile(workDir string) (string, error) {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return "", fmt.Errorf("failed to read workDir %s: %v", workDir, err)
	}

	var candidates []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lowerName := strings.ToLower(name)

		if fragmentRe.MatchString(name) ||
			strings.HasPrefix(lowerName, ".godownloader-") ||
			strings.HasSuffix(lowerName, ".part") ||
			strings.HasSuffix(lowerName, ".ytdl") ||
			strings.HasSuffix(lowerName, ".tmp") ||
			strings.HasSuffix(lowerName, ".temp") ||
			strings.HasSuffix(lowerName, ".jpg") ||
			strings.HasSuffix(lowerName, ".jpeg") ||
			strings.HasSuffix(lowerName, ".png") ||
			strings.HasSuffix(lowerName, ".webp") ||
			strings.HasSuffix(lowerName, ".vtt") ||
			strings.HasSuffix(lowerName, ".srt") ||
			strings.HasSuffix(lowerName, ".ass") ||
			strings.HasSuffix(lowerName, ".info.json") ||
			strings.HasSuffix(lowerName, ".description") ||
			strings.HasSuffix(lowerName, ".txt") ||
			strings.HasSuffix(lowerName, ".lock") {
			continue
		}

		fullPath := filepath.Join(workDir, name)
		if fi, err := os.Stat(fullPath); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			candidates = append(candidates, fullPath)
		}
	}

	if len(candidates) == 0 {
		return "", fmt.Errorf("no plausible media output files found in %s", workDir)
	}
	if len(candidates) > 1 {
		return "", fmt.Errorf("multiple plausible media output files found in %s: %v", workDir, candidates)
	}

	return candidates[0], nil
}

func (e *Engine) handleYTDLPLine(jobID string, state *downloadState, line string, source string) {
	if os.Getenv("GODOWNLOADER_DEBUG_YTDLP_PROGRESS") == "1" {
		log.Printf("[ytdlp debug %s job=%s] %s", source, jobID, line)
	}

	if finalPath := parseFinalPathLine(line); finalPath != "" {
		state.mu.Lock()
		if state.finalOutputPath == "" {
			state.finalOutputPath = finalPath
			log.Printf("ytdlp: captured final output path for job %s: %s", jobID, finalPath)
		}
		state.mu.Unlock()
	}

	if outPath := parseOutputPathLine(line); outPath != "" {
		state.mu.Lock()
		state.candidateOutputPath = outPath
		state.mu.Unlock()
	}

	if isPostProcessingLine(line) {
		state.mu.Lock()
		state.postProc = true
		state.mu.Unlock()
		log.Printf("ytdlp: job %s entered post-processing", jobID)
		return
	}

	if prog := parseProgressLine(line); prog != nil {
		if prog.Percent >= 100 && state.workDir != "" { // before picture and sound are joined, which needs space as well
			if err := dropUsedFragments(state.workDir); err != nil {
				log.Printf("ytdlp: job %s: %v", jobID, err)
			}
		}
		state.mu.Lock()
		defer state.mu.Unlock()

		if state.postProc {
			return
		}
		state.addKept(prog)

		if prog.Percent >= state.progress.Percent {
			state.progress = *prog
		} else {
			// Secondary stream starting at lower percentage: preserve higher percent and total size, update speed and ETA
			state.progress.Speed = prog.Speed
			state.progress.ETASeconds = prog.ETASeconds
			if prog.DownloadedBytes > state.progress.DownloadedBytes {
				state.progress.DownloadedBytes = prog.DownloadedBytes
			}
		}

		if os.Getenv("GODOWNLOADER_DEBUG_YTDLP_PROGRESS") == "1" {
			log.Printf("[ytdlp debug parsed job=%s] percent=%.1f%% dl=%d total=%d speed=%d eta=%d",
				jobID, state.progress.Percent, state.progress.DownloadedBytes, state.progress.TotalBytes, state.progress.Speed, state.progress.ETASeconds)
		}
	}
}

// runDownload executes yt-dlp and parses its output in real-time.
func (e *Engine) runDownload(ctx context.Context, jobID string, state *downloadState, downloadDir string, args []string, cleanup func(), usageRelease func()) {
	if usageRelease != nil {
		defer usageRelease()
	}
	if cleanup != nil {
		defer cleanup()
	}
	cmd := e.withRuntimeEnv(exec.Command(e.ytdlpPath, args...))

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		e.markFailed(state, jobID, fmt.Sprintf("failed to create stdout pipe: %v", err), "")
		return
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		e.markFailed(state, jobID, fmt.Sprintf("failed to create stderr pipe: %v", err), "")
		return
	}

	e.mu.RLock()
	supervisor := e.supervisor
	e.mu.RUnlock()

	if supervisor == nil {
		supervisor = process.NewSupervisor()
	}

	proc, err := supervisor.StartOwned(ctx, cmd, process.ProcessSpec{
		ID:      jobID,
		JobID:   jobID,
		Tool:    "yt-dlp",
		Purpose: "download",
	})
	if err != nil {
		if ctx.Err() != nil { // stopped before it began
			e.markStopped(state, jobID)
			return
		}
		e.markFailed(state, jobID, fmt.Sprintf("failed to start supervised yt-dlp: %v", err), "")
		return
	}

	state.mu.Lock()
	state.proc = proc
	state.mu.Unlock()

	log.Printf("ytdlp: started download for job %s (pid=%d, workDir=%s)", jobID, proc.PID(), downloadDir)

	var stderrLines []string
	var stderrMu sync.Mutex

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			e.handleYTDLPLine(jobID, state, line, "stdout")
		}
	}()

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			stderrMu.Lock()
			stderrLines = append(stderrLines, line)
			stderrMu.Unlock()
			e.handleYTDLPLine(jobID, state, line, "stderr")
		}
	}()

	wg.Wait()

	// Wait for process tree to exit
	err = proc.Wait()
	if err != nil && (ctx.Err() != nil || proc.WasTerminated()) {
		e.markStopped(state, jobID)
		return
	}

	if err != nil {
		errMsg := "yt-dlp download failed"
		for i := len(stderrLines) - 1; i >= 0; i-- {
			cleaned := cleanErrorLine(stderrLines[i])
			if cleaned != "" && cleaned != "unknown error" {
				errMsg = cleaned
				break
			}
		}
		joined := strings.Join(stderrLines, "\n")
		errMsg = withHints(joined, errMsg)
		e.markFailed(state, jobID, errMsg, joined)
		return
	}

	// If GoDownloader ends before it has taken over the video, yt-dlp finds the complete file at the next start.
	seal(state.workDir, jobID)

	state.mu.Lock()
	defer state.mu.Unlock()

	// Process exited cleanly (exit code 0): resolve final output path
	var resolvedPath string
	var resolveErr error

	if state.finalOutputPath != "" {
		resolvedPath, resolveErr = validateFinalPath(downloadDir, state.finalOutputPath)
	}
	if resolvedPath == "" && state.candidateOutputPath != "" {
		resolvedPath, resolveErr = validateFinalPath(downloadDir, state.candidateOutputPath)
	}
	if resolvedPath == "" {
		resolvedPath, resolveErr = discoverFinalMediaFile(downloadDir)
	}

	if resolveErr != nil || resolvedPath == "" {
		state.done = true
		state.err = fmt.Sprintf("yt-dlp exited successfully, but the final media output could not be found in %s: %v", downloadDir, resolveErr)
		log.Printf("ytdlp: job %s finalization error: %s", jobID, state.err)
		return
	}

	if fi, statErr := os.Stat(resolvedPath); statErr == nil && fi.Size() > 0 {
		state.progress.TotalBytes = fi.Size()
		state.progress.DownloadedBytes = fi.Size()
		state.progress.Percent = 100.0
	}

	state.finalOutputPath = resolvedPath
	state.done = true
	log.Printf("ytdlp: job %s completed successfully with final output path %s (%d bytes)", jobID, resolvedPath, state.progress.TotalBytes)
}

// markStopped ends a download that was stopped on purpose. Files that are used again are secured first: as soon as the state
// says that the download has ended, it can be started again.
func (e *Engine) markStopped(state *downloadState, jobID string) {
	state.mu.Lock()
	keep := state.keep
	state.mu.Unlock()
	if keep {
		seal(state.workDir, jobID)
	}
	state.mu.Lock()
	state.done = true
	state.cancelled = true
	state.err = ""
	state.mu.Unlock()
	log.Printf("ytdlp: job %s was stopped (its files are kept: %v)", jobID, keep)
}

// worthKeeping is how much of a video must be there so that it is paused, and not failed, after an error. Less than that can
// also be subtitles only. The tests use smaller videos.
var worthKeeping int64 = 1 << 20

// markFailed ends a download that yt-dlp could not finish; output is what yt-dlp said. A video of which something is there is
// paused instead: that part is worth keeping, and the network may only be gone for a moment.
func (e *Engine) markFailed(state *downloadState, jobID, errMsg, output string) {
	state.mu.Lock()
	loaded := state.continued || (state.workDir != "" && !state.live && state.progress.DownloadedBytes >= worthKeeping)
	state.mu.Unlock()
	paused := loaded && !strings.Contains(output, "Requested format is not available")
	if paused {
		seal(state.workDir, jobID)
	}
	state.mu.Lock()
	state.done = true
	state.err = errMsg
	if paused {
		state.cancelled, state.keep = true, true
	}
	state.mu.Unlock()
	log.Printf("ytdlp: job %s failed (it can continue: %v): %s", jobID, paused, errMsg)
}

// Cleanup removes tracking data for a completed download.
func (e *Engine) Cleanup(jobID string) {
	e.mu.Lock()
	delete(e.downloads, jobID)
	e.mu.Unlock()
}

// Shutdown stops all downloads when GoDownloader ends. Their unfinished files are kept for the next start, except those of a
// live stream.
func (e *Engine) Shutdown() {
	e.mu.Lock()
	states := e.downloads
	e.downloads = make(map[string]*downloadState)
	e.mu.Unlock()

	for _, state := range states {
		state.mu.Lock()
		state.keep = !state.live
		state.mu.Unlock()
		state.stop()
	}
	deadline := time.After(stopWait)
	for id, state := range states {
		if state.finished == nil {
			continue
		}
		select {
		case <-state.finished:
		case <-deadline:
			log.Printf("ytdlp: job %s did not end in time; its files are not secured", id)
			return
		}
	}
}

// buildFormatSelector constructs a yt-dlp format selector string based on job media metadata.
// For video-only formats, it automatically pairs the selected video format ID with +bestaudio/best
// so that FFmpeg merges both streams into the final output.
func buildFormatSelector(j *job.Job) string {
	if j == nil || j.MediaInfo == nil || j.MediaInfo.SelectedFmt == "" {
		return "bestvideo+bestaudio/best"
	}

	var targetFmt *job.MediaFormat
	for i := range j.MediaInfo.Formats {
		if j.MediaInfo.Formats[i].FormatID == j.MediaInfo.SelectedFmt {
			targetFmt = &j.MediaInfo.Formats[i]
			break
		}
	}

	if targetFmt == nil {
		return j.MediaInfo.SelectedFmt
	}

	hasVideo := targetFmt.VCodec != "" && targetFmt.VCodec != "none"
	hasAudio := targetFmt.ACodec != "" && targetFmt.ACodec != "none"

	if hasVideo && !hasAudio {
		return j.MediaInfo.SelectedFmt + "+bestaudio/best"
	}

	return j.MediaInfo.SelectedFmt
}

// RequiresFFmpeg returns true if the media job configuration may invoke FFmpeg during downloading or post-processing.
// For V0.9.1, all yt-dlp media downloads conservatively reserve an FFmpeg permit because yt-dlp may invoke FFmpeg
// for muxing, remuxing, metadata embedding, fixups, or container formatting.
func RequiresFFmpeg(j *job.Job) bool {
	if j == nil || j.Type != job.TypeMedia {
		return false
	}
	return true
}
