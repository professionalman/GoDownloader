package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"downloader/internal/buildinfo"
	"downloader/internal/storage"
	"downloader/internal/sysproxy"
)

// DefaultRepository is where releases are published.
const DefaultRepository = "professionalman/GoDownloader"

var defaultAllowedHosts = map[string]bool{
	"api.github.com":                       true,
	"github.com":                           true,
	"objects.githubusercontent.com":        true,
	"release-assets.githubusercontent.com": true,
}

// Client finds and downloads signed releases on GitHub. Only HTTPS requests to GitHub's API and release hosts are
// made; credentials never leave the process (there are none).
type Client struct {
	Repository   string
	APIBase      string
	Keys         []ed25519.PublicKey // a manifest signed by any of them is valid
	Channel      string              // channel of the running copy; a stable one is offered stable releases only
	HTTP         *http.Client
	AllowedHosts map[string]bool
	RequireHTTPS bool
}

// testReleaseAPI points update checks at a local release server. Only test builds set it, with
// -ldflags "-X downloader/internal/updater.testReleaseAPI=http://127.0.0.1:<port>"; release builds use GitHub over
// HTTPS. Manifests must still be signed by a built-in key.
var testReleaseAPI = ""

// NewClient returns a client for the default repository, for the channel of the running build.
func NewClient(keys []ed25519.PublicKey) *Client {
	c := &Client{
		Repository:   DefaultRepository,
		APIBase:      "https://api.github.com",
		Keys:         keys,
		Channel:      buildinfo.Channel,
		AllowedHosts: defaultAllowedHosts,
		RequireHTTPS: true,
	}
	if testReleaseAPI != "" {
		if u, err := url.Parse(testReleaseAPI); err == nil {
			c.APIBase, c.RequireHTTPS, c.AllowedHosts = testReleaseAPI, false, map[string]bool{u.Hostname(): true}
		}
	}
	c.HTTP = &http.Client{
		Transport: &http.Transport{
			Proxy:                 sysproxy.Proxy,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return errors.New("too many redirects")
			}
			return c.checkURL(req.URL)
		},
	}
	return c
}

func (c *Client) checkURL(u *url.URL) error {
	if c.RequireHTTPS && u.Scheme != "https" {
		return fmt.Errorf("refusing non-HTTPS update request to %s", u.Hostname())
	}
	if !c.AllowedHosts[u.Hostname()] {
		return fmt.Errorf("%s is not an allowed update host", u.Hostname())
	}
	return nil
}

type ghAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url"` // API URL; download with Accept: application/octet-stream
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Draft   bool      `json:"draft"`
	Assets  []ghAsset `json:"assets"`
}

// Available is a verified newer release.
type Available struct {
	Manifest  Manifest
	installer ghAsset
}

// Latest returns the newest release for this copy whose manifest is validly signed, or nil when none is newer than
// current. A release that is badly signed or incomplete is skipped. When GitHub does not answer a request, the result is
// an error and never "none", unless a newer release was found anyway.
func (c *Client) Latest(ctx context.Context, current Version) (*Available, error) {
	var releases []ghRelease
	if err := c.getJSON(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=50", c.APIBase, c.Repository), &releases); err != nil {
		return nil, err
	}
	var best *Available
	newest := current
	var failed error
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		// GitHub allows few requests per hour, so nothing is downloaded for a release that cannot be newer.
		if tag, err := ParseVersion(rel.TagName); err == nil && tag.Compare(newest) <= 0 {
			continue
		}
		var manifestAsset, sigAsset *ghAsset
		assets := map[string]ghAsset{}
		for i := range rel.Assets {
			a := rel.Assets[i]
			assets[a.Name] = a
			switch a.Name {
			case ManifestAsset:
				manifestAsset = &rel.Assets[i]
			case SignatureAsset:
				sigAsset = &rel.Assets[i]
			}
		}
		if manifestAsset == nil || sigAsset == nil {
			continue
		}
		m, err := c.manifest(ctx, *manifestAsset, *sigAsset)
		var request *requestError
		if errors.As(err, &request) {
			failed = err
			continue
		}
		if err != nil {
			log.Printf("update check: release %s skipped: %v", rel.TagName, err)
			continue
		}
		if c.Channel == ChannelStable && m.Channel != ChannelStable {
			continue
		}
		inst, ok := assets[m.Installer.Name]
		if !ok || inst.Size != m.Installer.Size {
			log.Printf("update check: release %s skipped: installer missing or of the wrong size", rel.TagName)
			continue
		}
		if v, _ := ParseVersion(m.Version); v.Compare(newest) > 0 {
			best, newest = &Available{Manifest: *m, installer: inst}, v
		}
	}
	if best == nil && failed != nil {
		return nil, failed
	}
	return best, nil
}

// manifest downloads and verifies the manifest of one release.
func (c *Client) manifest(ctx context.Context, manifest, signature ghAsset) (*Manifest, error) {
	data, err := c.download(ctx, manifest, maxSmallAsset)
	if err != nil {
		return nil, err
	}
	sig, err := c.download(ctx, signature, maxSmallAsset)
	if err != nil {
		return nil, err
	}
	return VerifyManifest(data, sig, c.Keys)
}

