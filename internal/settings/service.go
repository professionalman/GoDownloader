package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"downloader/internal/config"
	"downloader/internal/hours"
	"downloader/internal/networkpolicy"
	"downloader/internal/securestore"
)

const (
	KeyMaxConcurrentDownloads   = "max_concurrent_downloads"
	KeyDefaultDownloadDirectory = "default_download_directory"
	KeyTemporaryDirectory       = "temporary_directory"
	KeyMinimumFreeSpaceBytes    = "minimum_free_space_bytes"
	KeyDefaultConflictPolicy    = "default_conflict_policy"
	KeyV07PowerSettings         = "v07_power_settings"
	KeyCloseToTray              = "close_to_tray"
	KeyQBitURL                  = "qbittorrent_url"
	KeyQBitUsername             = "qbittorrent_username"

	DefaultMaxConcurrent  = 3
	MinMaxConcurrent      = 1
	MaxMaxConcurrent      = 20
	DefaultMinFreeSpace   = 1073741824 // 1 GiB
	DefaultConflictPolicy = "rename"
	DefaultCloseToTray    = true
	DefaultQBitURL        = config.DefaultQBitURL
	DefaultQBitUsername   = config.DefaultQBitUsername
	FallbackDownloadDir   = "./downloads"
	FallbackDataDir       = "./data"

	SecretScopeSettings = "settings"
	SecretOwnerGlobal   = "global"
	SecretFieldQBitPass = "qbittorrent_password"
)

// ValidateQBitEndpoint validates and normalizes a qBittorrent Web API URL.
func ValidateQBitEndpoint(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", errors.New("qBittorrent endpoint URL cannot be empty")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid qBittorrent endpoint URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("qBittorrent endpoint scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("qBittorrent endpoint host cannot be empty")
	}
	if u.User != nil {
		return "", errors.New("qBittorrent endpoint must not contain embedded user credentials")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", errors.New("qBittorrent endpoint must not contain query parameters")
	}
	if u.Fragment != "" {
		return "", errors.New("qBittorrent endpoint must not contain URL fragments")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	normalized := strings.TrimRight(u.String(), "/")
	return normalized, nil
}

// SettingsService manages application settings logic and environment overrides.
type SettingsService struct {
	repo                ISettingsRepository
	fallbackDownloadDir string
	fallbackDataDir     string
	secrets             *securestore.Store
	automaticTorrent    func() string // see SetAutomaticTorrentEngine
	automaticDirect     func() string // see SetDirectEngineInfo
	aria2               func() *EngineContact

	hoursMu sync.Mutex
	hours   *hours.Hours // what DownloadHours returns; nil until it was read
}

// NewSettingsService creates a new SettingsService.
func NewSettingsService(repo ISettingsRepository, initialDownloadDir, initialDataDir string, secretStore ...*securestore.Store) *SettingsService {
	dDir := initialDownloadDir
	if dDir == "" {
		dDir = FallbackDownloadDir
	}
	absDDir, err := filepath.Abs(dDir)
	if err == nil {
		dDir = absDDir
	}

	dataDir := initialDataDir
	if dataDir == "" {
		dataDir = FallbackDataDir
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err == nil {
		dataDir = absDataDir
	}

	s := &SettingsService{
		repo:                repo,
		fallbackDownloadDir: dDir,
		fallbackDataDir:     dataDir,
	}
	if len(secretStore) > 0 {
		s.secrets = secretStore[0]
	}
	return s
}

// SetAutomaticTorrentEngine tells the service how to find out which engine "automatic" means for new torrents, so that
// the settings can say it. Call it before the service is used.
func (s *SettingsService) SetAutomaticTorrentEngine(name func() string) {
	s.automaticTorrent = name
}

// SetDirectEngineInfo is SetAutomaticTorrentEngine for plain web links; aria2 returns what is known about aria2.
func (s *SettingsService) SetDirectEngineInfo(automatic func() string, aria2 func() *EngineContact) {
	s.automaticDirect, s.aria2 = automatic, aria2
}

// UsesQBittorrent reports whether someone set up a qBittorrent connection: in the environment or in the settings. What
// cannot be read counts as set up, because then torrents must not move to another engine.
func (s *SettingsService) UsesQBittorrent(ctx context.Context) bool {
	for _, entry := range os.Environ() {
		if name, value, _ := strings.Cut(entry, "="); value != "" && strings.HasPrefix(strings.ToUpper(name), "QBIT_") {
			return true
		}
	}
	// The defaults say nothing: up to version 0.9.7 they were stored with every change of the settings.
	for key, standard := range map[string]string{KeyQBitURL: DefaultQBitURL, KeyQBitUsername: DefaultQBitUsername} {
		if value, err := s.repo.Get(ctx, key); err != nil || (value != "" && value != standard) {
			return true
		}
	}
	if s.secrets == nil {
		return false
	}
	has, err := s.secrets.Has(ctx, SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass)
	return err != nil || has
}

// QBitFallback holds optional programmatic fallback connection values from host config.
type QBitFallback struct {
	URL      string
	Username string
	Password string
}

// GetEffectiveQBitCredentials resolves effective connection parameters with precedence:
// 1. Explicit environment variables (QBIT_URL, QBIT_USERNAME, QBIT_PASSWORD)
// 2. Persisted settings (app_settings for URL/user, SecureStore for password)
// 3. Programmatic host Config fallbacks (if non-empty and non-default)
// 4. Canonical defaults (http://127.0.0.1:8081, admin, "")
// Note: Environment-provided passwords are NEVER persisted into SecureStore.
func (s *SettingsService) GetEffectiveQBitCredentials(ctx context.Context, fallback ...QBitFallback) (resolvedURL, resolvedUser, resolvedPass string, err error) {
	var fb QBitFallback
	if len(fallback) > 0 {
		fb = fallback[0]
	}

	// 1. URL resolution
	if envVal := os.Getenv("QBIT_URL"); envVal != "" {
		normURL, valErr := ValidateQBitEndpoint(envVal)
		if valErr != nil {
			return "", "", "", fmt.Errorf("invalid QBIT_URL environment override: %w", valErr)
		}
		resolvedURL = normURL
	} else if valStr, getErr := s.repo.Get(ctx, KeyQBitURL); getErr != nil {
		return "", "", "", fmt.Errorf("read persisted %s: %w", KeyQBitURL, getErr)
	} else if valStr != "" {
		normURL, valErr := ValidateQBitEndpoint(valStr)
		if valErr != nil {
			return "", "", "", fmt.Errorf("invalid persisted %s: %w", KeyQBitURL, valErr)
		}
		resolvedURL = normURL
	} else if fb.URL != "" && fb.URL != DefaultQBitURL {
		normURL, valErr := ValidateQBitEndpoint(fb.URL)
		if valErr != nil {
			return "", "", "", fmt.Errorf("invalid programmatic qBittorrent URL fallback: %w", valErr)
		}
		resolvedURL = normURL
	} else {
		resolvedURL = DefaultQBitURL
	}

	// 2. Username resolution
	if envVal := os.Getenv("QBIT_USERNAME"); envVal != "" {
		resolvedUser = envVal
	} else if valStr, getErr := s.repo.Get(ctx, KeyQBitUsername); getErr != nil {
		return "", "", "", fmt.Errorf("read persisted %s: %w", KeyQBitUsername, getErr)
	} else if valStr != "" {
		resolvedUser = valStr
	} else if fb.Username != "" && fb.Username != DefaultQBitUsername {
		resolvedUser = fb.Username
	} else {
		resolvedUser = DefaultQBitUsername
	}

	// 3. Password resolution
	if envVal := os.Getenv("QBIT_PASSWORD"); envVal != "" {
		resolvedPass = envVal
	} else if s.secrets != nil {
		hasSecret, hasErr := s.secrets.Has(ctx, SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass)
		if hasErr != nil {
			return "", "", "", fmt.Errorf("check protected %s: %w", SecretFieldQBitPass, hasErr)
		}
		if hasSecret {
			secVal, secErr := s.secrets.Get(ctx, SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass)
			if secErr != nil {
				return "", "", "", fmt.Errorf("retrieve protected %s: %w", SecretFieldQBitPass, secErr)
			}
			resolvedPass = secVal
		} else if fb.Password != "" {
			resolvedPass = fb.Password
		}
	} else if fb.Password != "" {
		resolvedPass = fb.Password
	}

	return resolvedURL, resolvedUser, resolvedPass, nil
}

func defaultPowerSettings() (networkpolicy.NetworkSettings, networkpolicy.TorrentSettings) {
	return networkpolicy.NetworkSettings{
			Proxy:             networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled},
			HTTPHeaders:       []networkpolicy.HTTPHeader{},
			DirectConnections: networkpolicy.DefaultDirectConnections(),
		}, networkpolicy.TorrentSettings{
			SeedingPolicy: networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeNone},
		}
}

