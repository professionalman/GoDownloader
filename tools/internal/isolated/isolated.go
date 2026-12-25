// Package isolated starts the download core for the test tools without touching a GoDownloader that is installed on the
// same PC: its environment variables, folders, programs and saved key stay out of it.
package isolated

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"downloader/internal/app"
	"downloader/internal/config"
	"downloader/internal/securestore"
)

// Environment removes the variables of a real GoDownloader: with their folders, a test would download there and delete
// unfinished files.
func Environment() error {
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		for _, own := range []string{"DEFAULT_", "QBIT_", "ARIA2_", "GODOWNLOADER_", "V0.7_", "TRACKER_", "MANAGE_QBIT_", "MAX_CONCURRENT_",
			"MIN_FREE_SPACE_", "DOWNLOAD_DIR", "TEMP_DIR", "DATA_DIR", "DIRECT_ENGINE", "YTDLP_PATH", "FFMPEG_PATH", "GLOBAL_", "TORRENT_"} {
			if strings.HasPrefix(strings.ToUpper(name), own) {
				if err := os.Unsetenv(name); err != nil {
					return err
				}
				break
			}
		}
	}
	// The usual reserve of 1 GB is not needed here.
	return os.Setenv("MIN_FREE_SPACE_BYTES", "1048576")
}

// Config keeps everything below root, uses the built-in engine and finds no other engines and tools. Call Environment first.
func Config(root string) *config.Config {
	cfg := config.New()
	cfg.DownloadDir = filepath.Join(root, "downloads")
	cfg.DataDir = filepath.Join(root, "data")
	cfg.DirectEngine = "native"
	cfg.Aria2RPCURL = "http://127.0.0.1:1/jsonrpc"
	cfg.QBitURL = "http://127.0.0.1:1"
	cfg.YtdlpPath = filepath.Join(root, "missing-yt-dlp.exe")
	cfg.FFmpegPath = filepath.Join(root, "missing-ffmpeg.exe")
	return cfg
}

// DBPath is the database that New uses.
func DBPath(root string) string { return filepath.Join(root, "downloader.db") }

// New creates the core. The key of the saved passwords gets a name of its own. The core reads it only here, and the tools
// save no passwords. So it can go at once, and an interrupted test leaves none.
func New(root string, cfg *config.Config) (*app.App, error) {
	target := fmt.Sprintf("GoDownloader/Soak/%d-%d", os.Getpid(), time.Now().UnixNano())
	if err := os.Setenv("GODOWNLOADER_KEY_TARGET", target); err != nil {
		return nil, err
	}
	defer func() { _ = securestore.NewDefaultKeyProvider().DeleteKey(target) }()
	return app.New(context.Background(), cfg, app.WithDBPath(DBPath(root)))
}
