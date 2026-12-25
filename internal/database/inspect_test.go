package database

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/settings"
)

func TestInspect_MissingFileIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downloader.db")
	info, err := Inspect(path)
	if err != nil || info != (Info{}) {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Inspect created the database: %v", err)
	}
}

// After a crash the latest changes exist only in the -wal file. They decide whether somebody is a new user.
func TestInspect_ReadsChangesLeftByACrash(t *testing.T) {
	src := filepath.Join(t.TempDir(), "downloader.db")
	db, err := New(src)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := NewSQLiteSettingsRepository(db).Set(ctx, settings.KeyDefaultDownloadDirectory, `D:\Files`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	j := &job.Job{ID: "a", Source: "https://example.com/a", Status: job.StatusPaused, Type: job.TypeDownload, Engine: "native_http", CreatedAt: now, UpdatedAt: now}
	if err := NewSQLiteJobRepository(db).Create(ctx, j); err != nil {
		t.Fatal(err)
	}

	// The copy is what a crash leaves on disk; its folder name has characters with a meaning in a file: address.
	dir := filepath.Join(t.TempDir(), "50% #1 & more")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	crashed := filepath.Join(dir, "downloader.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(src + suffix)
		if err != nil || len(data) == 0 {
			t.Fatalf("no data in %q: %v", suffix, err)
		}
		if err := os.WriteFile(crashed+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info, err := Inspect(crashed)
	want := Info{Exists: true, UserVersion: SchemaLevel, DownloadDirectory: `D:\Files`, Jobs: 1}
	if err != nil || info != want {
		t.Fatalf("Inspect = %+v, %v; want %+v", info, err, want)
	}
}

func TestNew_RefusesDataOfANewerVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downloader.db")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	// A newer version may also have removed what this one would recreate.
	if _, err := db.conn.Exec("PRAGMA user_version = 2; DROP TABLE managed_tool_ledger; PRAGMA journal_mode = DELETE"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(path); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("New = %v, want ErrNewerSchema", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the refused database was changed")
	}
}

// Data of 0.9.2 has no level. It is opened as before and gets one, which 0.9.2 ignores.
func TestNew_StoresTheLevelInOlderData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downloader.db")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE other (x)"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	if info, err := Inspect(path); err != nil || info != (Info{Exists: true}) {
		t.Fatalf("Inspect before = %+v, %v", info, err)
	}
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if info, err := Inspect(path); err != nil || info.UserVersion != SchemaLevel {
		t.Fatalf("Inspect after = %+v, %v", info, err)
	}
}