type persistedPowerSettings struct {
	Network networkpolicy.NetworkSettings `json:"network"`
	Torrent networkpolicy.TorrentSettings `json:"torrent"`
}

func (s *SettingsService) getPowerSettings(ctx context.Context) (networkpolicy.NetworkSettings, networkpolicy.TorrentSettings, map[string]bool, []ApplicationResult, error) {
	nw, torrent := defaultPowerSettings()
	raw, err := s.repo.Get(ctx, KeyV07PowerSettings)
	if err != nil {
		// The defaults have no proxy: a download would connect directly although the user chose one.
		return nw, torrent, nil, nil, fmt.Errorf("read the network settings: %w", err)
	}
	if raw != "" {
		var persisted persistedPowerSettings
		if json.Unmarshal([]byte(raw), &persisted) == nil {
			nw = persisted.Network
			torrent = persisted.Torrent
		}
	}
	if nw.Proxy.Mode == "" {
		nw.Proxy.Mode = networkpolicy.ProxyModeDisabled
	}
	if nw.DirectConnections.Split == 0 {
		nw.DirectConnections = networkpolicy.DefaultDirectConnections()
	}
	if torrent.SeedingPolicy.Mode == "" {
		torrent.SeedingPolicy.Mode = networkpolicy.SeedingModeNone
	}

	overrides := map[string]bool{}
	var warnings []ApplicationResult
	warn := func(name, path string) {
		warnings = append(warnings, ApplicationResult{
			Target: path, Status: "ignored", Code: "INVALID_ENVIRONMENT_OVERRIDE",
			Message: name + " was ignored because it is invalid",
		})
	}
	applyInt64Env := func(name, path string, target *int64) {
		if raw := os.Getenv(name); raw != "" {
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil && networkpolicy.ValidateBandwidth(v) == nil {
				*target = v
				overrides[path] = true
			} else {
				warn(name, path)
			}
		}
	}
	applyInt64Env("GLOBAL_DOWNLOAD_LIMIT_BYTES_PER_SECOND", "network.globalDownloadLimitBytesPerSecond", &nw.GlobalDownloadLimitBytesPerSecond)
	applyInt64Env("DEFAULT_TORRENT_DOWNLOAD_LIMIT_BYTES_PER_SECOND", "torrent.downloadLimitBytesPerSecond", &torrent.DownloadLimitBytesPerSecond)
	applyInt64Env("DEFAULT_TORRENT_UPLOAD_LIMIT_BYTES_PER_SECOND", "torrent.uploadLimitBytesPerSecond", &torrent.UploadLimitBytesPerSecond)
	if raw := os.Getenv("DEFAULT_USER_AGENT"); raw != "" {
		nw.UserAgent = raw
		overrides["network.userAgent"] = true
	}
	if raw := os.Getenv("DEFAULT_PROXY_MODE"); raw != "" {
		candidate := nw.Proxy
		candidate.Mode = networkpolicy.ProxyMode(strings.ToLower(raw))
		if protocol := os.Getenv("DEFAULT_PROXY_PROTOCOL"); protocol != "" {
			candidate.Protocol = networkpolicy.ProxyProtocol(strings.ToLower(protocol))
		}
		candidate.Host = os.Getenv("DEFAULT_PROXY_HOST")
		candidate.Username = os.Getenv("DEFAULT_PROXY_USERNAME")
		if port, err := strconv.Atoi(os.Getenv("DEFAULT_PROXY_PORT")); err == nil {
			candidate.Port = port
		}
		if noProxy := os.Getenv("DEFAULT_NO_PROXY"); noProxy != "" {
			candidate.NoProxy = strings.Split(noProxy, ",")
		}
		if networkpolicy.ValidateProxy(&candidate) == nil {
			nw.Proxy = candidate
			overrides["network.proxy"] = true
		} else {
			warn("DEFAULT_PROXY_*", "network.proxy")
		}
	}
	if os.Getenv("DEFAULT_PROXY_PASSWORD") != "" {
		nw.Proxy.HasPassword = true
		nw.Proxy.SecretSource = "environment"
		overrides["network.proxyPassword"] = true
	} else if s.secrets != nil {
		has, _ := s.secrets.Has(ctx, "settings", "global", "proxy_password")
		nw.Proxy.HasPassword = has
		if has {
			nw.Proxy.SecretSource = "encrypted"
		}
	}
	applyIntEnv := func(name, path string, target *int, min, max int) {
		if raw := os.Getenv(name); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil && v >= min && v <= max {
				*target = v
				overrides[path] = true
			} else {
				warn(name, path)
			}
		}
	}
	applyIntEnv("DEFAULT_MAX_ATTEMPTS", "network.retryPolicy.maxAttempts", &nw.RetryPolicy.MaxAttempts, 0, 100)
	applyIntEnv("DEFAULT_RETRY_WAIT_SECONDS", "network.retryPolicy.retryWaitSeconds", &nw.RetryPolicy.RetryWaitSeconds, 0, 3600)
	applyIntEnv("DEFAULT_CONNECT_TIMEOUT_SECONDS", "network.timeoutPolicy.connectTimeoutSeconds", &nw.TimeoutPolicy.ConnectTimeoutSeconds, 0, 86400)
	applyIntEnv("DEFAULT_REQUEST_TIMEOUT_SECONDS", "network.timeoutPolicy.requestTimeoutSeconds", &nw.TimeoutPolicy.RequestTimeoutSeconds, 0, 86400)
	applyIntEnv("DEFAULT_ARIA2_SPLIT", "network.directConnections.split", &nw.DirectConnections.Split, 1, 16)
	applyIntEnv("DEFAULT_ARIA2_MAX_CONNECTIONS_PER_SERVER", "network.directConnections.maxConnectionsPerServer", &nw.DirectConnections.MaxConnectionsPerServer, 1, 16)
	if raw := os.Getenv("DEFAULT_ARIA2_MIN_SPLIT_SIZE_BYTES"); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 1<<20 && v <= 1<<30 {
			nw.DirectConnections.MinSplitSizeBytes = v
			overrides["network.directConnections.minSplitSizeBytes"] = true
		} else {
			warn("DEFAULT_ARIA2_MIN_SPLIT_SIZE_BYTES", "network.directConnections.minSplitSizeBytes")
		}
	}
	if raw := os.Getenv("TRACKER_AUTO_APPLY"); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			torrent.ApplyTrackerSubscriptionsToNewTorrents = v
			overrides["torrent.applyTrackerSubscriptionsToNewTorrents"] = true
		} else {
			warn("TRACKER_AUTO_APPLY", "torrent.applyTrackerSubscriptionsToNewTorrents")
		}
	}
	if raw := os.Getenv("MANAGE_QBIT_GLOBAL_NETWORK_SETTINGS"); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			torrent.ManageQBitGlobalNetworkSettings = v
			overrides["torrent.manageQBitGlobalNetworkSettings"] = true
		} else {
			warn("MANAGE_QBIT_GLOBAL_NETWORK_SETTINGS", "torrent.manageQBitGlobalNetworkSettings")
		}
	}
	if raw := os.Getenv("DEFAULT_SEEDING_MODE"); raw != "" {
		candidate := torrent.SeedingPolicy
		candidate.Mode = networkpolicy.SeedingMode(strings.ToLower(raw))
		if ratioRaw := os.Getenv("DEFAULT_SEED_RATIO"); ratioRaw != "" {
			if value, parseErr := strconv.ParseFloat(ratioRaw, 64); parseErr == nil {
				candidate.RatioLimit = &value
			}
		}
		if timeRaw := os.Getenv("DEFAULT_SEED_TIME_SECONDS"); timeRaw != "" {
			if value, parseErr := strconv.ParseInt(timeRaw, 10, 64); parseErr == nil {
				candidate.TimeLimitSeconds = &value
			}
		}
		if networkpolicy.ValidateSeeding(candidate) == nil {
			torrent.SeedingPolicy = candidate
			overrides["torrent.seedingPolicy"] = true
		} else {
			warn("DEFAULT_SEEDING_MODE/DEFAULT_SEED_*", "torrent.seedingPolicy")
		}
	}
	// In ExternalUserManaged mode, global qBittorrent network settings mutation is unavailable.
	torrent.ManageQBitGlobalNetworkSettings = false
	return nw, torrent, overrides, warnings, nil
}

