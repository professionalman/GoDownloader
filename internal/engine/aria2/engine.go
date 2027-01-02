package aria2

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"downloader/internal/engine"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
)

var _ job.IEngine = (*Aria2Engine)(nil)

// Aria2Engine implements the engine.IEngine interface using aria2c.
type Aria2Engine struct {
	client *Client
}

// NewEngine creates a new aria2 engine.
func NewEngine(rpcURL, secret string) *Aria2Engine {
	return &Aria2Engine{
		client: NewClient(rpcURL, secret),
	}
}

// LastContact tells whether aria2 accepted the last request, nil when there was none yet. It does not ask aria2.
func (e *Aria2Engine) LastContact() *settings.EngineContact {
	return e.client.lastContact.Load()
}

func (e *Aria2Engine) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{
		Pause: true, Resume: true, Cancel: true, Retry: true,
		GlobalDownloadLimit: true, PerJobDownloadLimit: true,
		Proxy: true, UserAgent: true, CustomHeaders: true, RetryPolicy: true,
		TimeoutPolicy: true, Connections: true,
		ProxyProtocols: []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP},
	}
}

// Start begins a new download via aria2.
func (e *Aria2Engine) Start(ctx context.Context, j *job.Job, downloadDir string) (string, error) {
	opts := map[string]any{
		"dir": downloadDir,
	}

	switch j.ConflictPolicy {
	case job.ConflictPolicyOverwrite:
		opts["auto-file-renaming"] = "false"
		opts["allow-overwrite"] = "true"
	case job.ConflictPolicyFail:
		opts["auto-file-renaming"] = "false"
		opts["allow-overwrite"] = "false"
	case job.ConflictPolicyRename, job.ConflictPolicyEngineManaged, "":
		opts["auto-file-renaming"] = "true"
		opts["allow-overwrite"] = "false"
	}

	if name := j.NetworkPolicy.FileName; name != "" {
		opts["out"] = name // the browser has looked at the name that the server tells, too
	}

	runtime := j.RuntimeNetworkPolicy()
	if runtime == nil {
		runtime = &networkpolicy.RuntimePolicy{Policy: j.NetworkPolicy}
	}
	applyAria2Policy(opts, runtime)

	gid, err := e.client.AddURIWithOptions(j.Source, opts)
	if err != nil {
		return "", fmt.Errorf("aria2 addUri failed: %w", err)
	}
	return gid, nil
}

func applyAria2Policy(opts map[string]any, runtime *networkpolicy.RuntimePolicy) {
	p := runtime.Policy
	if p.DownloadLimitBytesPerSecond > 0 {
		opts["max-download-limit"] = strconv.FormatInt(p.DownloadLimitBytesPerSecond, 10)
	}
	if p.DirectConnections != nil {
		opts["split"] = strconv.Itoa(p.DirectConnections.Split)
		opts["max-connection-per-server"] = strconv.Itoa(p.DirectConnections.MaxConnectionsPerServer)
		opts["min-split-size"] = strconv.FormatInt(p.DirectConnections.MinSplitSizeBytes, 10)
	}
	switch p.Proxy.Mode {
	case networkpolicy.ProxyModeDisabled:
		opts["all-proxy"] = ""
	case networkpolicy.ProxyModeCustom:
		opts["all-proxy"] = "http://" + p.Proxy.Address()
		if p.Proxy.Username != "" {
			opts["all-proxy-user"] = p.Proxy.Username
		}
		if runtime.ProxyPassword != "" {
			opts["all-proxy-passwd"] = runtime.ProxyPassword
		}
		if len(p.Proxy.NoProxy) > 0 {
			opts["no-proxy"] = strings.Join(p.Proxy.NoProxy, ",")
		}
	}
	if p.UserAgent != "" {
		opts["user-agent"] = p.UserAgent
	}
	headers := make([]string, 0, len(p.HTTPHeaders))
	for _, h := range p.HTTPHeaders {
		value := h.Value
		if h.Sensitive {
			value = runtime.HeaderValues[strings.ToLower(h.Name)]
		}
		if value != "" {
			headers = append(headers, h.Name+": "+value)
		}
	}
	if len(headers) > 0 {
		opts["header"] = headers
	}
	if p.RetryPolicy.MaxAttempts > 0 {
		opts["max-tries"] = strconv.Itoa(p.RetryPolicy.MaxAttempts)
	}
	if p.RetryPolicy.RetryWaitSeconds > 0 {
		opts["retry-wait"] = strconv.Itoa(p.RetryPolicy.RetryWaitSeconds)
	}
	if p.TimeoutPolicy.ConnectTimeoutSeconds > 0 {
		opts["connect-timeout"] = strconv.Itoa(p.TimeoutPolicy.ConnectTimeoutSeconds)
	}
	if p.TimeoutPolicy.RequestTimeoutSeconds > 0 {
		opts["timeout"] = strconv.Itoa(p.TimeoutPolicy.RequestTimeoutSeconds)
	}
}

func (e *Aria2Engine) SetGlobalDownloadLimit(_ context.Context, bytesPerSecond int64) error {
	return e.client.ChangeGlobalOption(map[string]any{"max-overall-download-limit": strconv.FormatInt(bytesPerSecond, 10)})
}

func (e *Aria2Engine) GetGlobalDownloadLimit(_ context.Context) (int64, error) {
	options, err := e.client.GetGlobalOption()
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(options["max-overall-download-limit"], 10, 64)
}

func (e *Aria2Engine) SetDownloadLimit(_ context.Context, j *job.Job, bytesPerSecond int64) error {
	if j.EngineID == "" {
		return fmt.Errorf("no engine ID for job %s", j.ID)
	}
	return e.client.ChangeOption(j.EngineID, map[string]any{"max-download-limit": strconv.FormatInt(bytesPerSecond, 10)})
}

