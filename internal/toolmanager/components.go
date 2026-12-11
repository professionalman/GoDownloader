package toolmanager

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Managed media components (FFmpeg + FFprobe, Deno). Like managed yt-dlp they are downloaded only when the user asks,
// from one pinned official GitHub source, checked against that release's published SHA-256, extracted into a folder
// of their own under <data>/bin/<component>/, proven to run, and only then activated through an atomically written
// active.json. The previous version is kept; a failed install leaves the active one untouched. The media engine
// resolves them at startup, so a newly installed component is used after a restart.
//
// Provenance: the checksums come from the same GitHub release as the archive (integrity in transit and at rest, pinned
// publisher and host). Unlike yt-dlp, these publishers do not sign their checksum files.

// Component names.
const (
	ComponentFFmpeg = "ffmpeg"
	ComponentDeno   = "deno"
)

const (
	maxComponentArchive  = 512 << 20
	maxComponentFile     = 400 << 20
	componentDownloadMax = 45 * time.Minute
)

// componentFile is one file taken from the archive.
type componentFile struct {
	suffix string // slash path the archive entry must end with ("/bin/ffmpeg.exe")
	name   string // file name in the component folder
	probe  []string
	prefix string // lower-case start of the probe's output
}

type componentSpec struct {
	name    string
	display string
	repo    string
	listAPI string // releases API path
	pick    func(releases []githubReleaseJSON) (tag, archive, sums string, version string, ok bool)
	sumOf   func(sums []byte, archive string) (string, error)
	files   []componentFile
}

var ffmpegArchive = regexp.MustCompile(`^ffmpeg-n(\d+)\.(\d+)(?:\.\d+)?-[0-9A-Za-z.\-]*-win64-gpl-\d+\.\d+\.zip$`)

// ffmpegSpec: the newest dated (immutable) "autobuild-..." release of FFmpeg-Builds, highest stable branch, GPL.
var ffmpegSpec = componentSpec{
	name: ComponentFFmpeg, display: "FFmpeg", repo: "FFmpeg-Builds/FFmpeg-Builds",
	listAPI: "/repos/FFmpeg-Builds/FFmpeg-Builds/releases?per_page=10",
	pick: func(releases []githubReleaseJSON) (string, string, string, string, bool) {
		for _, r := range releases {
			if r.Draft || !strings.HasPrefix(r.TagName, "autobuild-") {
				continue
			}
			best, bestMajor, bestMinor, sums := "", -1, -1, ""
			for _, a := range r.Assets {
				if a.Name == "checksums.sha256" {
					sums = a.Name
				}
				m := ffmpegArchive.FindStringSubmatch(a.Name)
				if m == nil {
					continue
				}
				major, _ := strconv.Atoi(m[1])
				minor, _ := strconv.Atoi(m[2])
				if major > bestMajor || (major == bestMajor && minor > bestMinor) {
					best, bestMajor, bestMinor = a.Name, major, minor
				}
			}
			if best != "" && sums != "" {
				ver := strings.TrimSuffix(strings.TrimPrefix(best, "ffmpeg-n"), ".zip")
				if i := strings.Index(ver, "-win64"); i > 0 {
					ver = ver[:i]
				}
				return r.TagName, best, sums, ver, true
			}
		}
		return "", "", "", "", false
	},
	sumOf: func(sums []byte, archive string) (string, error) {
		for _, line := range strings.Split(strings.ReplaceAll(string(sums), "\r\n", "\n"), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && strings.TrimPrefix(f[1], "*") == archive {
				return strings.ToLower(f[0]), nil
			}
		}
		return "", fmt.Errorf("%w: %s is not listed in checksums.sha256", ErrInvalidRelease, archive)
	},
	files: []componentFile{
		{suffix: "/bin/ffmpeg.exe", name: "ffmpeg.exe", probe: []string{"-version"}, prefix: "ffmpeg version"},
		{suffix: "/bin/ffprobe.exe", name: "ffprobe.exe", probe: []string{"-version"}, prefix: "ffprobe version"},
	},
}

var denoHashLine = regexp.MustCompile(`(?im)^\s*Hash\s*:\s*([0-9a-f]{64})\s*$|^([0-9a-f]{64})\b`)