// GetSettings retrieves the current AppSettings, considering persisted values and environment overrides.
func (s *SettingsService) GetSettings(ctx context.Context) (*AppSettings, error) {
	// Queue settings
	persistedMax := DefaultMaxConcurrent
	if valStr, err := s.repo.Get(ctx, KeyMaxConcurrentDownloads); err == nil && valStr != "" {
		if parsed, pErr := strconv.Atoi(valStr); pErr == nil && parsed >= MinMaxConcurrent && parsed <= MaxMaxConcurrent {
			persistedMax = parsed
		}
	}
	effectiveMax := persistedMax
	queueEnvOverride := false
	if envVal := os.Getenv("MAX_CONCURRENT_DOWNLOADS"); envVal != "" {
		if parsedEnv, pErr := strconv.Atoi(envVal); pErr == nil && parsedEnv >= MinMaxConcurrent && parsedEnv <= MaxMaxConcurrent {
			effectiveMax = parsedEnv
			queueEnvOverride = true
		}
	}

	// Storage settings defaults
	defaultDownloadDir := s.fallbackDownloadDir
	if valStr, err := s.repo.Get(ctx, KeyDefaultDownloadDirectory); err == nil && valStr != "" {
		defaultDownloadDir = valStr
	}

	tempDir := filepath.Join(s.fallbackDataDir, "tmp")
	if valStr, err := s.repo.Get(ctx, KeyTemporaryDirectory); err == nil && valStr != "" {
		tempDir = valStr
	}

	minFreeSpace := int64(DefaultMinFreeSpace)
	if valStr, err := s.repo.Get(ctx, KeyMinimumFreeSpaceBytes); err == nil && valStr != "" {
		if parsed, pErr := strconv.ParseInt(valStr, 10, 64); pErr == nil && parsed >= 0 {
			minFreeSpace = parsed
		}
	}

	defaultConflictPolicy := DefaultConflictPolicy
	if valStr, err := s.repo.Get(ctx, KeyDefaultConflictPolicy); err == nil && valStr != "" {
		defaultConflictPolicy = valStr
	}

	// Environment overrides for storage
	effectiveDefaultDownloadDir := defaultDownloadDir
	overrideDefaultDir := false
	if envVal := os.Getenv("DOWNLOAD_DIR"); envVal != "" {
		absEnv, err := filepath.Abs(envVal)
		if err == nil {
			effectiveDefaultDownloadDir = absEnv
			overrideDefaultDir = true
		}
	}

	effectiveTempDir := tempDir
	overrideTempDir := false
	if envVal := os.Getenv("TEMP_DIR"); envVal != "" {
		absEnv, err := filepath.Abs(envVal)
		if err == nil {
			effectiveTempDir = absEnv
			overrideTempDir = true
		}
	}

	effectiveMinFreeSpace := minFreeSpace
	overrideMinFreeSpace := false
	if envVal := os.Getenv("MIN_FREE_SPACE_BYTES"); envVal != "" {
		if parsedEnv, pErr := strconv.ParseInt(envVal, 10, 64); pErr == nil && parsedEnv >= 0 {
			effectiveMinFreeSpace = parsedEnv
			overrideMinFreeSpace = true
		}
	}

	effectiveDefaultConflictPolicy := defaultConflictPolicy
	overrideConflictPolicy := false
	if envVal := os.Getenv("DEFAULT_CONFLICT_POLICY"); envVal != "" {
		lowerEnv := strings.ToLower(envVal)
		if lowerEnv == "rename" || lowerEnv == "overwrite" || lowerEnv == "fail" {
			effectiveDefaultConflictPolicy = lowerEnv
			overrideConflictPolicy = true
		}
	}

	// QBittorrent settings
	persistedQBitURL := DefaultQBitURL
	if valStr, err := s.repo.Get(ctx, KeyQBitURL); err == nil && valStr != "" {
		persistedQBitURL = valStr
	}
	effectiveQBitURL := persistedQBitURL
	qbitURLEnvOverride := false
	if envVal := os.Getenv("QBIT_URL"); envVal != "" {
		effectiveQBitURL = envVal
		qbitURLEnvOverride = true
	}

	persistedQBitUser := DefaultQBitUsername
	if valStr, err := s.repo.Get(ctx, KeyQBitUsername); err == nil && valStr != "" {
		persistedQBitUser = valStr
	}
	effectiveQBitUser := persistedQBitUser
	qbitUserEnvOverride := false
	if envVal := os.Getenv("QBIT_USERNAME"); envVal != "" {
		effectiveQBitUser = envVal
		qbitUserEnvOverride = true
	}

	hasPassword := false
	qbitPassEnvOverride := false
	if envVal := os.Getenv("QBIT_PASSWORD"); envVal != "" {
		hasPassword = true
		qbitPassEnvOverride = true
	} else if s.secrets != nil && s.secrets.Available() {
		has, hasErr := s.secrets.Has(ctx, SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass)
		if hasErr != nil {
			return nil, fmt.Errorf("check protected %s: %w", SecretFieldQBitPass, hasErr)
		}
		hasPassword = has
	}

	qbSettings := QBitSettings{
		URL:                         effectiveQBitURL,
		Username:                    effectiveQBitUser,
		HasPassword:                 hasPassword,
		URLEnvironmentOverride:      qbitURLEnvOverride,
		UsernameEnvironmentOverride: qbitUserEnvOverride,
		PasswordEnvironmentOverride: qbitPassEnvOverride,
	}

	nw, torrent, overrides, applicationResults, err := s.getPowerSettings(ctx)
	if err != nil {
		return nil, err
	}
	automaticTorrent := ""
	if s.automaticTorrent != nil {
		automaticTorrent = s.automaticTorrent()
	}
	automaticDirect := ""
	var aria2 *EngineContact
	if s.automaticDirect != nil {
		automaticDirect, aria2 = s.automaticDirect(), s.aria2()
	}
	return &AppSettings{
		TorrentEngineAutomatic: automaticTorrent,
		DirectEngineAutomatic:  automaticDirect,
		Aria2:                  aria2,
		Queue: QueueSettings{
			MaxConcurrentDownloads:          persistedMax,
			EffectiveMaxConcurrentDownloads: effectiveMax,
			EnvironmentOverride:             queueEnvOverride,
		},
		Storage: StorageSettings{
			DefaultDownloadDirectory:          defaultDownloadDir,
			EffectiveDefaultDownloadDirectory: effectiveDefaultDownloadDir,
			TemporaryDirectory:                tempDir,
			EffectiveTemporaryDirectory:       effectiveTempDir,
			MinimumFreeSpaceBytes:             minFreeSpace,
			EffectiveMinimumFreeSpaceBytes:    effectiveMinFreeSpace,
			DefaultConflictPolicy:             defaultConflictPolicy,
			EffectiveDefaultConflictPolicy:    effectiveDefaultConflictPolicy,
			Overrides: StorageOverrides{
				DefaultDownloadDirectory: overrideDefaultDir,
				TemporaryDirectory:       overrideTempDir,
				MinimumFreeSpaceBytes:    overrideMinFreeSpace,
				DefaultConflictPolicy:    overrideConflictPolicy,
			},
		},
		Network:            nw,
		Torrent:            torrent,
		QBittorrent:        qbSettings,
		DownloadHours:      s.DownloadHours(ctx),
		Overrides:          overrides,
		ApplicationResults: applicationResults,
	}, nil
}

