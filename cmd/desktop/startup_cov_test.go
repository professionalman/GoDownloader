package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"downloader/internal/applog"
)

func TestCovResolveDesktopDataRoot_Isolated(t *testing.T) {
	t.Run("APPDATA set", func(t *testing.T) {
		appData := filepath.Join(t.TempDir(), "Roaming")
		t.Setenv("APPDATA", appData)
		root, err := ResolveDesktopDataRoot()
		if err != nil {
			t.Fatal(err)
		}
		if root != filepath.Join(appData, "GoDownloader") {
			t.Fatalf("root %q", root)
		}
		for _, sub := range []string{"data", filepath.Join("data", "torrents"), "downloads"} {
			if fi, err := os.Stat(filepath.Join(root, sub)); err != nil || !fi.IsDir() {
				t.Fatalf("missing %s: %v", sub, err)
			}
		}
	})
	t.Run("APPDATA empty falls back to home", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("APPDATA", "")
		t.Setenv("USERPROFILE", home)
		t.Setenv("HOME", home)
		root, err := ResolveDesktopDataRoot()
		if err != nil {
			t.Fatal(err)
		}
		if root != filepath.Join(home, "AppData", "Roaming", "GoDownloader") {
			t.Fatalf("root %q", root)
		}
	})
	t.Run("no APPDATA and no home", func(t *testing.T) {
		t.Setenv("APPDATA", "")
		t.Setenv("USERPROFILE", "")
		t.Setenv("HOME", "")
		if _, err := ResolveDesktopDataRoot(); err == nil {
			t.Fatal("expected error without APPDATA or home directory")
		}
	})
	// Each MkdirAll step fails when a regular file occupies the path it must create.
	for _, blocker := range []string{"", "data", filepath.Join("data", "torrents"), "downloads"} {
		t.Run("blocked "+blocker, func(t *testing.T) {
			appData := t.TempDir()
			t.Setenv("APPDATA", appData)
			root := filepath.Join(appData, "GoDownloader")
			target := filepath.Join(root, blocker)
			if blocker == "" {
				target = root
			} else if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ResolveDesktopDataRoot(); err == nil {
				t.Fatalf("expected error when %q is a file", blocker)
			}
		})
	}
}

func restoreStdLog(t *testing.T) {
	t.Helper()
	flags, prefix, out := log.Flags(), log.Prefix(), log.Writer()
	t.Cleanup(func() {
		log.SetOutput(out)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
		_ = debug.SetCrashOutput(nil, debug.CrashOptions{}) // releases the file in the temporary folder
		if desktopLogFile != nil {
			_ = desktopLogFile.Close()
			desktopLogFile = nil
		}
	})
}

