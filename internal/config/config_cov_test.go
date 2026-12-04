package config

import (
	"os"
	"path/filepath"
	"testing"
)

var allConfigEnv = []string{
	"DOWNLOAD_DIR", "DATA_DIR", "QBIT_TIMEOUT", "QBIT_METADATA_TIMEOUT_SECONDS", "LISTEN_ADDR",
	"ARIA2_RPC_URL", "ARIA2_SECRET", "WEB_DIR", "YTDLP_PATH", "FFMPEG_PATH", "QBIT_URL",
	"QBIT_USERNAME", "QBIT_PASSWORD", "DISABLE_AUTH", "GODOWNLOADER_DEV_MODE",
}

func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, k := range allConfigEnv {
		t.Setenv(k, "")
	}
}

func TestConfigCov_Defaults(t *testing.T) {
	clearConfigEnv(t)
	cfg := New()
	wantDL, _ := filepath.Abs("./downloads")
	wantData, _ := filepath.Abs("./data")
	checks := []struct{ name, got, want string }{
		{"DownloadDir", cfg.DownloadDir, wantDL},
		{"DataDir", cfg.DataDir, wantData},
		{"ListenAddr", cfg.ListenAddr, "127.0.0.1:8080"},
		{"Aria2RPCURL", cfg.Aria2RPCURL, "http://localhost:6800/jsonrpc"},
		{"Aria2Secret", cfg.Aria2Secret, ""},
		{"WebDir", cfg.WebDir, "./web/dist"},
		{"YtdlpPath", cfg.YtdlpPath, "yt-dlp"},
		{"FFmpegPath", cfg.FFmpegPath, ""},
		{"QBitURL", cfg.QBitURL, DefaultQBitURL},
		{"QBitUsername", cfg.QBitUsername, DefaultQBitUsername},
		{"QBitPassword", cfg.QBitPassword, ""},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if cfg.QBitTimeout != 30 || cfg.QBitMetadataTimeoutSeconds != 300 {
		t.Errorf("timeouts = %d/%d, want 30/300", cfg.QBitTimeout, cfg.QBitMetadataTimeoutSeconds)
	}
	if cfg.DisableAuth || cfg.DevMode {
		t.Errorf("DisableAuth/DevMode should default false: %v/%v", cfg.DisableAuth, cfg.DevMode)
	}
}

func TestConfigCov_EnvOverrides(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	t.Setenv("DOWNLOAD_DIR", filepath.Join(dir, "dl"))
	t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("LISTEN_ADDR", "127.0.0.1:9999")
	t.Setenv("ARIA2_SECRET", "s3")
	t.Setenv("QBIT_URL", "http://127.0.0.1:1")
	t.Setenv("QBIT_USERNAME", "u")
	t.Setenv("QBIT_PASSWORD", "p")
	t.Setenv("DISABLE_AUTH", "1")
	t.Setenv("GODOWNLOADER_DEV_MODE", "true")
	t.Setenv("QBIT_TIMEOUT", "7")
	t.Setenv("QBIT_METADATA_TIMEOUT_SECONDS", "45")
	cfg := New()
	if cfg.DownloadDir != filepath.Join(dir, "dl") || cfg.DataDir != filepath.Join(dir, "data") {
		t.Errorf("dirs = %q %q", cfg.DownloadDir, cfg.DataDir)
	}
	if cfg.ListenAddr != "127.0.0.1:9999" || cfg.Aria2Secret != "s3" || cfg.QBitURL != "http://127.0.0.1:1" ||
		cfg.QBitUsername != "u" || cfg.QBitPassword != "p" {
		t.Errorf("string overrides not applied: %+v", cfg)
	}
	if !cfg.DisableAuth || !cfg.DevMode {
		t.Errorf("DisableAuth/DevMode = %v/%v, want true/true", cfg.DisableAuth, cfg.DevMode)
	}
	if cfg.QBitTimeout != 7 || cfg.QBitMetadataTimeoutSeconds != 45 {
		t.Errorf("timeouts = %d/%d", cfg.QBitTimeout, cfg.QBitMetadataTimeoutSeconds)
	}
}

func TestConfigCov_TimeoutClamping(t *testing.T) {
	cases := []struct {
		name, qbit, meta string
		wantQ, wantMeta  int
	}{
		{"invalid ints fall back", "abc", "xyz", 30, 300},
		{"zero timeout falls back", "0", "300", 30, 300},
		{"meta below 10 reset", "5", "9", 5, 300},
		{"meta exactly 10 kept", "5", "10", 5, 10},
		{"meta above 3600 clamped", "5", "99999", 5, 3600},
		{"meta exactly 3600 kept", "5", "3600", 5, 3600},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("QBIT_TIMEOUT", c.qbit)
			t.Setenv("QBIT_METADATA_TIMEOUT_SECONDS", c.meta)
			cfg := New()
			if cfg.QBitTimeout != c.wantQ || cfg.QBitMetadataTimeoutSeconds != c.wantMeta {
				t.Errorf("got %d/%d want %d/%d", cfg.QBitTimeout, cfg.QBitMetadataTimeoutSeconds, c.wantQ, c.wantMeta)
			}
		})
	}
}

func TestConfigCov_DevModeValues(t *testing.T) {
	for val, want := range map[string]bool{"1": true, "true": true, "yes": false, "0": false} {
		clearConfigEnv(t)
		t.Setenv("GODOWNLOADER_DEV_MODE", val)
		if got := New().DevMode; got != want {
			t.Errorf("DevMode(%q) = %v, want %v", val, got, want)
		}
	}
}

func TestConfigCov_EnsureDirectories(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("empty config is a no-op", func(t *testing.T) {
		if err := (&Config{}).EnsureDirectories(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("creates download, data and torrents dirs", func(t *testing.T) {
		c := &Config{DownloadDir: filepath.Join(base, "a", "dl"), DataDir: filepath.Join(base, "b", "data")}
		if err := c.EnsureDirectories(); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{c.DownloadDir, c.DataDir, filepath.Join(c.DataDir, "torrents")} {
			if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
				t.Errorf("%s not a directory: %v", p, err)
			}
		}
	})
	t.Run("download dir under a file fails", func(t *testing.T) {
		c := &Config{DownloadDir: filepath.Join(blocker, "dl"), DataDir: filepath.Join(base, "never")}
		if err := c.EnsureDirectories(); err == nil {
			t.Fatal("expected error")
		}
		if _, err := os.Stat(filepath.Join(base, "never")); !os.IsNotExist(err) {
			t.Errorf("data dir should not be created after download dir failure")
		}
	})
	t.Run("data dir under a file fails", func(t *testing.T) {
		c := &Config{DataDir: filepath.Join(blocker, "data")}
		if err := c.EnsureDirectories(); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("torrents path occupied by a file fails", func(t *testing.T) {
		data := filepath.Join(base, "data2")
		if err := os.MkdirAll(data, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data, "torrents"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := (&Config{DataDir: data}).EnsureDirectories(); err == nil {
			t.Fatal("expected error when torrents is a file")
		}
	})
}