func (s *SettingsService) UpdatePowerSettings(ctx context.Context, req *UpdateSettingsRequest) (*AppSettings, error) {
	current, err := s.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	nw, torrent := current.Network, current.Torrent
	if req.Network != nil {
		v := req.Network
		if v.GlobalDownloadLimitBytesPerSecond != nil {
			nw.GlobalDownloadLimitBytesPerSecond = *v.GlobalDownloadLimitBytesPerSecond
		}
		if v.Proxy != nil {
			hasPassword := nw.Proxy.HasPassword
			secretSource := nw.Proxy.SecretSource
			nw.Proxy = *v.Proxy
			if !v.ClearProxyPassword && (v.ProxyPassword == nil || *v.ProxyPassword == "") {
				nw.Proxy.HasPassword = hasPassword
				nw.Proxy.SecretSource = secretSource
			}
		}
		if v.UserAgent != nil {
			nw.UserAgent = strings.TrimSpace(*v.UserAgent)
		}
		if v.HTTPHeaders != nil {
			nw.HTTPHeaders = append([]networkpolicy.HTTPHeader(nil), (*v.HTTPHeaders)...)
		}
		if v.RetryPolicy != nil {
			nw.RetryPolicy = *v.RetryPolicy
		}
		if v.TimeoutPolicy != nil {
			nw.TimeoutPolicy = *v.TimeoutPolicy
		}
		if v.DirectConnections != nil {
			nw.DirectConnections = *v.DirectConnections
		}
		if v.DirectEngine != nil {
			if !networkpolicy.ValidDirectEngine(*v.DirectEngine) {
				return nil, fmt.Errorf("invalid direct download engine %q", *v.DirectEngine)
			}
			nw.DirectEngine = *v.DirectEngine
		}
		if v.TorrentEngine != nil {
			if !networkpolicy.ValidTorrentEngine(*v.TorrentEngine) {
				return nil, fmt.Errorf("invalid torrent engine %q", *v.TorrentEngine)
			}
			nw.TorrentEngine = *v.TorrentEngine
		}
	}
	if req.Torrent != nil {
		v := req.Torrent
		if v.DownloadLimitBytesPerSecond != nil {
			torrent.DownloadLimitBytesPerSecond = *v.DownloadLimitBytesPerSecond
		}
		if v.UploadLimitBytesPerSecond != nil {
			torrent.UploadLimitBytesPerSecond = *v.UploadLimitBytesPerSecond
		}
		if v.SeedingPolicy != nil {
			torrent.SeedingPolicy = *v.SeedingPolicy
		}
		if v.ApplyTrackerSubscriptionsToNewTorrents != nil {
			torrent.ApplyTrackerSubscriptionsToNewTorrents = *v.ApplyTrackerSubscriptionsToNewTorrents
		}
		if v.ManageQBitGlobalNetworkSettings != nil {
			torrent.ManageQBitGlobalNetworkSettings = *v.ManageQBitGlobalNetworkSettings
		}
	}
	// ExternalUserManaged mode: global daemon settings are unavailable in shared mode.
	torrent.ManageQBitGlobalNetworkSettings = false
	policy := networkpolicy.JobNetworkPolicy{
		DownloadLimitBytesPerSecond: nw.GlobalDownloadLimitBytesPerSecond,
		Proxy:                       nw.Proxy, UserAgent: nw.UserAgent, HTTPHeaders: nw.HTTPHeaders,
		RetryPolicy: nw.RetryPolicy, TimeoutPolicy: nw.TimeoutPolicy,
		DirectConnections: &nw.DirectConnections,
	}
	if err := networkpolicy.ValidateNetworkPolicy(&policy); err != nil {
		return nil, err
	}
	if err := networkpolicy.ValidateBandwidth(torrent.DownloadLimitBytesPerSecond); err != nil {
		return nil, err
	}
	if err := networkpolicy.ValidateBandwidth(torrent.UploadLimitBytesPerSecond); err != nil {
		return nil, err
	}
	if err := networkpolicy.ValidateSeeding(torrent.SeedingPolicy); err != nil {
		return nil, err
	}
	if torrent.ManageQBitGlobalNetworkSettings {
		if nw.Proxy.Mode == networkpolicy.ProxyModeSystem {
			return nil, fmt.Errorf("managed qBittorrent proxy does not support system proxy mode")
		}
		if nw.Proxy.Mode == networkpolicy.ProxyModeCustom && nw.Proxy.Protocol == networkpolicy.ProxyProtocolHTTPS {
			return nil, fmt.Errorf("managed qBittorrent proxy supports only HTTP and SOCKS5")
		}
	}

	if req.Network != nil {
		if req.Network.ClearProxyPassword {
			if s.secrets != nil {
				if err := s.secrets.Delete(ctx, "settings", "global", "proxy_password"); err != nil {
					return nil, err
				}
			}
			nw.Proxy.HasPassword = false
		} else if req.Network.ProxyPassword != nil && *req.Network.ProxyPassword != "" {
			if s.secrets == nil || !s.secrets.Available() {
				return nil, securestore.ErrUnavailable
			}
			if err := s.secrets.Put(ctx, "settings", "global", "proxy_password", *req.Network.ProxyPassword); err != nil {
				return nil, err
			}
			nw.Proxy.HasPassword = true
		}
		for i := range nw.HTTPHeaders {
			h := &nw.HTTPHeaders[i]
			field := "header:" + strings.ToLower(h.Name)
			if h.Sensitive {
				if h.ClearValue {
					if s.secrets != nil {
						if err := s.secrets.Delete(ctx, "settings", "global", field); err != nil {
							return nil, err
						}
					}
					h.HasValue = false
					h.Value = ""
					h.ClearValue = false
				} else if h.Value != "" {
					if s.secrets == nil || !s.secrets.Available() {
						return nil, securestore.ErrUnavailable
					}
					if err := s.secrets.Put(ctx, "settings", "global", field, h.Value); err != nil {
						return nil, err
					}
					h.HasValue = true
					h.Value = ""
				} else if s.secrets != nil {
					has, _ := s.secrets.Has(ctx, "settings", "global", field)
					h.HasValue = has
				}
			}
		}
	}
	if req.QBittorrent != nil {
		q := req.QBittorrent
		if q.URL != nil {
			normURL, err := ValidateQBitEndpoint(*q.URL)
			if err != nil {
				return nil, err
			}
			if err := s.repo.Set(ctx, KeyQBitURL, normURL); err != nil {
				return nil, fmt.Errorf("persist qbittorrent_url: %w", err)
			}
		}
		if q.Username != nil {
			trimmedUser := strings.TrimSpace(*q.Username)
			if trimmedUser == "" {
				return nil, errors.New("qbittorrent username cannot be empty")
			}
			if err := s.repo.Set(ctx, KeyQBitUsername, trimmedUser); err != nil {
				return nil, fmt.Errorf("persist qbittorrent_username: %w", err)
			}
		}
		if q.ClearPassword {
			if s.secrets == nil || !s.secrets.Available() {
				return nil, securestore.ErrUnavailable
			}
			if err := s.secrets.Delete(ctx, SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass); err != nil {
				return nil, err
			}
		} else if q.Password != nil && *q.Password != "" {
			if s.secrets == nil || !s.secrets.Available() {
				return nil, securestore.ErrUnavailable
			}
			if err := s.secrets.Put(ctx, SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, *q.Password); err != nil {
				return nil, err
			}
		}
	}
	data, err := json.Marshal(persistedPowerSettings{Network: nw, Torrent: torrent})
	if err != nil {
		return nil, err
	}
	if err := s.repo.Set(ctx, KeyV07PowerSettings, string(data)); err != nil {
		return nil, fmt.Errorf("persist V0.7 settings: %w", err)
	}
	return s.GetSettings(ctx)
}