// Download saves the installer into dir and verifies its size and SHA-256 before returning its path. A partial file
// never carries the final name. progress, when non-nil, receives (done, total).
func (c *Client) Download(ctx context.Context, av *Available, dir string, progress func(done, total int64)) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	final := filepath.Join(dir, av.Manifest.Installer.Name)
	if ok, _ := fileMatches(final, av.Manifest.Installer); ok {
		return final, nil
	}
	resp, err := c.open(ctx, av.installer)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	partial := final + ".partial"
	f, err := os.Create(partial)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	want := av.Manifest.Installer.Size
	var done int64
	buf := make([]byte, 256<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if done+int64(n) > want {
				f.Close()
				os.Remove(partial)
				return "", errors.New("the installer is larger than the signed manifest says")
			}
			if _, err := f.Write(buf[:n]); err != nil {
				f.Close()
				os.Remove(partial)
				return "", err
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil {
				progress(done, want)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			os.Remove(partial)
			return "", unreachable(rerr)
		}
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(partial)
		return "", err
	}
	f.Close()
	if done != want || hex.EncodeToString(h.Sum(nil)) != av.Manifest.Installer.SHA256 {
		os.Remove(partial)
		return "", errors.New("the downloaded installer does not match the signed manifest")
	}
	if err := os.Rename(partial, final); err != nil {
		return "", err
	}
	return final, nil
}

func fileMatches(path string, inst Installer) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return false, err
	}
	return n == inst.Size && hex.EncodeToString(h.Sum(nil)) == inst.SHA256, nil
}

func (c *Client) getJSON(ctx context.Context, rawURL string, v any) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if err := c.checkURL(u); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "GoDownloader-Updater")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseList))
	if err != nil {
		return unreachable(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return &requestError{reason: badAnswer, cause: err}
	}
	return nil
}

func (c *Client) open(ctx context.Context, a ghAsset) (*http.Response, error) {
	u, err := url.Parse(a.URL)
	if err != nil {
		return nil, err
	}
	if err := c.checkURL(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "GoDownloader-Updater")
	return c.do(req)
}

// do sends req and returns the response when it is a success; every failure is a *requestError.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, unreachable(err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	resp.Body.Close()
	failed := &requestError{reason: badAnswer, cause: fmt.Errorf("%s answered %s", resp.Request.URL.Host, resp.Status)}
	if isRateLimited(resp) {
		failed.limited, failed.retryAt = true, rateLimitReset(resp)
	}
	return nil, failed
}

const (
	noConnection = "GitHub could not be reached"
	badAnswer    = "GitHub did not answer as expected"
)

// requestError is a request to GitHub that failed because of the network or the server. reason is for the user, cause
// for the log.
type requestError struct {
	reason  string
	limited bool   // GitHub refuses requests from this network for a while
	retryAt string // local time at which that ends ("" = unknown)
	cause   error
}

func (e *requestError) Error() string { return e.reason + ": " + e.cause.Error() }
func (e *requestError) Unwrap() error { return e.cause }

func unreachable(err error) error {
	return &requestError{reason: noConnection, cause: sanitize(err)}
}

// userText tells the user that what (for example "Could not check for updates") happened, why, and what comes next.
func userText(what string, err error, next string) string {
	var request *requestError
	if !errors.As(err, &request) {
		if space := storage.UserText(err); space != "" {
			return what + ". " + space + " Free some space and try again."
		}
		if isDiskFull(err) {
			next = "Free some space and try again."
		}
		return what + ": " + cause(err) + ". " + next
	}
	if !request.limited {
		return what + ": " + request.reason + ". " + next
	}
	if request.retryAt == "" {
		return "GitHub limits update checks per network. Try again later."
	}
	return "GitHub limits update checks per network. Try again after " + request.retryAt + "."
}

// cause returns why a local operation failed, without the path that system errors carry and without a full stop.
func cause(err error) string {
	var system syscall.Errno
	if errors.As(err, &system) {
		err = system
	}
	return strings.TrimSuffix(err.Error(), ".")
}

func isDiskFull(err error) bool {
	const errorHandleDiskFull, errorDiskFull = 39, 112
	var system syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &system) && (system == errorHandleDiskFull || system == errorDiskFull)
}

// isRateLimited recognises GitHub's hourly limit (no requests remaining) and its short-term limit (Retry-After).
func isRateLimited(resp *http.Response) bool {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return false
	}
	return resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""
}

// rateLimitReset returns the local time at which the limit ends, or "".
func rateLimitReset(resp *http.Response) string {
	if sec, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && sec > 0 {
		return time.Now().Add(time.Duration(sec) * time.Second).Format("15:04")
	}
	if sec, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && sec > 0 {
		return time.Unix(sec, 0).Format("15:04")
	}
	return ""
}

func (c *Client) download(ctx context.Context, a ghAsset, limit int64) ([]byte, error) {
	if a.Size > limit {
		return nil, fmt.Errorf("%s is too large", a.Name)
	}
	resp, err := c.open(ctx, a)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, unreachable(err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is too large", a.Name)
	}
	return data, nil
}

// sanitize drops URLs (signed CDN links carry tokens) from transport errors.
func sanitize(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s %s: %w", ue.Op, hostOnly(ue.URL), ue.Err)
	}
	return err
}

func hostOnly(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Host
	}
	return "(url)"
}
