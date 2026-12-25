// Package applog writes the desktop application's diagnostic log to a size-capped, rotating file with redaction
// applied before anything reaches disk.
//
// The desktop executable is a GUI-subsystem program, so the standard logger's stderr output is lost. Without a log
// file, a failure that happens before the window appears (or any background failure) leaves no trace. The log
// stays on the user's machine under the per-user application data folder; it is not uploaded and not added to the
// support bundle.
//
// Redaction (applied per write, before the file):
//   - registered secret values (aria2 RPC secret, qBittorrent password, …) → <redacted>
//   - URL credentials (scheme://user:pass@host) → scheme://<redacted>@host
//   - URL query strings (often carry tokens or signed parameters) → ?<redacted>
//   - magnet links (their tracker addresses often carry a personal pass key) → magnet:?<redacted>
//   - the user's profile path → %USERPROFILE%
package applog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	// FileName is the active log file inside the log directory.
	FileName = "godownloader.log"
	// DefaultMaxBytes caps one log file; DefaultKeep is the number of rotated files kept besides the active one.
	DefaultMaxBytes = 5 << 20
	DefaultKeep     = 2
	// DisableEnv turns file logging off when set to "off", "0" or "false".
	DisableEnv = "GODOWNLOADER_LOG"
)

// Redactor removes secrets and personal data from log text.
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
	profile *regexp.Regexp // nil when the profile path is unknown
}

var (
	urlUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*://)[^/\s@"'<>]+@`)
	// The path part may already contain "<redacted>" (userinfo or a registered secret replaced earlier); step over
	// it so the query string behind it is still redacted.
	urlQuery   = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*://(?:[^\s?"'<>]|<redacted>)*)\?[^\s"'<>]*`)
	tokenParam = regexp.MustCompile(`token:[^\s"',\]]+`)
	// A magnet link ends at the first space or quote, but a name inside it may contain both: go on to the last parameter
	// of the link. When the name itself is last, nothing marks its end and the words after its first space stay.
	magnetLink = regexp.MustCompile(`(?i)magnet:\?[^\s"<>]*(?:[^\r\n]*(?:&|\\u0026)(?:xt|dn|tr|ws|xl|as|xs|kt|mt|so|x\.pe)(?:\.\d+)?=[^\s"<>]*)?`)
)

// NewRedactor returns a redactor that replaces the given user profile path (may be empty).
func NewRedactor(userProfile string) *Redactor {
	r := &Redactor{}
	if userProfile = strings.TrimRight(userProfile, `\/`); userProfile != "" {
		// Quoted and JSON text doubles the backslashes of a path, so any run of separators matches.
		parts := strings.FieldsFunc(userProfile, func(c rune) bool { return c == '\\' || c == '/' })
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		r.profile = regexp.MustCompile(`(?i)` + strings.Join(parts, `[\\/]+`))
	}
	return r
}

// RegisterSecret adds a secret value to redact. Very short values are ignored: replacing them would mangle
// ordinary text while protecting nothing.
func (r *Redactor) RegisterSecret(secret string) {
	secret = strings.TrimSpace(secret)
	if len(secret) < 4 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.secrets {
		if s == secret {
			return
		}
	}
	r.secrets = append(r.secrets, secret)
	// Longest first, so a secret containing another is replaced whole.
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

// Redact returns text with secrets and personal data removed.
func (r *Redactor) Redact(text string) string {
	r.mu.RLock()
	secrets := r.secrets
	r.mu.RUnlock()

	text = magnetLink.ReplaceAllString(text, "magnet:?<redacted>")
	for _, s := range secrets {
		text = strings.ReplaceAll(text, s, "<redacted>")
	}
	text = tokenParam.ReplaceAllString(text, "token:<redacted>")
	text = urlUserinfo.ReplaceAllString(text, "${1}<redacted>@")
	text = urlQuery.ReplaceAllString(text, "${1}?<redacted>")
	if r.profile != nil {
		text = r.profile.ReplaceAllString(text, "%USERPROFILE%")
	}
	return text
}

// RotatingFile is an io.Writer that redacts each write and appends it to a size-capped file, rotating
// godownloader.log → godownloader.log.1 → … → godownloader.log.<keep>.
type RotatingFile struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	keep     int
	redactor *Redactor
	f        *os.File
	size     int64
}

// OpenRotatingFile opens (creating if needed) dir/FileName for appending.
func OpenRotatingFile(dir string, maxBytes int64, keep int, redactor *Redactor) (*RotatingFile, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if keep < 0 {
		keep = 0
	}
	if redactor == nil {
		redactor = NewRedactor("")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	r := &RotatingFile{dir: dir, maxBytes: maxBytes, keep: keep, redactor: redactor}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

// Path returns the location of the active log file.
func (r *RotatingFile) Path() string {
	return r.path(0)
}

func (r *RotatingFile) path(n int) string {
	if n == 0 {
		return filepath.Join(r.dir, FileName)
	}
	return filepath.Join(r.dir, fmt.Sprintf("%s.%d", FileName, n))
}

func (r *RotatingFile) open() error {
	f, err := os.OpenFile(r.path(0), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat log file: %w", err)
	}
	r.f, r.size = f, info.Size()
	return nil
}

func (r *RotatingFile) rotate() error {
	if r.f != nil {
		r.f.Close()
		r.f = nil
	}
	if r.keep == 0 {
		_ = os.Remove(r.path(0))
	} else {
		_ = os.Remove(r.path(r.keep))
		for n := r.keep - 1; n >= 0; n-- {
			if _, err := os.Stat(r.path(n)); err == nil {
				_ = os.Rename(r.path(n), r.path(n+1))
			}
		}
	}
	return r.open()
}

// Write redacts p and appends it, rotating first when the file would exceed its cap. It reports len(p) on success
// so callers (the standard logger) are not confused by the redacted length.
func (r *RotatingFile) Write(p []byte) (int, error) {
	out := []byte(r.redactor.Redact(string(p)))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.size > 0 && r.size+int64(len(out)) > r.maxBytes {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(out)
	r.size += int64(n)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes the active file.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// Disabled reports whether file logging was turned off through DisableEnv.
func Disabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(DisableEnv))) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// Tee returns a writer that sends redacted output to both the file and w (w may be nil). Writes to w are redacted
// too: stderr can be captured by whoever started the process.
func Tee(file *RotatingFile, w io.Writer) io.Writer {
	if w == nil {
		return file
	}
	return &teeWriter{file: file, other: w}
}

type teeWriter struct {
	file  *RotatingFile
	other io.Writer
}

func (t *teeWriter) Write(p []byte) (int, error) {
	_, _ = t.other.Write([]byte(t.file.redactor.Redact(string(p))))
	return t.file.Write(p)
}