// ValidateUpdate checks the complete settings request before any scope is persisted.
func (s *SettingsService) ValidateUpdate(ctx context.Context, req *UpdateSettingsRequest) error {
	if req == nil {
		return nil
	}
	if req.Queue != nil && (req.Queue.MaxConcurrentDownloads < MinMaxConcurrent || req.Queue.MaxConcurrentDownloads > MaxMaxConcurrent) {
		return fmt.Errorf("maxConcurrentDownloads must be between %d and %d", MinMaxConcurrent, MaxMaxConcurrent)
	}
	if req.DownloadHours != nil {
		if err := req.DownloadHours.Validate(); err != nil {
			return fmt.Errorf("download times: %w", err)
		}
	}
	if req.Storage != nil {
		storage := req.Storage
		for name, value := range map[string]*string{
			"defaultDownloadDirectory": storage.DefaultDownloadDirectory,
			"temporaryDirectory":       storage.TemporaryDirectory,
		} {
			if value != nil {
				if strings.TrimSpace(*value) == "" {
					return fmt.Errorf("%s cannot be empty", name)
				}
				if _, err := filepath.Abs(filepath.Clean(*value)); err != nil {
					return fmt.Errorf("invalid %s path", name)
				}
			}
		}
		if storage.MinimumFreeSpaceBytes != nil && *storage.MinimumFreeSpaceBytes < 0 {
			return fmt.Errorf("minimumFreeSpaceBytes cannot be negative")
		}
		if storage.DefaultConflictPolicy != nil {
			policy := strings.ToLower(strings.TrimSpace(*storage.DefaultConflictPolicy))
			if policy != "rename" && policy != "overwrite" && policy != "fail" {
				return fmt.Errorf("defaultConflictPolicy must be rename, overwrite, or fail")
			}
		}
	}
	if req.Torrent != nil && req.Torrent.ManageQBitGlobalNetworkSettings != nil && *req.Torrent.ManageQBitGlobalNetworkSettings {
		return errors.New("global qBittorrent network settings are unavailable while using a shared, user-managed qBittorrent instance")
	}
	if req.QBittorrent != nil {
		q := req.QBittorrent
		if q.URL != nil {
			if _, err := ValidateQBitEndpoint(*q.URL); err != nil {
				return err
			}
		}
		if q.Username != nil && strings.TrimSpace(*q.Username) == "" {
			return errors.New("qbittorrent username cannot be empty")
		}
		if (q.ClearPassword || (q.Password != nil && *q.Password != "")) && (s.secrets == nil || !s.secrets.Available()) {
			return securestore.ErrUnavailable
		}
	}
	if req.Network == nil && req.Torrent == nil {
		return nil
	}
	current, err := s.GetSettings(ctx)
	if err != nil {
		return err
	}
	nw, torrent := current.Network, current.Torrent
	if req.Network != nil {
		value := req.Network
		if value.GlobalDownloadLimitBytesPerSecond != nil {
			nw.GlobalDownloadLimitBytesPerSecond = *value.GlobalDownloadLimitBytesPerSecond
		}
		if value.Proxy != nil {
			nw.Proxy = *value.Proxy
		}
		if value.UserAgent != nil {
			nw.UserAgent = strings.TrimSpace(*value.UserAgent)
		}
		if value.HTTPHeaders != nil {
			nw.HTTPHeaders = append([]networkpolicy.HTTPHeader(nil), (*value.HTTPHeaders)...)
		}
		if value.RetryPolicy != nil {
			nw.RetryPolicy = *value.RetryPolicy
		}
		if value.TimeoutPolicy != nil {
			nw.TimeoutPolicy = *value.TimeoutPolicy
		}
		if value.DirectConnections != nil {
			nw.DirectConnections = *value.DirectConnections
		}
		if value.DirectEngine != nil && !networkpolicy.ValidDirectEngine(*value.DirectEngine) {
			return fmt.Errorf("invalid direct download engine %q", *value.DirectEngine)
		}
		if value.TorrentEngine != nil && !networkpolicy.ValidTorrentEngine(*value.TorrentEngine) {
			return fmt.Errorf("invalid torrent engine %q", *value.TorrentEngine)
		}
		if value.ProxyPassword != nil && *value.ProxyPassword != "" && (s.secrets == nil || !s.secrets.Available()) {
			return securestore.ErrUnavailable
		}
		for _, header := range nw.HTTPHeaders {
			if networkpolicy.IsSensitiveHeader(header.Name) && header.Value != "" && (s.secrets == nil || !s.secrets.Available()) {
				return securestore.ErrUnavailable
			}
		}
	}
	if req.Torrent != nil {
		value := req.Torrent
		if value.DownloadLimitBytesPerSecond != nil {
			torrent.DownloadLimitBytesPerSecond = *value.DownloadLimitBytesPerSecond
		}
		if value.UploadLimitBytesPerSecond != nil {
			torrent.UploadLimitBytesPerSecond = *value.UploadLimitBytesPerSecond
		}
		if value.SeedingPolicy != nil {
			torrent.SeedingPolicy = *value.SeedingPolicy
		}
		if value.ManageQBitGlobalNetworkSettings != nil {
			torrent.ManageQBitGlobalNetworkSettings = *value.ManageQBitGlobalNetworkSettings
		}
	}
	policy := networkpolicy.JobNetworkPolicy{
		DownloadLimitBytesPerSecond: nw.GlobalDownloadLimitBytesPerSecond,
		Proxy:                       nw.Proxy, UserAgent: nw.UserAgent, HTTPHeaders: nw.HTTPHeaders,
		RetryPolicy: nw.RetryPolicy, TimeoutPolicy: nw.TimeoutPolicy,
		DirectConnections: &nw.DirectConnections,
	}
	if err := networkpolicy.ValidateNetworkPolicy(&policy); err != nil {
		return err
	}
	if err := networkpolicy.ValidateBandwidth(torrent.DownloadLimitBytesPerSecond); err != nil {
		return err
	}
	if err := networkpolicy.ValidateBandwidth(torrent.UploadLimitBytesPerSecond); err != nil {
		return err
	}
	if err := networkpolicy.ValidateSeeding(torrent.SeedingPolicy); err != nil {
		return err
	}
	if torrent.ManageQBitGlobalNetworkSettings &&
		(nw.Proxy.Mode == networkpolicy.ProxyModeSystem ||
			(nw.Proxy.Mode == networkpolicy.ProxyModeCustom && nw.Proxy.Protocol == networkpolicy.ProxyProtocolHTTPS)) {
		return fmt.Errorf("managed qBittorrent proxy supports only disabled, HTTP, or SOCKS5")
	}
	return nil
}