// denoSpec: the latest stable release of Deno; its .sha256sum file is PowerShell Get-FileHash output.
var denoSpec = componentSpec{
	name: ComponentDeno, display: "Deno", repo: "denoland/deno",
	listAPI: "/repos/denoland/deno/releases?per_page=5",
	pick: func(releases []githubReleaseJSON) (string, string, string, string, bool) {
		for _, r := range releases {
			if r.Draft || r.Prerelease {
				continue
			}
			var archive, sums string
			for _, a := range r.Assets {
				switch a.Name {
				case "deno-x86_64-pc-windows-msvc.zip":
					archive = a.Name
				case "deno-x86_64-pc-windows-msvc.zip.sha256sum":
					sums = a.Name
				}
			}
			if archive != "" && sums != "" {
				return r.TagName, archive, sums, strings.TrimPrefix(r.TagName, "v"), true
			}
		}
		return "", "", "", "", false
	},
	sumOf: func(sums []byte, _ string) (string, error) {
		m := denoHashLine.FindSubmatch(sums)
		if m == nil {
			return "", fmt.Errorf("%w: no SHA-256 in the Deno checksum file", ErrInvalidRelease)
		}
		h := string(m[1])
		if h == "" {
			h = string(m[2])
		}
		return strings.ToLower(h), nil
	},
	files: []componentFile{{suffix: "deno.exe", name: "deno.exe", probe: []string{"--version"}, prefix: "deno "}},
}

func specFor(name string) (*componentSpec, error) {
	switch name {
	case ComponentFFmpeg:
		return &ffmpegSpec, nil
	case ComponentDeno:
		return &denoSpec, nil
	}
	return nil, fmt.Errorf("unknown component %q", name)
}

// componentActive is <data>/bin/<component>/active.json.
type componentActive struct {
	Version       string    `json:"version"`
	Dir           string    `json:"dir"` // folder name inside the component folder
	ArchiveSHA256 string    `json:"archiveSha256"`
	Release       string    `json:"release"`
	InstalledAt   time.Time `json:"installedAt"`
	PreviousDir   string    `json:"previousDir,omitempty"`
}

// ComponentStatus is the path-free status shown in Settings > Dependencies.
type ComponentStatus struct {
	Component   string     `json:"component"`
	Installed   bool       `json:"installed"`
	Version     string     `json:"version,omitempty"`
	InstalledAt *time.Time `json:"installedAt,omitempty"`
	Source      string     `json:"source"` // the publisher, e.g. "github.com/denoland/deno"
	CanInstall  bool       `json:"canInstall"`
	Reason      string     `json:"reason,omitempty"`
}

// ComponentResult is the outcome of an install.
type ComponentResult struct {
	Component       string `json:"component"`
	Version         string `json:"version"`
	Changed         bool   `json:"changed"`
	RestartRequired bool   `json:"restartRequired"`
}

var componentLocks sync.Map // component name -> *sync.Mutex

func (m *Manager) componentDir(name string) string { return filepath.Join(m.ManagedDir(), name) }