func TestCovSetupDesktopLog(t *testing.T) {
	t.Run("writes redacted log under APPDATA", func(t *testing.T) {
		appData := t.TempDir()
		restoreStdLog(t) // after TempDir: the log files are closed before the folder is removed
		t.Setenv("APPDATA", appData)
		t.Setenv(applog.DisableEnv, "")
		t.Setenv("QBIT_PASSWORD", "cov-secret-pw")
		red := setupDesktopLog()
		if red == nil || desktopLogFile == nil {
			t.Fatal("expected file logging to be enabled")
		}
		log.Printf("password is cov-secret-pw")
		_ = desktopLogFile.Close()
		desktopLogFile = nil
		log.SetOutput(os.Stderr)
		data, err := os.ReadFile(filepath.Join(appData, "GoDownloader", "logs", "godownloader.log"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "starting; pid") {
			t.Fatalf("startup line missing: %s", data)
		}
		if strings.Contains(string(data), "cov-secret-pw") {
			t.Fatalf("secret not redacted: %s", data)
		}
	})
	t.Run("disabled by environment", func(t *testing.T) {
		restoreStdLog(t)
		t.Setenv("APPDATA", t.TempDir())
		t.Setenv(applog.DisableEnv, "off")
		if setupDesktopLog() != nil || desktopLogFile != nil {
			t.Fatal("logging enabled despite GODOWNLOADER_LOG=off")
		}
	})
	t.Run("data root unavailable", func(t *testing.T) {
		restoreStdLog(t)
		appData := t.TempDir()
		t.Setenv("APPDATA", appData)
		t.Setenv(applog.DisableEnv, "")
		os.WriteFile(filepath.Join(appData, "GoDownloader"), []byte("x"), 0o644)
		var buf bytes.Buffer
		log.SetOutput(&buf)
		if setupDesktopLog() != nil {
			t.Fatal("expected nil redactor")
		}
		if !strings.Contains(buf.String(), "log file disabled") {
			t.Fatalf("missing diagnostic: %q", buf.String())
		}
	})
	t.Run("log directory unavailable", func(t *testing.T) {
		restoreStdLog(t)
		appData := t.TempDir()
		t.Setenv("APPDATA", appData)
		t.Setenv(applog.DisableEnv, "")
		root := filepath.Join(appData, "GoDownloader")
		os.MkdirAll(root, 0o755)
		os.WriteFile(filepath.Join(root, "logs"), []byte("x"), 0o644)
		var buf bytes.Buffer
		log.SetOutput(&buf)
		if setupDesktopLog() != nil {
			t.Fatal("expected nil redactor")
		}
		if !strings.Contains(buf.String(), "log file disabled") {
			t.Fatalf("missing diagnostic: %q", buf.String())
		}
	})
}

func TestCovStartDesktopCoreFailures(t *testing.T) {
	root, _ := isolateCovEnv(t)
	t.Run("database path is a directory", func(t *testing.T) {
		dbDir := filepath.Join(root, "dbdir")
		os.MkdirAll(dbDir, 0o755)
		if _, err := startDesktopCore(covConfig(root), dbDir); err == nil {
			t.Fatal("expected app.New failure")
		}
	})
	t.Run("download directory cannot be created", func(t *testing.T) {
		sub := filepath.Join(root, "blocked")
		os.MkdirAll(sub, 0o755)
		cfg := covConfig(sub)
		blocker := filepath.Join(sub, "file")
		os.WriteFile(blocker, []byte("x"), 0o644)
		cfg.DownloadDir = filepath.Join(blocker, "downloads")
		_, err := startDesktopCore(cfg, filepath.Join(sub, "core.db"))
		if err == nil || !strings.Contains(err.Error(), "initialize desktop directories") {
			t.Fatalf("err = %v", err)
		}
		// The failed start released the runtime: the same database can be opened again.
		core, err := startDesktopCore(covConfig(sub), filepath.Join(sub, "core.db"))
		if err != nil {
			t.Fatalf("restart after failed start: %v", err)
		}
		if err := core.Shutdown(5 * time.Second); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		if waitWorkersAlive(core.App(), 20*time.Millisecond) {
			t.Fatal("workers alive after shutdown")
		}
	})
}

func TestCovDiagnosticSmoke(t *testing.T) {
	isolateCovEnv(t)
	t.Setenv("TMP", t.TempDir())
	t.Setenv("TEMP", os.Getenv("TMP"))
	if err := runDiagnosticSmoke(); err != nil {
		t.Fatalf("smoke: %v", err)
	}
	// The isolated workspace is removed afterwards.
	left, _ := filepath.Glob(filepath.Join(os.Getenv("TMP"), "godownloader-smoke-*"))
	if len(left) != 0 {
		t.Fatalf("smoke workspace not removed: %v", left)
	}

	ws := filepath.Join(t.TempDir(), "ws")
	os.MkdirAll(filepath.Join(ws, "downloader_smoke.db"), 0o755)
	if err := runSmokeInWorkspace(ws); err == nil || !strings.Contains(err.Error(), "start core") {
		t.Fatalf("expected start core failure, got %v", err)
	}

	t.Setenv("TMP", filepath.Join(t.TempDir(), "missing", "nested"))
	t.Setenv("TEMP", os.Getenv("TMP"))
	os.WriteFile(filepath.Dir(os.Getenv("TMP")), []byte("x"), 0o644)
	if err := runDiagnosticSmoke(); err == nil || !strings.Contains(err.Error(), "isolated workspace") {
		t.Fatalf("expected workspace failure, got %v", err)
	}
}
