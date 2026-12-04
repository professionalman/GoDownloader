package config

import (
	"os"
	"path/filepath"
	"strconv"
)

const (
	DefaultQBitURL      = "http://127.0.0.1:8081"
	DefaultQBitUsername = "admin"
)

// Config holds the application configuration.
type Config struct {
	ListenAddr                 string
	DownloadDir                string
	Aria2RPCURL                string
	Aria2Secret                string
	DirectEngine               string // startup default for new direct downloads: "" or "native" (built-in engine), "aria2"
	WebDir                     string
	YtdlpPath                  string
	FFmpegPath                 string
	QBitURL                    string
	QBitUsername               string
	QBitPassword               string
	QBitTimeout                int
	QBitMetadataTimeoutSeconds int
	DataDir                    string
	DisableAuth                bool
	DevMode                    bool
}

// New creates a Config populated from environment variables with sensible defaults.
// Configuration construction is pure and performs zero filesystem mutations.
func New() *Config {
	downloadDir := getEnv("DOWNLOAD_DIR", "./downloads")
	absDir, err := filepath.Abs(downloadDir)
	if err != nil {
		absDir = downloadDir
	}

	dataDir := getEnv("DATA_DIR", "./data")
	absDataDir, err2 := filepath.Abs(dataDir)
	if err2 != nil {
		absDataDir = dataDir
	}

	qbitTimeout, _ := strconv.Atoi(getEnv("QBIT_TIMEOUT", "30"))
	if qbitTimeout == 0 {
		qbitTimeout = 30
	}

	qbitMetaTimeout, _ := strconv.Atoi(getEnv("QBIT_METADATA_TIMEOUT_SECONDS", "300"))
	if qbitMetaTimeout < 10 {
		qbitMetaTimeout = 300
	}
	if qbitMetaTimeout > 3600 {
		qbitMetaTimeout = 3600
	}

	return &Config{
		ListenAddr:                 getEnv("LISTEN_ADDR", "127.0.0.1:8080"),
		DownloadDir:                absDir,
		Aria2RPCURL:                getEnv("ARIA2_RPC_URL", "http://localhost:6800/jsonrpc"),
		Aria2Secret:                getEnv("ARIA2_SECRET", ""),
		DirectEngine:               getEnv("DIRECT_ENGINE", ""),
		WebDir:                     getEnv("WEB_DIR", "./web/dist"),
		YtdlpPath:                  getEnv("YTDLP_PATH", "yt-dlp"),
		FFmpegPath:                 getEnv("FFMPEG_PATH", ""),
		QBitURL:                    getEnv("QBIT_URL", DefaultQBitURL),
		QBitUsername:               getEnv("QBIT_USERNAME", DefaultQBitUsername),
		QBitPassword:               getEnv("QBIT_PASSWORD", ""),
		QBitTimeout:                qbitTimeout,
		QBitMetadataTimeoutSeconds: qbitMetaTimeout,
		DataDir:                    absDataDir,
		DisableAuth:                getEnv("DISABLE_AUTH", "") == "1",
		DevMode:                    getEnv("GODOWNLOADER_DEV_MODE", "") == "1" || getEnv("GODOWNLOADER_DEV_MODE", "") == "true",
	}
}

// EnsureDirectories explicitly creates the configured DownloadDir and DataDir on disk.
func (c *Config) EnsureDirectories() error {
	if c.DownloadDir != "" {
		if err := os.MkdirAll(c.DownloadDir, 0755); err != nil {
			return err
		}
	}
	if c.DataDir != "" {
		if err := os.MkdirAll(c.DataDir, 0755); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(c.DataDir, "torrents"), 0755); err != nil {
			return err
		}
	}
	return nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
