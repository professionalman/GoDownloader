package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/config"
	"downloader/internal/job"
	"downloader/internal/settings"
	"downloader/internal/toolmanager"
)

// Torrents of new users go to the built-in engine. Someone who already uses qBittorrent with GoDownloader keeps it, and
// only then it is looked for.
func TestAutomaticTorrentEngine(t *testing.T) {
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(strings.ToUpper(name), "QBIT_") {
			t.Setenv(name, "")
		}
	}
	for name, c := range map[string]struct {
		before      func(t *testing.T, a *App)
		qbittorrent bool
	}{
		"new user": {},
		"torrent in the list": {qbittorrent: true, before: func(t *testing.T, a *App) {
			j := &job.Job{ID: "old", Type: job.TypeTorrent, Source: "magnet:?x", Status: job.StatusCompleted, Engine: "qbittorrent", CreatedAt: time.Now(), UpdatedAt: time.Now()}
			if err := a.repo.Create(context.Background(), j); err != nil {
				t.Fatal(err)
			}
		}},
		"other downloads": {before: func(t *testing.T, a *App) {
			j := &job.Job{ID: "old", Source: "https://x/y", Status: job.StatusCompleted, Engine: "aria2", CreatedAt: time.Now(), UpdatedAt: time.Now()}
			if err := a.repo.Create(context.Background(), j); err != nil {
				t.Fatal(err)
			}
		}},
		"saved connection": {qbittorrent: true, before: func(t *testing.T, a *App) {
			var req settings.UpdateSettingsRequest
			if err := json.Unmarshal([]byte(`{"qbittorrent":{"url":"http://127.0.0.1:1"}}`), &req); err != nil {
				t.Fatal(err)
			}
			if _, err := a.settingsService.UpdatePowerSettings(context.Background(), &req); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.New()
			cfg.DownloadDir, cfg.DataDir = dir, dir
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			start := func() *App {
				a, err := New(ctx, cfg, WithDBPath(filepath.Join(dir, "s.db")))
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			if c.before != nil {
				a := start()
				c.before(t, a)
				a.Shutdown(ctx)
			}
			a := start()
			defer a.Shutdown(ctx)
			if _, ok := a.registry.Get("torrent"); !ok {
				a.registry.Register("torrent", nil)
			}
			want := "torrent"
			if c.qbittorrent {
				want = "qbittorrent"
			}
			st, err := a.settingsService.GetSettings(ctx)
			if err != nil || st.TorrentEngineAutomatic != want || a.registry.TorrentEngineName() != want {
				t.Fatalf("settings say %q, in use %q, want %q (%v)", st.TorrentEngineAutomatic, a.registry.TorrentEngineName(), want, err)
			}
			if info := a.toolMgr.Get(toolmanager.ToolQBittorrent); c.qbittorrent && (info == nil || info.Status == toolmanager.StatusNotNeeded) {
				t.Fatalf("qBittorrent is used, but nobody looked for it: %+v", info)
			}
			snap, err := NewSupportSnapshotProvider(a).Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n := snap.Settings.Network; n.TorrentEngineSetting != "automatic" || n.TorrentEngineInUse != want {
				t.Fatalf("support bundle: %+v", n)
			}
		})
	}
}