func (e *Aria2Engine) GetDownloadLimit(_ context.Context, j *job.Job) (int64, error) {
	if j.EngineID == "" {
		return 0, fmt.Errorf("no engine ID for job %s", j.ID)
	}
	options, err := e.client.GetOption(j.EngineID)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(options["max-download-limit"], 10, 64)
}

// Pause pauses an active aria2 download.
func (e *Aria2Engine) Pause(ctx context.Context, j *job.Job) error {
	if j.EngineID == "" {
		return fmt.Errorf("no engine ID for job %s", j.ID)
	}
	if err := e.client.Pause(j.EngineID); err != nil {
		return fmt.Errorf("aria2 pause failed: %w", err)
	}
	return nil
}

// changeableOptions are the options of applyAria2Policy that aria2 gives a paused download other values for.
var changeableOptions = []string{"all-proxy", "all-proxy-user", "all-proxy-passwd", "no-proxy", "user-agent", "split", "max-connection-per-server",
	"min-split-size", "max-tries", "retry-wait", "connect-timeout", "timeout"}

// updateNetworkOptions gives a paused download the network settings of runtime. aria2 keeps the options that a download was
// started with, so whatever runtime leaves open is set back to the value that a new download would get.
func (e *Aria2Engine) updateNetworkOptions(gid string, runtime *networkpolicy.RuntimePolicy) error {
	defaults, err := e.client.GetGlobalOption()
	if err != nil {
		return err
	}
	opts := map[string]any{
		// One header per line. An empty one replaces the earlier headers; an empty list would keep them.
		"header":             strings.Split(strings.TrimRight(defaults["header"], "\n"), "\n"),
		"max-download-limit": "0",
	}
	for _, name := range changeableOptions {
		if value, known := defaults[name]; known || strings.HasSuffix(name, "-proxy") || strings.HasPrefix(name, "all-proxy") {
			opts[name] = value
		}
	}
	applyAria2Policy(opts, runtime)
	return e.client.ChangeOption(gid, opts)
}

// Resume resumes a paused aria2 download with the network settings it has now.
func (e *Aria2Engine) Resume(ctx context.Context, j *job.Job) error {
	if j.EngineID == "" {
		return fmt.Errorf("no engine ID for job %s", j.ID)
	}
	if runtime := j.RuntimeNetworkPolicy(); runtime != nil {
		if err := e.updateNetworkOptions(j.EngineID, runtime); isUnknownDownload(err) {
			return e.startAgain(ctx, j)
		} else if err != nil {
			return fmt.Errorf("aria2 did not accept the current network settings: %w", err)
		}
	}
	if err := e.client.Unpause(j.EngineID); isUnknownDownload(err) {
		return e.startAgain(ctx, j)
	} else if err != nil {
		return fmt.Errorf("aria2 unpause failed: %w", err)
	}
	return nil
}

// startAgain gives aria2 a download that it has forgotten. It continues with what is in the folder.
func (e *Aria2Engine) startAgain(ctx context.Context, j *job.Job) error {
	dir := j.WorkDir
	if dir == "" {
		dir = j.DestinationDir // a job from before the work folders
	}
	gid, err := e.Start(ctx, j, dir)
	if err != nil {
		return err
	}
	j.EngineID = gid
	return nil
}

// Cancel cancels an aria2 download. One that aria2 does not have is as good as cancelled.
func (e *Aria2Engine) Cancel(ctx context.Context, j *job.Job) error {
	if j.EngineID == "" {
		return fmt.Errorf("no engine ID for job %s", j.ID)
	}
	if err := e.client.ForceRemove(j.EngineID); err != nil && !isUnknownDownload(err) {
		return fmt.Errorf("aria2 cancel failed: %w", err)
	}
	return nil
}

// Status retrieves the current status of an aria2 download.
func (e *Aria2Engine) Status(ctx context.Context, j *job.Job) (*engine.EngineStatus, error) {
	if j.EngineID == "" {
		return nil, fmt.Errorf("no engine ID for job %s", j.ID)
	}

	info, err := e.client.TellStatus(j.EngineID)
	if err != nil {
		return nil, fmt.Errorf("aria2 tellStatus failed: %w", err)
	}

	status := mapAria2Status(info.Status)

	totalBytes := ParseInt64(info.TotalLength)
	completedBytes := ParseInt64(info.CompletedLength)
	speed := ParseInt64(info.DownloadSpeed)
	if status != job.StatusCompleted && totalBytes == 0 && completedBytes == 0 {
		// A task that the server has not answered yet does not know the part that an earlier task left on the disk.
		totalBytes, completedBytes = j.TotalBytes, j.CompletedBytes
	}

	var progress float64
	if totalBytes > 0 {
		progress = float64(completedBytes) / float64(totalBytes) * 100
	}

	var etaSeconds int64
	if speed > 0 && totalBytes > 0 {
		remaining := totalBytes - completedBytes
		if remaining > 0 {
			etaSeconds = remaining / speed
		}
	}

	var errorMsg string
	if status == job.StatusFailed {
		errorMsg = normalizeError(info.ErrorCode, info.ErrorMessage)
	}

	var fileName string
	var outputPath string
	if len(info.Files) > 0 && info.Files[0].Path != "" {
		outputPath = info.Files[0].Path
		fileName = filepath.Base(info.Files[0].Path)
	}

	return &engine.EngineStatus{
		Status:              status,
		TotalBytes:          totalBytes,
		CompletedBytes:      completedBytes,
		SpeedBytesPerSecond: speed,
		ETASeconds:          etaSeconds,
		Progress:            progress,
		Error:               errorMsg,
		FileName:            fileName,
		OutputPath:          outputPath,
	}, nil
}
