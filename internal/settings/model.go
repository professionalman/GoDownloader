package settings

import (
	"context"
	"time"

	"downloader/internal/hours"
	"downloader/internal/networkpolicy"
)

// ISettingsRepository defines the persistence interface for application settings.
type ISettingsRepository interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string) error
}

// QueueSettings represents the queue configuration settings.
type QueueSettings struct {
	MaxConcurrentDownloads          int  `json:"maxConcurrentDownloads"`
	EffectiveMaxConcurrentDownloads int  `json:"effectiveMaxConcurrentDownloads"`
	EnvironmentOverride             bool `json:"environmentOverride"`
}

// StorageOverrides indicates which storage settings have active environment overrides.
type StorageOverrides struct {
	DefaultDownloadDirectory bool `json:"defaultDownloadDirectory"`
	TemporaryDirectory       bool `json:"temporaryDirectory"`
	MinimumFreeSpaceBytes    bool `json:"minimumFreeSpaceBytes"`
	DefaultConflictPolicy    bool `json:"defaultConflictPolicy"`
}

// StorageSettings represents storage lifecycle configuration settings.
type StorageSettings struct {
	DefaultDownloadDirectory          string           `json:"defaultDownloadDirectory"`
	EffectiveDefaultDownloadDirectory string           `json:"effectiveDefaultDownloadDirectory"`
	TemporaryDirectory                string           `json:"temporaryDirectory"`
	EffectiveTemporaryDirectory       string           `json:"effectiveTemporaryDirectory"`
	MinimumFreeSpaceBytes             int64            `json:"minimumFreeSpaceBytes"`
	EffectiveMinimumFreeSpaceBytes    int64            `json:"effectiveMinimumFreeSpaceBytes"`
	DefaultConflictPolicy             string           `json:"defaultConflictPolicy"`
	EffectiveDefaultConflictPolicy    string           `json:"effectiveDefaultConflictPolicy"`
	Overrides                         StorageOverrides `json:"overrides"`
}

// QBitSettings represents safe, non-sensitive qBittorrent connection configuration facts.
// Passwords are write-only and never exposed in this DTO.
type QBitSettings struct {
	URL                         string `json:"url"`
	Username                    string `json:"username"`
	HasPassword                 bool   `json:"hasPassword"`
	URLEnvironmentOverride      bool   `json:"urlEnvironmentOverride"`
	UsernameEnvironmentOverride bool   `json:"usernameEnvironmentOverride"`
	PasswordEnvironmentOverride bool   `json:"passwordEnvironmentOverride"`
}

// AppSettings represents user-configurable application settings.
type AppSettings struct {
	Queue       QueueSettings                 `json:"queue"`
	Storage     StorageSettings               `json:"storage"`
	Network     networkpolicy.NetworkSettings `json:"network"`
	Torrent     networkpolicy.TorrentSettings `json:"torrent"`
	QBittorrent QBitSettings                  `json:"qbittorrent"`
	// DownloadHours are the times at which downloads may run.
	DownloadHours hours.Hours `json:"downloadHours"`
	// TorrentEngineAutomatic is the engine that new torrents get while network.torrentEngine is "". Read-only.
	TorrentEngineAutomatic string `json:"torrentEngineAutomatic,omitempty"`
	// DirectEngineAutomatic is the engine that new web links get while network.directEngine is "". Read-only.
	DirectEngineAutomatic string `json:"directEngineAutomatic,omitempty"`
	// Aria2 tells what GoDownloader last noticed about aria2, nil when it never asked. Read-only.
	Aria2              *EngineContact      `json:"aria2,omitempty"`
	Overrides          map[string]bool     `json:"overrides,omitempty"`
	ApplicationResults []ApplicationResult `json:"applicationResults,omitempty"`
}

// EngineContact is the outcome of the last request to a program that the user starts.
type EngineContact struct {
	Ready     bool      `json:"ready"` // it answered and accepted the request
	CheckedAt time.Time `json:"checkedAt"`
}

type ApplicationResult struct {
	Target  string `json:"target"`
	Status  string `json:"status"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// UpdateQueueSettingsRequest represents the request body for updating queue settings.
type UpdateQueueSettingsRequest struct {
	Queue struct {
		MaxConcurrentDownloads int `json:"maxConcurrentDownloads"`
	} `json:"queue"`
}

// UpdateSettingsRequest represents the request body for PUT /settings.
type UpdateSettingsRequest struct {
	Queue *struct {
		MaxConcurrentDownloads int `json:"maxConcurrentDownloads"`
	} `json:"queue,omitempty"`
	Storage *struct {
		DefaultDownloadDirectory *string `json:"defaultDownloadDirectory,omitempty"`
		TemporaryDirectory       *string `json:"temporaryDirectory,omitempty"`
		MinimumFreeSpaceBytes    *int64  `json:"minimumFreeSpaceBytes,omitempty"`
		DefaultConflictPolicy    *string `json:"defaultConflictPolicy,omitempty"`
	} `json:"storage,omitempty"`
	Network *struct {
		GlobalDownloadLimitBytesPerSecond *int64                                `json:"globalDownloadLimitBytesPerSecond,omitempty"`
		Proxy                             *networkpolicy.ProxyPolicy            `json:"proxy,omitempty"`
		ProxyPassword                     *string                               `json:"proxyPassword,omitempty"`
		ClearProxyPassword                bool                                  `json:"clearProxyPassword,omitempty"`
		UserAgent                         *string                               `json:"userAgent,omitempty"`
		HTTPHeaders                       *[]networkpolicy.HTTPHeader           `json:"httpHeaders,omitempty"`
		RetryPolicy                       *networkpolicy.RetryPolicy            `json:"retryPolicy,omitempty"`
		TimeoutPolicy                     *networkpolicy.TimeoutPolicy          `json:"timeoutPolicy,omitempty"`
		DirectConnections                 *networkpolicy.DirectConnectionPolicy `json:"directConnections,omitempty"`
		DirectEngine                      *string                               `json:"directEngine,omitempty"`
		TorrentEngine                     *string                               `json:"torrentEngine,omitempty"`
	} `json:"network,omitempty"`
	Torrent *struct {
		DownloadLimitBytesPerSecond            *int64                       `json:"downloadLimitBytesPerSecond,omitempty"`
		UploadLimitBytesPerSecond              *int64                       `json:"uploadLimitBytesPerSecond,omitempty"`
		SeedingPolicy                          *networkpolicy.SeedingPolicy `json:"seedingPolicy,omitempty"`
		ApplyTrackerSubscriptionsToNewTorrents *bool                        `json:"applyTrackerSubscriptionsToNewTorrents,omitempty"`
		ManageQBitGlobalNetworkSettings        *bool                        `json:"manageQBitGlobalNetworkSettings,omitempty"`
	} `json:"torrent,omitempty"`
	QBittorrent *struct {
		URL           *string `json:"url,omitempty"`
		Username      *string `json:"username,omitempty"`
		Password      *string `json:"password,omitempty"`
		ClearPassword bool    `json:"clearPassword,omitempty"`
	} `json:"qbittorrent,omitempty"`
	DownloadHours *hours.Hours `json:"downloadHours,omitempty"`
}
