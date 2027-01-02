package aria2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"downloader/internal/settings"
)

// UnavailableError reports that the aria2 daemon could not serve a request at all: it is unreachable, did not
// answer in time, or rejected GoDownloader's RPC secret. No download was attempted, so the work is not at fault;
// the scheduler keeps such work queued and retries later instead of failing it (OBS-1). Messages never contain
// the secret.
type UnavailableError struct {
	Msg string
	Err error
}

func (e *UnavailableError) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Summary is the user-facing reason without the low-level transport error.
func (e *UnavailableError) Summary() string { return e.Msg }

// EngineUnavailable marks the error for the job scheduler's engine-hold policy.
func (e *UnavailableError) EngineUnavailable() bool { return true }

// ErrRPCUnauthorized is returned when the aria2 daemon rejects the configured RPC secret (JSON-RPC error 1,
// "Unauthorized"). The message is actionable and never contains the secret.
var ErrRPCUnauthorized error = &UnavailableError{Msg: "aria2 rejected GoDownloader's RPC secret; make sure ARIA2_SECRET matches the aria2 daemon's --rpc-secret"}

// Client communicates with aria2c via JSON-RPC.
type Client struct {
	rpcURL     string
	secret     string
	httpClient *http.Client
	idSeq      atomic.Int64

	lastContact atomic.Pointer[settings.EngineContact]
}

type rpcRequest struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      string        `json:"id"`
	Method  string        `json:"method"`
	Params  []interface{} `json:"params"`
}

type rpcResponse struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// StatusInfo holds the raw aria2 status response fields.
type StatusInfo struct {
	GID             string     `json:"gid"`
	Status          string     `json:"status"`
	TotalLength     string     `json:"totalLength"`
	CompletedLength string     `json:"completedLength"`
	DownloadSpeed   string     `json:"downloadSpeed"`
	ErrorCode       string     `json:"errorCode,omitempty"`
	ErrorMessage    string     `json:"errorMessage,omitempty"`
	Files           []FileInfo `json:"files,omitempty"`
}

// FileInfo holds file information from aria2.
type FileInfo struct {
	Path string    `json:"path"`
	URIs []URIInfo `json:"uris"`
}

// URIInfo holds URI information from aria2.
type URIInfo struct {
	URI    string `json:"uri"`
	Status string `json:"status"`
}

// NewClient creates a new aria2 JSON-RPC client.
// unknownDownloadError says that aria2 does not have the download. It forgets all of them when it is restarted without a
// session file.
type unknownDownloadError struct{ error }

func isUnknownDownload(err error) bool {
	var unknown unknownDownloadError
	return errors.As(err, &unknown)
}

