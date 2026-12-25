// Package updater keeps GoDownloader up to date (ROADMAP SPK-SYN3-06).
//
// Each GitHub release of the application carries three files: the NSIS installer, update-manifest.json (version,
// installer name, size and SHA-256) and update-manifest.json.sig (an Ed25519 signature of the manifest's exact
// bytes). An update is offered only when the manifest is signed by a key built into the application and names a
// newer version. Installation runs through a helper process that waits for the application to exit, keeps a backup
// of the installed program, runs the installer silently, and restores the backup if the installer fails or the new
// version does not report a healthy start, so exactly one runnable version remains.
package updater

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// AppName is the application named in every manifest.
	AppName = "GoDownloader"
	// ManifestAsset and SignatureAsset are the release asset names.
	ManifestAsset  = "update-manifest.json"
	SignatureAsset = "update-manifest.json.sig"
	// MaxInstallerBytes bounds an installer download.
	MaxInstallerBytes = 512 << 20
	maxSmallAsset     = 64 << 10
	maxReleaseList    = 8 << 20
)

// Channels of a release. Beta copies are offered both, stable copies only stable releases.
const (
	ChannelStable = "stable"
	ChannelBeta   = "beta"
)

// Manifest describes one release.
type Manifest struct {
	Schema    int       `json:"schema"`
	App       string    `json:"app"`
	Version   string    `json:"version"`
	Channel   string    `json:"channel,omitempty"` // missing means beta
	Published string    `json:"published,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	Installer Installer `json:"installer"`
}

// Installer is the release's installer asset.
type Installer struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// installerName accepts the release installer names ("GoDownloader-0.9.2-beta-windows-amd64-setup.exe") and nothing
// with a path separator.
var installerName = regexp.MustCompile(`^GoDownloader-[0-9A-Za-z.\-]+\.exe$`)

// ErrBadSignature means the manifest is not signed by one of the application's update keys.
var ErrBadSignature = errors.New("update manifest signature is not valid")

// VerifyManifest checks the Ed25519 signature (base64 in sig) over the exact manifest bytes, then parses and
// validates the manifest. Any of keys may have signed it. Nothing in an unsigned or invalid manifest is trusted.
func VerifyManifest(data, sig []byte, keys []ed25519.PublicKey) (*Manifest, error) {
	if len(keys) == 0 {
		return nil, errors.New("no update key configured")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || !slices.ContainsFunc(keys, func(key ed25519.PublicKey) bool { return ed25519.Verify(key, data, raw) }) {
		return nil, ErrBadSignature
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("update manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks the manifest's fields.
func (m *Manifest) Validate() error {
	switch {
	case m.Schema != 1:
		return fmt.Errorf("update manifest: unsupported schema %d", m.Schema)
	case m.App != AppName:
		return fmt.Errorf("update manifest: for %q, not %s", m.App, AppName)
	case m.Channel != "" && m.Channel != ChannelStable && m.Channel != ChannelBeta:
		return fmt.Errorf("update manifest: unknown channel %q", m.Channel)
	case !installerName.MatchString(m.Installer.Name):
		return fmt.Errorf("update manifest: unexpected installer name %q", m.Installer.Name)
	case m.Installer.Size <= 0 || m.Installer.Size > MaxInstallerBytes:
		return fmt.Errorf("update manifest: installer size %d out of range", m.Installer.Size)
	}
	if b, err := hex.DecodeString(m.Installer.SHA256); err != nil || len(b) != 32 {
		return errors.New("update manifest: installer SHA-256 is not 64 hex digits")
	}
	if _, err := ParseVersion(m.Version); err != nil {
		return fmt.Errorf("update manifest: %w", err)
	}
	return nil
}

// Version is a semantic version: MAJOR.MINOR.PATCH with an optional pre-release ("0.9.2-beta.1").
type Version struct {
	Major, Minor, Patch int
	Pre                 []string
}

var versionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.\-]+))?(?:\+[0-9A-Za-z.\-]+)?$`)

// ParseVersion parses a semantic version (a leading "v" and build metadata are accepted).
func ParseVersion(s string) (Version, error) {
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return Version{}, fmt.Errorf("%q is not a version", s)
	}
	v := Version{}
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	v.Patch, _ = strconv.Atoi(m[3])
	if m[4] != "" {
		v.Pre = strings.Split(m[4], ".")
	}
	return v, nil
}

// Compare returns -1, 0 or 1 (semantic-versioning precedence: a pre-release sorts before its release).
func (v Version) Compare(o Version) int {
	for _, d := range []int{v.Major - o.Major, v.Minor - o.Minor, v.Patch - o.Patch} {
		if d != 0 {
			return sign(d)
		}
	}
	switch {
	case len(v.Pre) == 0 && len(o.Pre) == 0:
		return 0
	case len(v.Pre) == 0:
		return 1
	case len(o.Pre) == 0:
		return -1
	}
	for i := 0; i < len(v.Pre) && i < len(o.Pre); i++ {
		a, b := v.Pre[i], o.Pre[i]
		an, aerr := strconv.Atoi(a)
		bn, berr := strconv.Atoi(b)
		switch {
		case aerr == nil && berr == nil:
			if an != bn {
				return sign(an - bn)
			}
		case aerr == nil:
			return -1 // numeric identifiers sort before alphanumeric ones
		case berr == nil:
			return 1
		default:
			if c := strings.Compare(a, b); c != 0 {
				return c
			}
		}
	}
	return sign(len(v.Pre) - len(o.Pre))
}

func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Pre) > 0 {
		s += "-" + strings.Join(v.Pre, ".")
	}
	return s
}

func sign(d int) int {
	switch {
	case d < 0:
		return -1
	case d > 0:
		return 1
	}
	return 0
}
