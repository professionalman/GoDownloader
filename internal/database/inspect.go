package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// SchemaLevel is stored in the database (PRAGMA user_version). A program refuses data with a higher level than its own.
// Raise it only for a change that older versions cannot read, and only together with a step in the update helper that
// restores the database: the helper goes back to the old program when an update fails, and that program would refuse to
// start. Additions that older versions ignore keep the level.
const SchemaLevel = 1

// ErrNewerSchema means that a newer version of GoDownloader has changed the data in a way this version cannot read.
// Its text is shown to the user.
var ErrNewerSchema = errors.New("This data was last used by a newer version of GoDownloader. " +
	"Install that version or a newer one. Your downloads and settings were not changed.")

// Info describes a database without changing it.
type Info struct {
	Exists            bool
	UserVersion       int    // schema level; 0 for data of version 0.9.2 and older
	DownloadDirectory string // stored default download folder, "" when none is stored
	Jobs              int
}

// Inspect reads the basic facts of the database at dbPath. It neither creates nor migrates anything; a missing file is
// not an error.
func Inspect(dbPath string) (Info, error) {
	fi, err := os.Stat(dbPath)
	if errors.Is(err, os.ErrNotExist) {
		return Info{}, nil
	}
	if err != nil {
		return Info{}, err
	}
	info := Info{Exists: true}
	if fi.Size() == 0 {
		return info, nil
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return info, err
	}
	// mode=rw, not ro: SQLite must be able to read changes a crashed run left in the -wal file.
	uri := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(abs), "/")}
	if strings.HasPrefix(abs, `\\`) {
		uri.Path = filepath.ToSlash(abs)
	}
	conn, err := sql.Open("sqlite3", uri.String()+"?mode=rw&_query_only=1&_busy_timeout=5000")
	if err != nil {
		return info, err
	}
	defer conn.Close()

	if err := conn.QueryRow("PRAGMA user_version").Scan(&info.UserVersion); err != nil {
		return info, fmt.Errorf("read schema level: %w", err)
	}
	if ok, err := hasTable(conn, "app_settings"); err != nil {
		return info, err
	} else if ok {
		err := conn.QueryRow("SELECT value FROM app_settings WHERE key = 'default_download_directory'").Scan(&info.DownloadDirectory)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return info, fmt.Errorf("read download folder: %w", err)
		}
	}
	if ok, err := hasTable(conn, "jobs"); err != nil {
		return info, err
	} else if ok {
		if err := conn.QueryRow("SELECT COUNT(*) FROM jobs").Scan(&info.Jobs); err != nil {
			return info, fmt.Errorf("count downloads: %w", err)
		}
	}
	return info, nil
}

func hasTable(conn *sql.DB, name string) (bool, error) {
	var n int
	if err := conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&n); err != nil {
		return false, fmt.Errorf("look for table %s: %w", name, err)
	}
	return n > 0, nil
}

// storeSchemaLevel records the level of a migrated database.
func (db *DB) storeSchemaLevel() error {
	var level int
	if err := db.conn.QueryRow("PRAGMA user_version").Scan(&level); err != nil {
		return err
	}
	if level == SchemaLevel {
		return nil
	}
	_, err := db.conn.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaLevel))
	return err
}

// BackupTo writes a complete, verified copy of the database to path and replaces an older copy there. An error means
// that path was not changed.
func (db *DB) BackupTo(ctx context.Context, path string) error {
	partial := path + ".tmp"
	if err := os.Remove(partial); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer os.Remove(partial)
	if _, err := db.conn.ExecContext(ctx, "VACUUM INTO ?", partial); err != nil {
		return err
	}
	if !IsUsableSQLiteBackup(partial) {
		return errors.New("the copy of the database is not readable")
	}
	return os.Rename(partial, path)
}