func NewClient(rpcURL, secret string) *Client {
	return &Client{
		rpcURL: rpcURL,
		secret: secret,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

func (c *Client) call(method string, params ...interface{}) (json.RawMessage, error) {
	ready := false
	defer func() { c.lastContact.Store(&settings.EngineContact{Ready: ready, CheckedAt: time.Now()}) }()
	id := fmt.Sprintf("dm-%d", c.idSeq.Add(1))

	allParams := make([]interface{}, 0, len(params)+1)
	if c.secret != "" {
		allParams = append(allParams, "token:"+c.secret)
	}
	allParams = append(allParams, params...)

	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  allParams,
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	resp, err := c.httpClient.Post(c.rpcURL, "application/json", bytes.NewReader(body))
	if err != nil {
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, &UnavailableError{Msg: fmt.Sprintf("aria2 did not respond at %s in time (the daemon may be busy or paused)", c.rpcURL), Err: err}
		}
		return nil, &UnavailableError{Msg: fmt.Sprintf("aria2 is not reachable at %s (is the aria2 daemon running?)", c.rpcURL), Err: err}
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var rpcResp rpcResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if rpcResp.Error != nil {
		if rpcResp.Error.Code == 1 && strings.EqualFold(strings.TrimSpace(rpcResp.Error.Message), "Unauthorized") {
			return nil, ErrRPCUnauthorized
		}
		ready = true
		err := fmt.Errorf("aria2 error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
		if m := rpcResp.Error.Message; strings.Contains(m, "GID") && strings.Contains(m, "not found") {
			return nil, unknownDownloadError{err}
		}
		return nil, err
	}

	ready = true
	return rpcResp.Result, nil
}

// AddURI sends a download request to aria2 and returns the GID.
func (c *Client) AddURI(uri string, dir string) (string, error) {
	return c.AddURIWithOptions(uri, map[string]any{"dir": dir})
}

// AddURIWithOptions sends a download request to aria2 with custom options and returns the GID.
func (c *Client) AddURIWithOptions(uri string, opts map[string]any) (string, error) {
	uris := []string{uri}
	if opts == nil {
		opts = make(map[string]any)
	}

	result, err := c.call("aria2.addUri", uris, opts)
	if err != nil {
		return "", err
	}

	var gid string
	if err := json.Unmarshal(result, &gid); err != nil {
		return "", fmt.Errorf("unmarshal gid: %w", err)
	}

	return gid, nil
}

func (c *Client) ChangeOption(gid string, opts map[string]any) error {
	_, err := c.call("aria2.changeOption", gid, opts)
	return err
}

func (c *Client) GetOption(gid string) (map[string]string, error) {
	result, err := c.call("aria2.getOption", gid)
	if err != nil {
		return nil, err
	}
	var options map[string]string
	if err := json.Unmarshal(result, &options); err != nil {
		return nil, fmt.Errorf("unmarshal options: %w", err)
	}
	return options, nil
}

func (c *Client) ChangeGlobalOption(opts map[string]any) error {
	_, err := c.call("aria2.changeGlobalOption", opts)
	return err
}

func (c *Client) GetGlobalOption() (map[string]string, error) {
	result, err := c.call("aria2.getGlobalOption")
	if err != nil {
		return nil, err
	}
	var options map[string]string
	if err := json.Unmarshal(result, &options); err != nil {
		return nil, fmt.Errorf("unmarshal global options: %w", err)
	}
	return options, nil
}

// TellStatus retrieves the status of a download by its GID.
func (c *Client) TellStatus(gid string) (*StatusInfo, error) {
	result, err := c.call("aria2.tellStatus", gid)
	if err != nil {
		return nil, err
	}

	var info StatusInfo
	if err := json.Unmarshal(result, &info); err != nil {
		return nil, fmt.Errorf("unmarshal status: %w", err)
	}

	return &info, nil
}

// Remove cancels a download.
func (c *Client) Remove(gid string) error {
	_, err := c.call("aria2.remove", gid)
	return err
}

// ForceRemove force-cancels a download.
func (c *Client) ForceRemove(gid string) error {
	_, err := c.call("aria2.forceRemove", gid)
	return err
}

// Pause pauses an active download.
func (c *Client) Pause(gid string) error {
	_, err := c.call("aria2.pause", gid)
	return err
}

// Unpause resumes a paused download.
func (c *Client) Unpause(gid string) error {
	_, err := c.call("aria2.unpause", gid)
	return err
}

// TellActive returns status of all active downloads.
func (c *Client) TellActive() ([]StatusInfo, error) {
	result, err := c.call("aria2.tellActive")
	if err != nil {
		return nil, err
	}
	var infos []StatusInfo
	if err := json.Unmarshal(result, &infos); err != nil {
		return nil, fmt.Errorf("unmarshal active list: %w", err)
	}
	return infos, nil
}

// TellWaiting returns status of waiting downloads.
func (c *Client) TellWaiting(offset, num int) ([]StatusInfo, error) {
	result, err := c.call("aria2.tellWaiting", offset, num)
	if err != nil {
		return nil, err
	}
	var infos []StatusInfo
	if err := json.Unmarshal(result, &infos); err != nil {
		return nil, fmt.Errorf("unmarshal waiting list: %w", err)
	}
	return infos, nil
}

// TellStopped returns status of stopped downloads.
func (c *Client) TellStopped(offset, num int) ([]StatusInfo, error) {
	result, err := c.call("aria2.tellStopped", offset, num)
	if err != nil {
		return nil, err
	}
	var infos []StatusInfo
	if err := json.Unmarshal(result, &infos); err != nil {
		return nil, fmt.Errorf("unmarshal stopped list: %w", err)
	}
	return infos, nil
}

// ParseInt64 converts aria2 string numbers to int64.
func ParseInt64(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}