// ResolveJobPolicy makes the network policy a new job is stored with and the one its engine starts with. What the user
// did not choose for the job is marked as inherited. The stored policy never contains a secret. A torrent has no proxy
// here, because qBittorrent uses its own.
func (s *SettingsService) ResolveJobPolicy(ctx context.Context, jobID, jobType string, override *networkpolicy.JobNetworkPolicyOverride) (networkpolicy.JobNetworkPolicy, *networkpolicy.RuntimePolicy, error) {
	return s.resolveJobPolicy(ctx, jobID, jobType, jobType != "torrent", override)
}

// ResolveJobPolicyWithProxy is ResolveJobPolicy for an engine that uses the proxy of the job, also for a torrent.
func (s *SettingsService) ResolveJobPolicyWithProxy(ctx context.Context, jobID, jobType string, override *networkpolicy.JobNetworkPolicyOverride) (networkpolicy.JobNetworkPolicy, *networkpolicy.RuntimePolicy, error) {
	return s.resolveJobPolicy(ctx, jobID, jobType, true, override)
}

func (s *SettingsService) resolveJobPolicy(ctx context.Context, jobID, jobType string, usesProxy bool, override *networkpolicy.JobNetworkPolicyOverride) (networkpolicy.JobNetworkPolicy, *networkpolicy.RuntimePolicy, error) {
	st, err := s.GetSettings(ctx)
	if err != nil {
		return networkpolicy.JobNetworkPolicy{}, nil, err
	}
	if override == nil {
		override = &networkpolicy.JobNetworkPolicyOverride{}
	}
	if jobType == "torrent" && ((override.Proxy != nil && !usesProxy) || override.UserAgent != nil || override.HTTPHeaders != nil ||
		override.RetryPolicy != nil || override.TimeoutPolicy != nil || override.DirectConnections != nil) {
		return networkpolicy.JobNetworkPolicy{}, nil, fmt.Errorf("requested network control is not supported for torrent jobs")
	}
	if jobType != "torrent" && override.UploadLimitBytesPerSecond != nil {
		return networkpolicy.JobNetworkPolicy{}, nil, fmt.Errorf("per-job upload limits are supported only for torrent jobs")
	}
	if jobType == "media" && override.DirectConnections != nil {
		return networkpolicy.JobNetworkPolicy{}, nil, fmt.Errorf("connection split controls are unsupported for media jobs")
	}

	p := networkpolicy.JobNetworkPolicy{
		Proxy: st.Network.Proxy, UserAgent: st.Network.UserAgent,
		HTTPHeaders: append([]networkpolicy.HTTPHeader(nil), st.Network.HTTPHeaders...),
		RetryPolicy: st.Network.RetryPolicy, TimeoutPolicy: st.Network.TimeoutPolicy,
		Inherited: []string{},
	}
	inherit := func(part string, chosen bool) {
		if !chosen && (jobType != "torrent" || (part == networkpolicy.PartProxy && usesProxy)) {
			p.Inherited = append(p.Inherited, part)
		}
	}
	switch jobType {
	case "torrent":
		p.DownloadLimitBytesPerSecond = st.Torrent.DownloadLimitBytesPerSecond
		p.UploadLimitBytesPerSecond = st.Torrent.UploadLimitBytesPerSecond
		if !usesProxy {
			p.Proxy = networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}
		}
	case "download":
		direct := st.Network.DirectConnections
		p.DirectConnections = &direct
		inherit(networkpolicy.PartDirectConnections, override.DirectConnections != nil)
	}
	if override.DownloadLimitBytesPerSecond != nil {
		p.DownloadLimitBytesPerSecond = *override.DownloadLimitBytesPerSecond
	}
	if override.UploadLimitBytesPerSecond != nil {
		p.UploadLimitBytesPerSecond = *override.UploadLimitBytesPerSecond
	}
	newPassword := override.ProxyPassword != nil && *override.ProxyPassword != ""
	ownProxy := override.Proxy != nil || newPassword || override.ClearProxyPassword
	if override.Proxy != nil {
		proxy := *override.Proxy
		// Whether there is a password is known here, not by the client.
		proxy.HasPassword, proxy.SecretSource = false, ""
		if proxy.SameServer(st.Network.Proxy) && !newPassword && !override.ClearProxyPassword {
			// The proxy of Settings, sent without its password: the client only knows that there is one.
			proxy.HasPassword, proxy.SecretSource = st.Network.Proxy.HasPassword, st.Network.Proxy.SecretSource
			if len(proxy.NoProxy) == 0 || slices.Equal(proxy.NoProxy, st.Network.Proxy.NoProxy) {
				proxy, ownProxy = st.Network.Proxy, false
			}
		}
		p.Proxy = proxy
	}
	inherit(networkpolicy.PartProxy, ownProxy)
	if override.UserAgent != nil {
		p.UserAgent = *override.UserAgent
	}
	inherit(networkpolicy.PartUserAgent, override.UserAgent != nil)
	if override.HTTPHeaders != nil {
		p.HTTPHeaders = append([]networkpolicy.HTTPHeader(nil), (*override.HTTPHeaders)...)
	}
	inherit(networkpolicy.PartHTTPHeaders, override.HTTPHeaders != nil)
	if override.RetryPolicy != nil {
		p.RetryPolicy = *override.RetryPolicy
	}
	inherit(networkpolicy.PartRetryPolicy, override.RetryPolicy != nil)
	if override.TimeoutPolicy != nil {
		p.TimeoutPolicy = *override.TimeoutPolicy
	}
	inherit(networkpolicy.PartTimeoutPolicy, override.TimeoutPolicy != nil)
	if override.DirectConnections != nil {
		direct := *override.DirectConnections
		p.DirectConnections = &direct
	}
	if err := networkpolicy.ValidateNetworkPolicy(&p); err != nil {
		return p, nil, err
	}

	if newPassword {
		if s.secrets == nil || !s.secrets.Available() {
			return p, nil, securestore.ErrUnavailable
		}
		p.Proxy.HasPassword = true
		p.Proxy.SecretSource = "encrypted"
		if err := s.secrets.Put(ctx, "job", jobID, "proxy_password", *override.ProxyPassword); err != nil {
			return p, nil, err
		}
	} else if override.ClearProxyPassword {
		p.Proxy.HasPassword = false
		p.Proxy.SecretSource = ""
		if s.secrets != nil {
			if err := s.secrets.Delete(ctx, "job", jobID, "proxy_password"); err != nil {
				return p, nil, err
			}
		}
	}
	for i := range p.HTTPHeaders {
		h := &p.HTTPHeaders[i]
		if !h.Sensitive {
			continue
		}
		if h.ClearValue {
			h.Value = ""
			h.HasValue = false
			h.ClearValue = false
			if s.secrets != nil {
				if err := s.secrets.Delete(ctx, "job", jobID, "header:"+strings.ToLower(h.Name)); err != nil {
					return p, nil, err
				}
			}
			continue
		}
		value := h.Value
		if value == "" && s.secrets != nil {
			value, _ = s.secrets.Get(ctx, "settings", "global", "header:"+strings.ToLower(h.Name))
		}
		if value != "" {
			if s.secrets == nil || !s.secrets.Available() {
				return p, nil, securestore.ErrUnavailable
			}
			if err := s.secrets.Put(ctx, "job", jobID, "header:"+strings.ToLower(h.Name), value); err != nil {
				return p, nil, err
			}
			h.HasValue = true
			h.Value = ""
		}
	}
	if override.SignIn != "" {
		if err := s.SetJobSignIn(ctx, jobID, override.SignIn); err != nil {
			return p, nil, err
		}
		p.HasSignIn = true
	}
	// Most downloads work without it, so a problem with storing it does not stop the download.
	if override.Referrer != "" && s.secrets != nil && s.secrets.Available() {
		if err := s.secrets.Put(ctx, "job", jobID, secretReferrer, override.Referrer); err != nil {
			log.Printf("settings: the page of job %s is not stored: %v", jobID, err)
		} else {
			p.HasReferrer = true
		}
	}
	runtime, err := s.RuntimePolicyForJob(ctx, jobID, p)
	if err != nil {
		return p, nil, err
	}
	return p, runtime, nil
}

