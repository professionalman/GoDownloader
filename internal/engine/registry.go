package engine

import (
	"net/url"
	"strings"
	"sync/atomic"

	"downloader/internal/job"
	"downloader/internal/sharelink"
)

// Known media host patterns that should use yt-dlp.
var mediaHosts = []string{
	"youtube.com",
	"youtu.be",
	"vimeo.com",
	"dailymotion.com",
	"twitch.tv",
	"soundcloud.com",
	"bandcamp.com",
	"tiktok.com",
	"instagram.com",
	"facebook.com",
	"twitter.com",
	"x.com",
	"reddit.com",
	"bilibili.com",
	"nicovideo.jp",
	"crunchyroll.com",
	"rumble.com",
	"odysee.com",
	"bitchute.com",
	"rutube.ru",
	"streamable.com",
	"v.redd.it",
}

// Common direct-download extensions handled by aria2.
var directExtensions = []string{
	".zip", ".tar", ".gz", ".bz2", ".xz", ".7z", ".rar",
	".exe", ".msi", ".dmg", ".deb", ".rpm", ".appimage",
	".iso", ".img",
	".pdf", ".doc", ".docx", ".xls", ".xlsx",
	".bin", ".dat",
}

var _ job.IEngineRegistry = (*Registry)(nil)

// Registry maps engine names to implementations and detects which engine to use.
type Registry struct {
	engines map[string]job.IEngine
	// The engine for new plain HTTP(S) links: the Settings choice when made, else the startup default (aria2, or the
	// built-in "native_http" engine with DIRECT_ENGINE=native). It only affects new Jobs; a Job keeps its engine for
	// life. Both can change while Jobs are being created, so they are atomic.
	defaultDirect atomic.Value // string
	direct        atomic.Value // string ("" = use defaultDirect)
	// The same for new torrents: the startup default is qBittorrent for people who already use it, else "" (the
	// built-in engine).
	defaultTorrent atomic.Value // string
	torrent        atomic.Value // string ("" = automatic)
}

// NewRegistry creates a new engine registry.
func NewRegistry() *Registry {
	return &Registry{
		engines: make(map[string]job.IEngine),
	}
}

// Register adds an engine under the given name.
func (r *Registry) Register(name string, eng job.IEngine) {
	r.engines[name] = eng
}

// SetDefaultDirectEngine sets the startup default engine for new plain HTTP(S) Jobs.
func (r *Registry) SetDefaultDirectEngine(name string) {
	r.defaultDirect.Store(name)
}

// SetDirectEngine applies the Settings choice ("" returns to the startup default).
func (r *Registry) SetDirectEngine(name string) {
	r.direct.Store(name)
}

// DirectEngineName is the engine new plain HTTP(S) Jobs use: the chosen one when it is registered, else aria2.
func (r *Registry) DirectEngineName() string {
	for _, v := range []*atomic.Value{&r.direct, &r.defaultDirect} {
		if name, _ := v.Load().(string); name != "" {
			if _, ok := r.engines[name]; ok {
				return name
			}
			break // an explicit choice of an unavailable engine falls back to aria2, not to the other setting
		}
	}
	return "aria2"
}

// AutomaticDirectEngine is the engine new plain HTTP(S) Jobs get while no choice is made in Settings.
func (r *Registry) AutomaticDirectEngine() string {
	if name, _ := r.defaultDirect.Load().(string); name != "" {
		return name
	}
	return "aria2"
}

// SetDefaultTorrentEngine sets the engine that new torrents get while no choice is made in Settings.
func (r *Registry) SetDefaultTorrentEngine(name string) {
	r.defaultTorrent.Store(name)
}

// SetTorrentEngine applies the Settings choice ("" is automatic).
func (r *Registry) SetTorrentEngine(name string) {
	r.torrent.Store(name)
}

// AutomaticTorrentEngine is the engine new torrents get while no choice is made in Settings.
func (r *Registry) AutomaticTorrentEngine() string {
	name, _ := r.defaultTorrent.Load().(string)
	return r.torrentEngineFor(name)
}

// TorrentEngineName is the engine new torrents use.
func (r *Registry) TorrentEngineName() string {
	if name, _ := r.torrent.Load().(string); name != "" {
		return r.torrentEngineFor(name)
	}
	return r.AutomaticTorrentEngine()
}

// torrentEngineFor returns the built-in engine when it exists, unless qBittorrent is wanted. qBittorrent is never replaced
// by the built-in engine, also when it is missing: it may have a VPN or proxy that the built-in one does not use.
func (r *Registry) torrentEngineFor(name string) string {
	builtin := string(job.EngineFamilyTorrent)
	if _, ok := r.engines[builtin]; ok && name != string(job.EngineFamilyQBittorrent) {
		return builtin
	}
	return string(job.EngineFamilyQBittorrent)
}

// Get returns the engine registered under the given name.
func (r *Registry) Get(name string) (job.IEngine, bool) {
	eng, ok := r.engines[name]
	return eng, ok
}

// Detect determines which engine should handle the given URL.
func (r *Registry) Detect(rawURL string) string {
	return r.DetectWith(rawURL, r.DirectEngineName())
}

// DetectWith is Detect with the given engine for plain HTTP(S) links. All other links get the engine that they need.
func (r *Registry) DetectWith(rawURL, direct string) string {
	lower := strings.ToLower(rawURL)
	// Check for magnet URI, torrent scheme, or .torrent file extension
	if strings.HasPrefix(lower, "magnet:") ||
		strings.HasPrefix(lower, "torrent://") ||
		strings.HasSuffix(lower, ".torrent") {
		name := r.TorrentEngineName()
		if _, ok := r.engines[name]; ok {
			return name
		}
		return "aria2" // fallback
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return "aria2"
	}

	// Only the built-in engine is used for FTP, also when another one is chosen for web links.
	if u.Scheme == "ftp" || u.Scheme == "ftps" {
		return string(job.EngineFamilyNativeHTTP)
	}

	host := strings.ToLower(u.Hostname())

	// Check for known media hosts (semantic classification regardless of registration)
	for _, mediaHost := range mediaHosts {
		if host == mediaHost || strings.HasSuffix(host, "."+mediaHost) {
			return "ytdlp"
		}
	}

	// Only the built-in engine finds the file behind a share link.
	if _, ok := r.engines[string(job.EngineFamilyNativeHTTP)]; ok && (sharelink.IsDriveFile(rawURL) || sharelink.IsDriveFolder(rawURL)) {
		return string(job.EngineFamilyNativeHTTP)
	}

	// Check for direct download extensions
	path := strings.ToLower(u.Path)
	for _, ext := range directExtensions {
		if strings.HasSuffix(path, ext) {
			return direct
		}
	}

	// Default: normal HTTP/HTTPS URLs route to the direct engine
	return direct
}
