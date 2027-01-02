package networkpolicy

import (
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

const MaxSafeInteger int64 = 9007199254740991

type ProxyMode string

const (
	ProxyModeDisabled ProxyMode = "disabled"
	ProxyModeSystem   ProxyMode = "system"
	ProxyModeCustom   ProxyMode = "custom"
)

type ProxyProtocol string

const (
	ProxyProtocolHTTP   ProxyProtocol = "http"
	ProxyProtocolHTTPS  ProxyProtocol = "https"
	ProxyProtocolSOCKS5 ProxyProtocol = "socks5"
)

type ProxyPolicy struct {
	Mode         ProxyMode     `json:"mode"`
	Protocol     ProxyProtocol `json:"protocol,omitempty"`
	Host         string        `json:"host,omitempty"`
	Port         int           `json:"port,omitempty"`
	Username     string        `json:"username,omitempty"`
	HasPassword  bool          `json:"hasPassword,omitempty"`
	SecretSource string        `json:"secretSource,omitempty"`
	NoProxy      []string      `json:"noProxy,omitempty"`
}

type HTTPHeader struct {
	Name       string `json:"name"`
	Value      string `json:"value,omitempty"`
	HasValue   bool   `json:"hasValue,omitempty"`
	Sensitive  bool   `json:"sensitive,omitempty"`
	ClearValue bool   `json:"clearValue,omitempty"`
}

type RetryPolicy struct {
	MaxAttempts      int `json:"maxAttempts"`
	RetryWaitSeconds int `json:"retryWaitSeconds"`
}

type TimeoutPolicy struct {
	ConnectTimeoutSeconds int `json:"connectTimeoutSeconds"`
	RequestTimeoutSeconds int `json:"requestTimeoutSeconds"`
}

type DirectConnectionPolicy struct {
	Split                   int   `json:"split"`
	MaxConnectionsPerServer int   `json:"maxConnectionsPerServer"`
	MinSplitSizeBytes       int64 `json:"minSplitSizeBytes"`
}

// DefaultDirectConnections is the connection policy of a download when nothing else is configured: up to four connections
// to a server. The built-in engine uses them only for files that are large enough to gain from it.
func DefaultDirectConnections() DirectConnectionPolicy {
	return DirectConnectionPolicy{Split: 5, MaxConnectionsPerServer: 4, MinSplitSizeBytes: 20 << 20}
}

type JobNetworkPolicy struct {
	DownloadLimitBytesPerSecond int64                   `json:"downloadLimitBytesPerSecond"`
	UploadLimitBytesPerSecond   int64                   `json:"uploadLimitBytesPerSecond,omitempty"`
	Proxy                       ProxyPolicy             `json:"proxy"`
	UserAgent                   string                  `json:"userAgent,omitempty"`
	HTTPHeaders                 []HTTPHeader            `json:"httpHeaders,omitempty"`
	RetryPolicy                 RetryPolicy             `json:"retryPolicy"`
	TimeoutPolicy               TimeoutPolicy           `json:"timeoutPolicy"`
	DirectConnections           *DirectConnectionPolicy `json:"directConnections,omitempty"`
	// Inherited names the parts the user did not choose for this job. Each start takes them from the current Settings;
	// the values above are those at the time the job was added. It is empty when the user chose every part, and nil only
	// for a job added before 0.9.3; omitzero keeps the two apart in the stored JSON.
	Inherited []string `json:"inherited,omitzero"`
	// HasReferrer says that the address of the page the download was started from is stored with the secrets of the job. It
	// is sent as Referer in addition to the headers above, unless they contain one.
	HasReferrer bool `json:"hasReferrer,omitempty"`
	// HasSignIn says that the user name and password of the link are stored with the secrets of the job. They are sent as
	// Authorization, instead of one in the headers above.
	HasSignIn bool `json:"hasSignIn,omitempty"`
	// FileName is the name that the browser found for the file, where the download comes from a browser. It is used when the
	// server tells none.
	FileName string `json:"fileName,omitempty"`
}

// Parts of a job's network policy that can come from Settings, as named in JobNetworkPolicy.Inherited.
const (
	PartProxy             = "proxy"
	PartUserAgent         = "userAgent"
	PartHTTPHeaders       = "httpHeaders"
	PartRetryPolicy       = "retryPolicy"
	PartTimeoutPolicy     = "timeoutPolicy"
	PartDirectConnections = "directConnections"
)

// Inherits reports whether part comes from the current Settings.
func (p JobNetworkPolicy) Inherits(part string) bool {
	return slices.Contains(p.Inherited, part)
}

// Address is host:port of a custom proxy. An IPv6 host may be stored with or without its brackets.
func (p ProxyPolicy) Address() string {
	return net.JoinHostPort(strings.Trim(p.Host, "[]"), strconv.Itoa(p.Port))
}

// SameServer reports whether both are the same custom proxy used with the same user name.
func (p ProxyPolicy) SameServer(other ProxyPolicy) bool {
	return p.Mode == ProxyModeCustom && other.Mode == ProxyModeCustom && p.Protocol == other.Protocol &&
		strings.EqualFold(p.Host, other.Host) && p.Port == other.Port && p.Username == other.Username
}

// JobNetworkPolicyOverride is used at creation time. Nil fields inherit defaults.
// A non-nil bandwidth value of zero explicitly means unlimited.
type JobNetworkPolicyOverride struct {
	DownloadLimitBytesPerSecond *int64                  `json:"downloadLimitBytesPerSecond,omitempty"`
	UploadLimitBytesPerSecond   *int64                  `json:"uploadLimitBytesPerSecond,omitempty"`
	Proxy                       *ProxyPolicy            `json:"proxy,omitempty"`
	ProxyPassword               *string                 `json:"proxyPassword,omitempty"`
	ClearProxyPassword          bool                    `json:"clearProxyPassword,omitempty"`
	UserAgent                   *string                 `json:"userAgent,omitempty"`
	HTTPHeaders                 *[]HTTPHeader           `json:"httpHeaders,omitempty"`
	RetryPolicy                 *RetryPolicy            `json:"retryPolicy,omitempty"`
	TimeoutPolicy               *TimeoutPolicy          `json:"timeoutPolicy,omitempty"`
	DirectConnections           *DirectConnectionPolicy `json:"directConnections,omitempty"`
	Referrer                    string                  `json:"-"` // page the download was started from (browser extension)
	SignIn                      string                  `json:"-"` // Authorization with the user name and password of the link
}

type SeedingMode string

const (
	SeedingModeNone            SeedingMode = "none"
	SeedingModeUnlimited       SeedingMode = "unlimited"
	SeedingModeRatio           SeedingMode = "ratio"
	SeedingModeDuration        SeedingMode = "duration"
	SeedingModeRatioOrDuration SeedingMode = "ratio_or_duration"
)

type SeedingPolicy struct {
	Mode             SeedingMode `json:"mode"`
	RatioLimit       *float64    `json:"ratioLimit,omitempty"`
	TimeLimitSeconds *int64      `json:"timeLimitSeconds,omitempty"`
}

type Tracker struct {
	URL    string `json:"url"`
	Status int    `json:"status,omitempty"`
	Msg    string `json:"msg,omitempty"`
}

type CapabilityState struct {
	Supported          bool     `json:"supported"`
	MutableNow         bool     `json:"mutableNow"`
	StartupOnly        bool     `json:"startupOnly,omitempty"`
	Reason             string   `json:"reason,omitempty"`
	SupportedProtocols []string `json:"supportedProtocols,omitempty"`
	SupportedFields    []string `json:"supportedFields,omitempty"`
}

type EngineCapabilities struct {
	Pause               bool            `json:"pause"`
	Resume              bool            `json:"resume"`
	Cancel              bool            `json:"cancel"`
	Retry               bool            `json:"retry"`
	GlobalDownloadLimit bool            `json:"globalDownloadLimit"`
	PerJobDownloadLimit bool            `json:"perJobDownloadLimit"`
	PerJobUploadLimit   bool            `json:"perJobUploadLimit"`
	Proxy               bool            `json:"proxy"`
	UserAgent           bool            `json:"userAgent"`
	CustomHeaders       bool            `json:"customHeaders"`
	RetryPolicy         bool            `json:"retryPolicy"`
	TimeoutPolicy       bool            `json:"timeoutPolicy"`
	Connections         bool            `json:"connections"`
	FileSelection       bool            `json:"fileSelection"`
	Trackers            bool            `json:"trackers"`
	SeedingPolicy       bool            `json:"seedingPolicy"`
	ProxyProtocols      []ProxyProtocol `json:"proxyProtocols,omitempty"`
	StartupOnly         map[string]bool `json:"startupOnly,omitempty"`
}

type JobCapabilities struct {
	Pause         CapabilityState `json:"pause"`
	Resume        CapabilityState `json:"resume"`
	Cancel        CapabilityState `json:"cancel"`
	Retry         CapabilityState `json:"retry"`
	DownloadLimit CapabilityState `json:"downloadLimit"`
	UploadLimit   CapabilityState `json:"uploadLimit"`
	Proxy         CapabilityState `json:"proxy"`
	UserAgent     CapabilityState `json:"userAgent"`
	CustomHeaders CapabilityState `json:"customHeaders"`
	RetryPolicy   CapabilityState `json:"retryPolicy"`
	TimeoutPolicy CapabilityState `json:"timeoutPolicy"`
	Connections   CapabilityState `json:"connections"`
	FileSelection CapabilityState `json:"fileSelection"`
	Trackers      CapabilityState `json:"trackers"`
	SeedingPolicy CapabilityState `json:"seedingPolicy"`
	// DirectLinks is the number of links whose engine can be chosen: plain web links.
	DirectLinks int `json:"directLinks,omitempty"`
}

type NetworkSettings struct {
	GlobalDownloadLimitBytesPerSecond int64                  `json:"globalDownloadLimitBytesPerSecond"`
	Proxy                             ProxyPolicy            `json:"proxy"`
	UserAgent                         string                 `json:"userAgent"`
	HTTPHeaders                       []HTTPHeader           `json:"httpHeaders"`
	RetryPolicy                       RetryPolicy            `json:"retryPolicy"`
	TimeoutPolicy                     TimeoutPolicy          `json:"timeoutPolicy"`
	DirectConnections                 DirectConnectionPolicy `json:"directConnections"`
	// DirectEngine selects the engine for new plain HTTP(S) downloads: "" (the startup default: the built-in engine,
	// or aria2 with DIRECT_ENGINE=aria2), "aria2", or "native_http" (built-in engine).
	DirectEngine string `json:"directEngine,omitempty"`
	// TorrentEngine selects the engine for new torrents: "" (automatic: the built-in engine, or qBittorrent for people
	// who already use it with GoDownloader), "torrent" (built-in) or "qbittorrent". Existing Jobs keep their engine.
	TorrentEngine string `json:"torrentEngine,omitempty"`
}

// Direct-download engine choices.
const (
	DirectEngineDefault = ""
	DirectEngineAria2   = "aria2"
	DirectEngineNative  = "native_http"
)

// TorrentEngine values.
const (
	TorrentEngineAutomatic   = ""
	TorrentEngineBuiltIn     = "torrent"
	TorrentEngineQBittorrent = "qbittorrent"
)

// ValidTorrentEngine reports whether v is an accepted TorrentEngine value.
func ValidTorrentEngine(v string) bool {
	return v == TorrentEngineAutomatic || v == TorrentEngineBuiltIn || v == TorrentEngineQBittorrent
}

// ValidDirectEngine reports whether v is an accepted DirectEngine value.
func ValidDirectEngine(v string) bool {
	return v == DirectEngineDefault || v == DirectEngineAria2 || v == DirectEngineNative
}

type TorrentSettings struct {
	DownloadLimitBytesPerSecond            int64         `json:"downloadLimitBytesPerSecond"`
	UploadLimitBytesPerSecond              int64         `json:"uploadLimitBytesPerSecond"`
	SeedingPolicy                          SeedingPolicy `json:"seedingPolicy"`
	ApplyTrackerSubscriptionsToNewTorrents bool          `json:"applyTrackerSubscriptionsToNewTorrents"`
	ManageQBitGlobalNetworkSettings        bool          `json:"manageQBitGlobalNetworkSettings"`
}

type RuntimePolicy struct {
	Policy        JobNetworkPolicy
	ProxyPassword string
	HeaderValues  map[string]string
}

type TrackerSource struct {
	ID                     string     `json:"id"`
	Name                   string     `json:"name"`
	URL                    string     `json:"url"`
	Enabled                bool       `json:"enabled"`
	RefreshIntervalSeconds int64      `json:"refreshIntervalSeconds"`
	LastCheckedAt          *time.Time `json:"lastCheckedAt,omitempty"`
	LastSuccessAt          *time.Time `json:"lastSuccessAt,omitempty"`
	ETag                   string     `json:"-"`
	LastModified           string     `json:"-"`
	LastError              string     `json:"lastError,omitempty"`
	TrackerCount           int        `json:"trackerCount"`
	CreatedAt              time.Time  `json:"createdAt"`
	UpdatedAt              time.Time  `json:"updatedAt"`
}

type TrackerSourceInput struct {
	Name                   string `json:"name"`
	URL                    string `json:"url"`
	Enabled                bool   `json:"enabled"`
	RefreshIntervalSeconds int64  `json:"refreshIntervalSeconds"`
}