// Secrets of a job that are neither a header nor a proxy password.
const (
	secretReferrer = "referrer"
	secretSignIn   = "sign_in"
)

func isAuthorization(h networkpolicy.HTTPHeader) bool {
	return strings.EqualFold(strings.TrimSpace(h.Name), "Authorization")
}

// CanStoreSecrets reports whether passwords can be stored on this PC.
func (s *SettingsService) CanStoreSecrets() bool {
	return s.secrets != nil && s.secrets.Available()
}

// SetJobSignIn stores the Authorization that is made from the user name and password in the link of a job. It is used when
// the policy of the job has HasSignIn.
func (s *SettingsService) SetJobSignIn(ctx context.Context, jobID, authorization string) error {
	if !s.CanStoreSecrets() {
		return securestore.ErrUnavailable
	}
	return s.secrets.Put(ctx, "job", jobID, secretSignIn, authorization)
}

// PolicyForNewLink adapts the network policy of a job to its new link. When it leads to another server, the sign-in and the
// secret headers that the user entered for the old one are forgotten, and of the page the download came from only the
// site remains.
func (s *SettingsService) PolicyForNewLink(ctx context.Context, jobID string, p networkpolicy.JobNetworkPolicy, from, to *url.URL) (networkpolicy.JobNetworkPolicy, error) {
	if networkpolicy.SameServer(from, to) {
		return p, nil
	}
	var forgotten []string
	if p.HasSignIn {
		p.HasSignIn, forgotten = false, append(forgotten, secretSignIn)
	}
	if !p.Inherits(networkpolicy.PartHTTPHeaders) {
		p.HTTPHeaders = slices.DeleteFunc(slices.Clone(p.HTTPHeaders), func(h networkpolicy.HTTPHeader) bool {
			secret := h.Sensitive || networkpolicy.IsSensitiveHeader(h.Name)
			if secret {
				forgotten = append(forgotten, "header:"+strings.ToLower(h.Name))
			}
			return secret
		})
	}
	if p.HasReferrer {
		page := s.readSecret(ctx, "job", jobID, secretReferrer)
		site := networkpolicy.Referrer(page, to.String())
		if site == "" {
			p.HasReferrer, forgotten = false, append(forgotten, secretReferrer)
		} else if site != page {
			if err := s.secrets.Put(ctx, "job", jobID, secretReferrer, site); err != nil {
				return p, err
			}
		}
	}
	for _, field := range forgotten {
		if s.secrets == nil {
			break
		}
		if err := s.secrets.Delete(ctx, "job", jobID, field); err != nil {
			return p, err
		}
	}
	return p, nil
}

// RuntimePolicyForJob makes the policy an engine starts or continues a job with: the parts the user chose for the job,
// and the current Settings for the inherited ones. A secret that is missing or cannot be read is left out; the job then
// starts without it and the server or proxy says what is wrong.
func (s *SettingsService) RuntimePolicyForJob(ctx context.Context, jobID string, p networkpolicy.JobNetworkPolicy) (*networkpolicy.RuntimePolicy, error) {
	st, err := s.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	runtime := &networkpolicy.RuntimePolicy{HeaderValues: map[string]string{}}

	runtime.ProxyPassword = s.jobProxyPassword(ctx, jobID, p, st.Network.Proxy)
	if p.Inherits(networkpolicy.PartProxy) {
		p.Proxy = st.Network.Proxy
	}
	if p.Inherits(networkpolicy.PartUserAgent) {
		p.UserAgent = st.Network.UserAgent
	}
	headerScope, headerOwner := "job", jobID
	if p.Inherits(networkpolicy.PartHTTPHeaders) {
		p.HTTPHeaders = st.Network.HTTPHeaders
		headerScope, headerOwner = "settings", "global"
	}
	for _, h := range p.HTTPHeaders {
		value := h.Value
		if h.Sensitive {
			value = s.readSecret(ctx, headerScope, headerOwner, "header:"+strings.ToLower(h.Name))
		}
		if value != "" {
			runtime.HeaderValues[strings.ToLower(h.Name)] = value
		}
	}
	isReferer := func(h networkpolicy.HTTPHeader) bool { return strings.EqualFold(h.Name, "Referer") }
	if p.HasReferrer && !slices.ContainsFunc(p.HTTPHeaders, isReferer) {
		if value := s.readSecret(ctx, "job", jobID, secretReferrer); value != "" {
			p.HTTPHeaders = append(slices.Clone(p.HTTPHeaders), networkpolicy.HTTPHeader{Name: "Referer", Sensitive: true, HasValue: true})
			runtime.HeaderValues["referer"] = value
		}
	}
	if p.HasSignIn {
		if value := s.readSecret(ctx, "job", jobID, secretSignIn); value != "" {
			p.HTTPHeaders = append(slices.DeleteFunc(slices.Clone(p.HTTPHeaders), isAuthorization), networkpolicy.HTTPHeader{Name: "Authorization", Sensitive: true, HasValue: true})
			runtime.HeaderValues["authorization"] = value
		}
	}
	if p.Inherits(networkpolicy.PartRetryPolicy) {
		p.RetryPolicy = st.Network.RetryPolicy
	}
	if p.Inherits(networkpolicy.PartTimeoutPolicy) {
		p.TimeoutPolicy = st.Network.TimeoutPolicy
	}
	if p.Inherits(networkpolicy.PartDirectConnections) {
		direct := st.Network.DirectConnections
		p.DirectConnections = &direct
	}
	runtime.Policy = p
	return runtime, nil
}

