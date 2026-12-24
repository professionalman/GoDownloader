package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/database"
	"downloader/internal/runtimeguard"
)

// isolateServerEnv points the server configuration at temp directories and at a loopback httptest server for every
// engine endpoint, and empties PATH so no external tool can be probed or executed.
func isolateServerEnv(t *testing.T) (root string, srv *httptest.Server) {
	t.Helper()
	root = t.TempDir()
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	emptyBin := filepath.Join(root, "emptybin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("DOWNLOAD_DIR", filepath.Join(root, "downloads"))
	t.Setenv("DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("WEB_DIR", filepath.Join(root, "web"))
	t.Setenv("ARIA2_RPC_URL", srv.URL+"/jsonrpc")
	t.Setenv("QBIT_URL", srv.URL)
	t.Setenv("YTDLP_PATH", filepath.Join(root, "missing-yt-dlp.exe"))
	t.Setenv("FFMPEG_PATH", filepath.Join(root, "missing-ffmpeg.exe"))
	t.Setenv("DB_PATH", "")
	t.Setenv("LISTEN_ADDR", "127.0.0.1:0")
	return root, srv
}

func withArgs(t *testing.T, args ...string) {
	t.Helper()
	saved := os.Args
	os.Args = append([]string{"server"}, args...)
	t.Cleanup(func() { os.Args = saved })
}

func TestCovRunFailureModes(t *testing.T) {
	t.Run("database path is a directory", func(t *testing.T) {
		root, _ := isolateServerEnv(t)
		dbDir := filepath.Join(root, "dbdir")
		os.MkdirAll(dbDir, 0o755)
		withArgs(t, "--db", dbDir)
		err := run()
		if err == nil || !strings.Contains(err.Error(), "failed to initialize application runtime") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("data of a newer version", func(t *testing.T) {
		root, _ := isolateServerEnv(t)
		dbPath := filepath.Join(root, "newer.db")
		db, err := database.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Conn().Exec("PRAGMA user_version = 99"); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		withArgs(t, "--db", dbPath)
		if err := run(); err == nil || err.Error() != database.ErrNewerSchema.Error() {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("runtime already owned", func(t *testing.T) {
		root, _ := isolateServerEnv(t)
		dbPath := filepath.Join(root, "owned.db")
		guard, err := runtimeguard.Acquire(dbPath)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer guard.Close()
		t.Setenv("DB_PATH", dbPath)
		withArgs(t)
		err = run()
		if err == nil || err.Error() != "GoDownloader runtime is already using this data store" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("download directory cannot be created", func(t *testing.T) {
		root, _ := isolateServerEnv(t)
		blocker := filepath.Join(root, "file")
		os.WriteFile(blocker, []byte("x"), 0o644)
		t.Setenv("DOWNLOAD_DIR", filepath.Join(blocker, "downloads"))
		withArgs(t, "--db="+filepath.Join(root, "dirs.db"))
		err := run()
		if err == nil || !strings.Contains(err.Error(), "failed to create server directories") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("non-loopback bind is refused", func(t *testing.T) {
		root, _ := isolateServerEnv(t)
		t.Setenv("LISTEN_ADDR", "0.0.0.0:0")
		withArgs(t, "--db="+filepath.Join(root, "bind.db"))
		err := run()
		if err == nil || !strings.Contains(err.Error(), "security violation") {
			t.Fatalf("err = %v", err)
		}
		// The deferred shutdown released ownership: the database can be reused.
		guard, gErr := runtimeguard.Acquire(filepath.Join(root, "bind.db"))
		if gErr != nil {
			t.Fatalf("runtime ownership not released after failed run: %v", gErr)
		}
		guard.Close()
	})

	t.Run("listen failure is reported", func(t *testing.T) {
		root, srv := isolateServerEnv(t)
		// The httptest server already holds this loopback address, so ListenAndServe fails immediately.
		t.Setenv("LISTEN_ADDR", strings.TrimPrefix(srv.URL, "http://"))
		withArgs(t, "--ignored", "--db", filepath.Join(root, "listen.db"))
		err := run()
		if err == nil || !strings.Contains(err.Error(), "server error") {
			t.Fatalf("err = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(root, "data", "torrents")); statErr != nil {
			t.Fatalf("server directories not created before listening: %v", statErr)
		}
	})
}
