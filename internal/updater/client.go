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
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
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
	Key          ed25519.PublicKey
	HTTP         *http.Client
	AllowedHosts map[string]bool
	RequireHTTPS bool
}

// testReleaseAPI points update checks at a local release server. Only test builds set it, with
// -ldflags "-X downloader/internal/updater.testReleaseAPI=http://127.0.0.1:<port>"; release builds use GitHub over
// HTTPS. Manifests must still be signed by the built-in key.
var testReleaseAPI = ""

// NewClient returns a client for the default repository and key.
func NewClient(key ed25519.PublicKey) *Client {
	c := &Client{
		Repository:   DefaultRepository,
		APIBase:      "https://api.github.com",
		Key:          key,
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
			Proxy:                 http.ProxyFromEnvironment,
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

// Latest returns the newest release whose manifest is validly signed, or nil when none is newer than current.
// Releases without a valid signature are ignored (and reported only when no valid release exists at all).
func (c *Client) Latest(ctx context.Context, current Version) (*Available, error) {
	var releases []ghRelease
	if err := c.getJSON(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=20", c.APIBase, c.Repository), &releases); err != nil {
		return nil, err
	}
	var best *Available
	var bestVersion Version
	var lastErr error
	validFound := false
	for _, rel := range releases {
		if rel.Draft {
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
		data, err := c.download(ctx, *manifestAsset, maxSmallAsset)
		if err != nil {
			lastErr = err
			continue
		}
		sig, err := c.download(ctx, *sigAsset, maxSmallAsset)
		if err != nil {
			lastErr = err
			continue
		}
		m, err := VerifyManifest(data, sig, c.Key)
		if err != nil {
			lastErr = fmt.Errorf("release %s: %w", rel.TagName, err)
			continue
		}
		validFound = true
		inst, ok := assets[m.Installer.Name]
		if !ok || inst.Size != m.Installer.Size {
			lastErr = fmt.Errorf("release %s: installer asset missing or of the wrong size", rel.TagName)
			continue
		}
		v, _ := ParseVersion(m.Version)
		if v.Compare(current) <= 0 {
			continue
		}
		if best == nil || v.Compare(bestVersion) > 0 {
			best, bestVersion = &Available{Manifest: *m, installer: inst}, v
		}
	}
	if best == nil && !validFound && lastErr != nil && errors.Is(lastErr, ErrBadSignature) {
		return nil, lastErr
	}
	return best, nil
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
			return "", fmt.Errorf("installer download interrupted: %w", rerr)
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
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach GitHub: %w", sanitize(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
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
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not download %s: %w", a.Name, sanitize(err))
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("downloading %s: server answered %d", a.Name, resp.StatusCode)
	}
	return resp, nil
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
		return nil, err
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