func (m *Manager) readActive(name string) (*componentActive, error) {
	data, err := os.ReadFile(filepath.Join(m.componentDir(name), "active.json"))
	if err != nil {
		return nil, err
	}
	var a componentActive
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, err
	}
	if a.Dir == "" || strings.ContainsAny(a.Dir, `/\`) || a.Dir == "." || a.Dir == ".." {
		return nil, errors.New("invalid active.json")
	}
	return &a, nil
}

// ManagedComponentPath returns the path of one file of an installed component ("" when not installed). Only files
// inside the component's own folder are returned.
func (m *Manager) ManagedComponentPath(name, file string) string {
	a, err := m.readActive(name)
	if err != nil {
		return ""
	}
	p := filepath.Join(m.componentDir(name), a.Dir, file)
	if !isRegularFile(p) {
		return ""
	}
	return p
}

// ComponentStatus reports one managed component.
func (m *Manager) ComponentStatus(name string) ComponentStatus {
	spec, err := specFor(name)
	if err != nil {
		return ComponentStatus{Component: name, Reason: err.Error()}
	}
	st := ComponentStatus{Component: name, Source: "github.com/" + spec.repo, CanInstall: runtime.GOOS == "windows" && runtime.GOARCH == "amd64"}
	if !st.CanInstall {
		st.Reason = "Managed " + spec.display + " is available on 64-bit Windows only."
	}
	if a, err := m.readActive(name); err == nil && m.ManagedComponentPath(name, spec.files[0].name) != "" {
		t := a.InstalledAt
		st.Installed, st.Version, st.InstalledAt = true, a.Version, &t
	}
	return st
}

// InstallComponent downloads, verifies and activates the latest release of a component. Installing the version that
// is already active changes nothing.
func (m *Manager) InstallComponent(ctx context.Context, name string) (ComponentResult, error) {
	spec, err := specFor(name)
	if err != nil {
		return ComponentResult{}, err
	}
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		return ComponentResult{}, fmt.Errorf("managed %s is available on 64-bit Windows only", spec.display)
	}
	lock, _ := componentLocks.LoadOrStore(name, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	ctx, cancel := context.WithTimeout(ctx, componentDownloadMax)
	defer cancel()
	c := m.componentClient()

	// 1. Release metadata (pinned repository) and the published checksum.
	releases, err := c.listReleases(ctx, spec.listAPI)
	if err != nil {
		return ComponentResult{}, err
	}
	tag, archiveName, sumsName, version, ok := spec.pick(releases)
	if !ok {
		return ComponentResult{}, fmt.Errorf("%w: no suitable %s release found", ErrInvalidRelease, spec.display)
	}
	archive, sumsAsset := findAsset(releases, tag, archiveName), findAsset(releases, tag, sumsName)
	if archive.ID <= 0 || archive.Size <= 0 || archive.Size > maxComponentArchive || sumsAsset.ID <= 0 || sumsAsset.Size > maxManifestBytes {
		return ComponentResult{}, fmt.Errorf("%w: %s release assets are outside accepted bounds", ErrInvalidRelease, spec.display)
	}
	sums, err := c.fetchRepoAsset(ctx, spec.repo, sumsAsset, maxManifestBytes)
	if err != nil {
		return ComponentResult{}, err
	}
	want, err := spec.sumOf(sums, archiveName)
	if err != nil {
		return ComponentResult{}, err
	}
	if active, err := m.readActive(name); err == nil && active.ArchiveSHA256 == want && m.ManagedComponentPath(name, spec.files[0].name) != "" {
		return ComponentResult{Component: name, Version: active.Version}, nil
	}

	// 2. Download into the component folder and check the published SHA-256.
	dir := m.componentDir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ComponentResult{}, err
	}
	partial := filepath.Join(dir, ".partial-"+componentSuffix()+".zip")
	defer os.Remove(partial)
	got, err := c.downloadRepoAsset(ctx, spec.repo, archive, partial)
	if err != nil {
		return ComponentResult{}, err
	}
	if got != want {
		return ComponentResult{}, fmt.Errorf("%w: %s archive SHA-256 does not match the published checksum", ErrInvalidRelease, spec.display)
	}

	// 3. Extract only the needed files into a staging folder, then prove they run.
	staging := filepath.Join(dir, ".staging-"+componentSuffix())
	defer os.RemoveAll(staging)
	if err := extractComponent(partial, staging, spec.files); err != nil {
		return ComponentResult{}, err
	}
	for _, f := range spec.files {
		if err := m.probeComponent(ctx, filepath.Join(staging, f.name), f); err != nil {
			return ComponentResult{}, fmt.Errorf("the downloaded %s does not run: %w", spec.display, err)
		}
	}

	// 4. Activate atomically, keep the previous version, remove older ones.
	final := safeDirName(version) + "-" + want[:12]
	_ = os.RemoveAll(filepath.Join(dir, final))
	if err := os.Rename(staging, filepath.Join(dir, final)); err != nil {
		return ComponentResult{}, err
	}
	next := componentActive{Version: version, Dir: final, ArchiveSHA256: want, Release: tag, InstalledAt: time.Now().UTC()}
	if prev, err := m.readActive(name); err == nil && prev.Dir != final {
		next.PreviousDir = prev.Dir
	}
	if err := writeFileAtomic(filepath.Join(dir, "active.json"), next); err != nil {
		return ComponentResult{}, err
	}
	m.pruneComponent(name, next)
	return ComponentResult{Component: name, Version: version, Changed: true, RestartRequired: true}, nil
}

func (m *Manager) pruneComponent(name string, keep componentActive) {
	entries, err := os.ReadDir(m.componentDir(name))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keep.Dir || e.Name() == keep.PreviousDir || strings.HasPrefix(e.Name(), ".staging-") {
			continue
		}
		_ = os.RemoveAll(filepath.Join(m.componentDir(name), e.Name()))
	}
}

func (m *Manager) probeComponent(ctx context.Context, exe string, f componentFile) error {
	line, err := m.probeVersionTimeout(ctx, 30*time.Second, exe, f.probe...)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), f.prefix) {
		return fmt.Errorf("unexpected %s output", filepath.Base(exe))
	}
	return nil
}

// extractComponent copies the wanted archive entries to dir under fixed names. Entry names never choose paths.
func extractComponent(archivePath, dir string, files []componentFile) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("%w: not a valid zip archive", ErrInvalidRelease)
	}
	defer zr.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	found := map[string]bool{}
	for _, entry := range zr.File {
		name := path.Clean("/" + strings.ReplaceAll(entry.Name, `\`, "/"))
		for _, f := range files {
			if found[f.name] || !strings.HasSuffix(name, "/"+strings.TrimPrefix(f.suffix, "/")) || entry.FileInfo().IsDir() {
				continue
			}
			if entry.UncompressedSize64 > maxComponentFile {
				return fmt.Errorf("%w: %s is too large", ErrInvalidRelease, f.name)
			}
			if err := copyZipEntry(entry, filepath.Join(dir, f.name)); err != nil {
				return err
			}
			found[f.name] = true
		}
	}
	for _, f := range files {
		if !found[f.name] {
			return fmt.Errorf("%w: %s is missing from the archive", ErrInvalidRelease, f.name)
		}
	}
	return nil
}

func copyZipEntry(entry *zip.File, dst string) error {
	rc, err := entry.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(rc, maxComponentFile+1)); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func writeFileAtomic(p string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	_ = os.Remove(p) // Windows rename does not replace
	return os.Rename(tmp, p)
}

func safeDirName(v string) string {
	var b strings.Builder
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "v"
	}
	return b.String()
}

func componentSuffix() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func findAsset(releases []githubReleaseJSON, tag, name string) releaseAsset {
	for _, r := range releases {
		if r.TagName != tag {
			continue
		}
		for _, a := range r.Assets {
			if a.Name == name {
				return releaseAsset{ID: a.ID, Name: a.Name, Size: a.Size}
			}
		}
	}
	return releaseAsset{}
}

// componentClient is the release client with the hosts GitHub uses for these repositories' assets.
func (m *Manager) componentClient() *releaseClient {
	if m.componentClientFn != nil {
		return m.componentClientFn()
	}
	c := newReleaseClient(nil)
	hosts := map[string]bool{}
	for h := range c.allowedHosts {
		hosts[h] = true
	}
	hosts["objects.githubusercontent.com"] = true
	c.allowedHosts = hosts
	return c
}

func (c *releaseClient) listReleases(ctx context.Context, apiPath string) ([]githubReleaseJSON, error) {
	ctx, cancel := context.WithTimeout(ctx, c.metaTimeout)
	defer cancel()
	resp, err := c.get(ctx, apiPath, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readBounded(resp.Body, maxReleaseMetadataBytes*4)
	if err != nil {
		return nil, err
	}
	var out []githubReleaseJSON
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%w: release metadata is not valid JSON", ErrInvalidRelease)
	}
	return out, nil
}

func repoAssetPath(repo string, a releaseAsset) string {
	return "/repos/" + repo + "/releases/assets/" + strconv.FormatInt(a.ID, 10)
}

func (c *releaseClient) fetchRepoAsset(ctx context.Context, repo string, a releaseAsset, max int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.smallTimeout)
	defer cancel()
	resp, err := c.get(ctx, repoAssetPath(repo, a), "application/octet-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readBounded(resp.Body, max)
}

// downloadRepoAsset streams an asset to dst and returns its SHA-256 (hex). The size must match the release metadata.
func (c *releaseClient) downloadRepoAsset(ctx context.Context, repo string, a releaseAsset, dst string) (string, error) {
	resp, err := c.get(ctx, repoAssetPath(repo, a), "application/octet-stream")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, a.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", sanitizeNetError(err)
	}
	if n != a.Size {
		return "", fmt.Errorf("%w: download incomplete (%d of %d bytes)", ErrAcquisitionNetwork, n, a.Size)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