// jobProxyPassword finds the password for a job's proxy: the one entered for the job, else the one of Settings when the
// job uses that same proxy. The password of Settings is never given to another proxy.
func (s *SettingsService) jobProxyPassword(ctx context.Context, jobID string, p networkpolicy.JobNetworkPolicy, settingsProxy networkpolicy.ProxyPolicy) string {
	if !p.Inherits(networkpolicy.PartProxy) {
		if p.Proxy.HasPassword {
			if password := s.readSecret(ctx, "job", jobID, "proxy_password"); password != "" {
				return password
			}
		} else if p.Inherited != nil {
			return "" // the user wants none; jobs added before 0.9.3 do not say
		}
		if !p.Proxy.SameServer(settingsProxy) {
			return ""
		}
	}
	if settingsProxy.SecretSource == "environment" {
		return os.Getenv("DEFAULT_PROXY_PASSWORD")
	}
	if settingsProxy.HasPassword {
		return s.readSecret(ctx, "settings", "global", "proxy_password")
	}
	return ""
}

// readSecret returns a stored secret, or "" when there is none or it cannot be read.
func (s *SettingsService) readSecret(ctx context.Context, scope, owner, field string) string {
	if s.secrets == nil {
		return ""
	}
	value, err := s.secrets.Get(ctx, scope, owner, field)
	if err != nil {
		log.Printf("settings: the stored %s for %s %s cannot be read: %v", field, scope, owner, err)
		return ""
	}
	return value
}

func (s *SettingsService) RuntimeGlobalNetworkPolicy(ctx context.Context) (*networkpolicy.RuntimePolicy, error) {
	settings, err := s.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	policy := networkpolicy.JobNetworkPolicy{
		Proxy: settings.Network.Proxy, UserAgent: settings.Network.UserAgent,
		HTTPHeaders: settings.Network.HTTPHeaders, RetryPolicy: settings.Network.RetryPolicy,
		TimeoutPolicy: settings.Network.TimeoutPolicy,
	}
	runtime := &networkpolicy.RuntimePolicy{Policy: policy, HeaderValues: map[string]string{}}
	if policy.Proxy.HasPassword {
		if policy.Proxy.SecretSource == "environment" {
			runtime.ProxyPassword = os.Getenv("DEFAULT_PROXY_PASSWORD")
		} else if s.secrets != nil {
			runtime.ProxyPassword, err = s.secrets.Get(ctx, "settings", "global", "proxy_password")
			if err != nil {
				return nil, err
			}
		}
	}
	return runtime, nil
}

// EffectiveMaxConcurrentDownloads returns the active capacity limit directly.
func (s *SettingsService) EffectiveMaxConcurrentDownloads(ctx context.Context) int {
	appSettings, err := s.GetSettings(ctx)
	if err != nil {
		return DefaultMaxConcurrent
	}
	return appSettings.Queue.EffectiveMaxConcurrentDownloads
}

// UpdateQueueSettings validates and persists user queue settings.
func (s *SettingsService) UpdateQueueSettings(ctx context.Context, maxConcurrent int) (*AppSettings, error) {
	if maxConcurrent < MinMaxConcurrent || maxConcurrent > MaxMaxConcurrent {
		return nil, fmt.Errorf("maxConcurrentDownloads must be between %d and %d", MinMaxConcurrent, MaxMaxConcurrent)
	}

	if err := s.repo.Set(ctx, KeyMaxConcurrentDownloads, strconv.Itoa(maxConcurrent)); err != nil {
		return nil, fmt.Errorf("persist maxConcurrentDownloads: %w", err)
	}

	return s.GetSettings(ctx)
}

// UpdateStorageSettings validates and persists storage settings.
func (s *SettingsService) UpdateStorageSettings(ctx context.Context, req *UpdateSettingsRequest) (*AppSettings, error) {
	if req == nil || req.Storage == nil {
		return s.GetSettings(ctx)
	}

	st := req.Storage

	if st.DefaultDownloadDirectory != nil {
		pathStr := strings.TrimSpace(*st.DefaultDownloadDirectory)
		if pathStr == "" {
			return nil, fmt.Errorf("defaultDownloadDirectory cannot be empty")
		}
		cleaned := filepath.Clean(pathStr)
		absPath, err := filepath.Abs(cleaned)
		if err != nil {
			return nil, fmt.Errorf("invalid defaultDownloadDirectory path: %w", err)
		}
		if err := os.MkdirAll(absPath, 0755); err != nil {
			return nil, fmt.Errorf("cannot create or access defaultDownloadDirectory %s: %w", absPath, err)
		}
		if err := s.repo.Set(ctx, KeyDefaultDownloadDirectory, absPath); err != nil {
			return nil, fmt.Errorf("persist defaultDownloadDirectory: %w", err)
		}
	}

	if st.TemporaryDirectory != nil {
		pathStr := strings.TrimSpace(*st.TemporaryDirectory)
		if pathStr == "" {
			return nil, fmt.Errorf("temporaryDirectory cannot be empty")
		}
		cleaned := filepath.Clean(pathStr)
		absPath, err := filepath.Abs(cleaned)
		if err != nil {
			return nil, fmt.Errorf("invalid temporaryDirectory path: %w", err)
		}
		if err := os.MkdirAll(absPath, 0755); err != nil {
			return nil, fmt.Errorf("cannot create or access temporaryDirectory %s: %w", absPath, err)
		}
		if err := s.repo.Set(ctx, KeyTemporaryDirectory, absPath); err != nil {
			return nil, fmt.Errorf("persist temporaryDirectory: %w", err)
		}
	}

	if st.MinimumFreeSpaceBytes != nil {
		val := *st.MinimumFreeSpaceBytes
		if val < 0 {
			return nil, fmt.Errorf("minimumFreeSpaceBytes cannot be negative")
		}
		if err := s.repo.Set(ctx, KeyMinimumFreeSpaceBytes, strconv.FormatInt(val, 10)); err != nil {
			return nil, fmt.Errorf("persist minimumFreeSpaceBytes: %w", err)
		}
	}

	if st.DefaultConflictPolicy != nil {
		pol := strings.ToLower(strings.TrimSpace(*st.DefaultConflictPolicy))
		if pol != "rename" && pol != "overwrite" && pol != "fail" {
			return nil, fmt.Errorf("defaultConflictPolicy must be rename, overwrite, or fail")
		}
		if err := s.repo.Set(ctx, KeyDefaultConflictPolicy, pol); err != nil {
			return nil, fmt.Errorf("persist defaultConflictPolicy: %w", err)
		}
	}

	return s.GetSettings(ctx)
}

// GetCloseToTray retrieves the persisted close-to-tray preference.
// Missing or unparseable values default to DefaultCloseToTray (true).
func (s *SettingsService) GetCloseToTray(ctx context.Context) (bool, error) {
	valStr, err := s.repo.Get(ctx, KeyCloseToTray)
	if err != nil || valStr == "" {
		return DefaultCloseToTray, nil
	}
	parsed, err := strconv.ParseBool(valStr)
	if err != nil {
		return DefaultCloseToTray, nil
	}
	return parsed, nil
}

// SetCloseToTray persists the close-to-tray preference.
func (s *SettingsService) SetCloseToTray(ctx context.Context, enabled bool) error {
	return s.repo.Set(ctx, KeyCloseToTray, strconv.FormatBool(enabled))
}
