package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3"

	"downloader/internal/job"
)

// DB wraps a SQLite connection.
type DB struct {
	conn            *sql.DB
	path            string
	hadExistingFile bool
}

// Path returns the database file path.
func (db *DB) Path() string {
	return db.path
}

// busyTimeout is how long a write waits for its turn. It is long because a drive that is busy with large downloads can need
// seconds for each commit.
const busyTimeout = 20 * time.Second

// New opens a SQLite database at dbPath and runs migrations.
func New(dbPath string) (*DB, error) {
	hadExistingFile := false
	if dbPath != "" && dbPath != ":memory:" && !strings.Contains(dbPath, "mode=memory") {
		if fi, err := os.Stat(dbPath); err == nil && fi.Size() > 0 {
			hadExistingFile = true
		}
	}

	// Checked before the file is opened for work: opening it already switches its journal mode.
	if hadExistingFile {
		info, err := Inspect(dbPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read database: %w", err)
		}
		if info.UserVersion > SchemaLevel {
			return nil, ErrNewerSchema
		}
	}

	// FULL: what was stored survives a power cut. Downloads and finished files rely on the order of what is stored here
	// and what is written to their files.
	//
	// immediate: every transaction here writes, so it takes its turn at the start. One that reads first and writes later
	// fails at once, without waiting, when somebody else has written in between.
	//
	conn, err := sql.Open("sqlite3", fmt.Sprintf("%s?_journal_mode=WAL&_busy_timeout=%d&_synchronous=FULL&_txlock=immediate", dbPath, busyTimeout.Milliseconds()))
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	if err := conn.Ping(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	db := &DB{conn: conn, path: dbPath, hadExistingFile: hadExistingFile}
	if err := db.migrate(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	return db, nil
}

func (db *DB) migrate() error {
	// Create table if not exists with V0.2 schema
	createTable := `
	CREATE TABLE IF NOT EXISTS jobs (
		id TEXT PRIMARY KEY,
		source TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'queued',
		total_bytes INTEGER NOT NULL DEFAULT 0,
		completed_bytes INTEGER NOT NULL DEFAULT 0,
		progress REAL NOT NULL DEFAULT 0,
		speed_bytes_per_second INTEGER NOT NULL DEFAULT 0,
		eta_seconds INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		engine TEXT NOT NULL DEFAULT 'aria2',
		engine_id TEXT NOT NULL DEFAULT '',
		type TEXT NOT NULL DEFAULT 'download',
		media_info TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		engine_cleanup_pending BOOLEAN NOT NULL DEFAULT 0
	);`
	if _, err := db.conn.Exec(createTable); err != nil {
		return fmt.Errorf("create table jobs: %w", err)
	}

	// Migrate from V0.1 schema if needed
	if err := db.runLegacyMigration(db.migrateFromV01); err != nil {
		return fmt.Errorf("migrate from V0.1: %w", err)
	}

	if err := db.runLegacyMigration(db.migrateToV03); err != nil {
		return fmt.Errorf("migrate to V0.3: %w", err)
	}
	if err := db.runLegacyMigration(db.migrateToV04); err != nil {
		return fmt.Errorf("migrate to V0.4: %w", err)
	}
	if err := db.runLegacyMigration(db.migrateToV05); err != nil {
		return fmt.Errorf("migrate to V0.5: %w", err)
	}
	if err := db.runLegacyMigration(db.migrateToV06); err != nil {
		return fmt.Errorf("migrate to V0.6: %w", err)
	}
	if err := db.runLegacyMigration(db.migrateV06EngineCleanupPending); err != nil {
		return fmt.Errorf("migrate V0.6 engine cleanup lifecycle: %w", err)
	}
	if err := db.migrateToV07NetworkControls(); err != nil {
		return fmt.Errorf("migrate to V0.7 network controls: %w", err)
	}
	if err := db.migrateToV08Fnd1(); err != nil {
		return fmt.Errorf("migrate to V0.8 FND-1 durable execution schema: %w", err)
	}
	if err := db.migrateToV091ManagedTools(); err != nil {
		return fmt.Errorf("migrate to V0.9.1 managed tool ledger: %w", err)
	}
	if err := db.storeSchemaLevel(); err != nil {
		return fmt.Errorf("store schema level: %w", err)
	}

	return nil
}

// migrationExecer is the part of *sql.DB / *sql.Tx the legacy (V0.1-V0.6) migration steps use.
type migrationExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
}

// runLegacyMigration runs one legacy migration step in a single transaction. Each step detects whether it is needed
// from the schema (PRAGMA table_info) and then adds columns and backfills or seeds data; without a transaction, an
// interruption between the ALTER TABLE and the backfill left the column in place, so the next start skipped the
// backfill for good. SQLite DDL is transactional, so the step now either applies completely or not at all.
func (db *DB) runLegacyMigration(step func(q migrationExecer) error) error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	if err := step(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration transaction: %w", err)
	}
	return nil
}

// IsUsableSQLiteBackup checks whether the file at path exists, is non-empty,
// passes SQLite PRAGMA quick_check, and contains the required pre-migration jobs table.
func IsUsableSQLiteBackup(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		return false
	}

	bakConn, err := sql.Open("sqlite3", path)
	if err != nil {
		return false
	}
	defer bakConn.Close()

	var quickCheck string
	if err := bakConn.QueryRow("PRAGMA quick_check").Scan(&quickCheck); err != nil || quickCheck != "ok" {
		return false
	}

	var hasJobs int
	if err := bakConn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='jobs'").Scan(&hasJobs); err != nil || hasJobs == 0 {
		return false
	}

	return true
}

func (db *DB) migrateToV08Fnd1() error {
	// Pre-migration check: skip if already migrated
	var preCheckDone int
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE key = 'v08_fnd1_migrated'`).Scan(&preCheckDone); err == nil && preCheckDone > 0 {
		return nil
	}

	// Back up existing database before semantic migration (ROADMAP requirement)
	if db.hadExistingFile && db.path != "" && db.path != ":memory:" && !strings.Contains(db.path, "mode=memory") {
		backupPath := db.path + ".pre-v08.bak"
		if !IsUsableSQLiteBackup(backupPath) {
			_ = os.Remove(backupPath)
			cleanBackupPath := strings.ReplaceAll(filepath.ToSlash(backupPath), "'", "''")
			if _, err := db.conn.Exec("VACUUM INTO '" + cleanBackupPath + "'"); err != nil {
				return fmt.Errorf("create pre-migration backup %s: %w", backupPath, err)
			}
			if !IsUsableSQLiteBackup(backupPath) {
				return fmt.Errorf("pre-migration backup %s failed integrity verification", backupPath)
			}
		}
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("begin V0.8 FND-1 migration: %w", err)
	}
	defer tx.Rollback()

	var migrationDone int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE key = 'v08_fnd1_migrated'`).Scan(&migrationDone); err != nil {
		return fmt.Errorf("read V0.8 FND-1 migration marker: %w", err)
	}

	addColumn := func(table, name, ddl string) error {
		rows, err := tx.Query("PRAGMA table_info(" + table + ")")
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var cid, notNull, pk int
			var colName, typ string
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &colName, &typ, &notNull, &defaultValue, &pk); err != nil {
				rows.Close()
				return err
			}
			if colName == name {
				found = true
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if found {
			return nil
		}
		_, err = tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + ddl)
		return err
	}

	// 1. Extend job_queue with retry metadata columns
	queueColumns := []struct{ name, ddl string }{
		{"retry_count", "retry_count INTEGER NOT NULL DEFAULT 0"},
		{"not_before", "not_before DATETIME"},
	}
	for _, col := range queueColumns {
		if err := addColumn("job_queue", col.name, col.ddl); err != nil {
			return fmt.Errorf("add job_queue.%s: %w", col.name, err)
		}
	}

	// 2. Create job_executions table
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS job_executions (
		id TEXT PRIMARY KEY,
		job_id TEXT NOT NULL,
		attempt_number INTEGER NOT NULL DEFAULT 1,
		engine_family TEXT NOT NULL,
		runtime_mode TEXT NOT NULL DEFAULT '',
		engine_correlation_id TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'active',
		failure_classification TEXT NOT NULL DEFAULT '',
		failure_detail TEXT NOT NULL DEFAULT '',
		started_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		completed_at DATETIME,
		FOREIGN KEY (job_id) REFERENCES jobs(id) ON DELETE CASCADE
	)`); err != nil {
		return fmt.Errorf("create job_executions: %w", err)
	}

	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_job_executions_job_attempt
		ON job_executions(job_id, attempt_number)`); err != nil {
		return fmt.Errorf("create index idx_job_executions_job_attempt: %w", err)
	}

	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_job_executions_correlation
		ON job_executions(engine_family, engine_correlation_id)`); err != nil {
		return fmt.Errorf("create index idx_job_executions_correlation: %w", err)
	}

	// 3. Create http_checkpoints table
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS http_checkpoints (
		job_id TEXT PRIMARY KEY,
		execution_id TEXT,
		checkpoint_version INTEGER NOT NULL DEFAULT 1,
		effective_url TEXT NOT NULL DEFAULT '',
		etag TEXT NOT NULL DEFAULT '',
		last_modified TEXT NOT NULL DEFAULT '',
		content_length INTEGER NOT NULL DEFAULT 0,
		range_supported BOOLEAN NOT NULL DEFAULT 0,
		staging_path TEXT NOT NULL DEFAULT '',
		verified_bytes INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME NOT NULL,
		FOREIGN KEY (job_id) REFERENCES jobs(id) ON DELETE CASCADE,
		FOREIGN KEY (execution_id) REFERENCES job_executions(id) ON DELETE SET NULL
	)`); err != nil {
		return fmt.Errorf("create http_checkpoints: %w", err)
	}

	// 4. Create http_checkpoint_segments table
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS http_checkpoint_segments (
		job_id TEXT NOT NULL,
		segment_index INTEGER NOT NULL,
		start_offset INTEGER NOT NULL,
		current_offset INTEGER NOT NULL,
		end_offset INTEGER NOT NULL,
		verified_bytes INTEGER NOT NULL DEFAULT 0,
		completed BOOLEAN NOT NULL DEFAULT 0,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (job_id, segment_index),
		FOREIGN KEY (job_id) REFERENCES http_checkpoints(job_id) ON DELETE CASCADE
	)`); err != nil {
		return fmt.Errorf("create http_checkpoint_segments: %w", err)
	}

	// 5. Create tool_records table (Tool Ledger)
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tool_records (
		name TEXT NOT NULL,
		version TEXT NOT NULL,
		platform_arch TEXT NOT NULL DEFAULT '',
		ownership_mode TEXT NOT NULL DEFAULT 'system',
		executable_path TEXT NOT NULL DEFAULT '',
		sha256 TEXT NOT NULL DEFAULT '',
		verification_status TEXT NOT NULL DEFAULT 'unverified',
		status TEXT NOT NULL DEFAULT 'active',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (name, version)
	)`); err != nil {
		return fmt.Errorf("create tool_records: %w", err)
	}

	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_tool_records_name_status
		ON tool_records(name, status)`); err != nil {
		return fmt.Errorf("create index idx_tool_records_name_status: %w", err)
	}

	// 6. Create event_cursors table (StateSync sequence)
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS event_cursors (
		scope TEXT PRIMARY KEY,
		sequence_number INTEGER NOT NULL DEFAULT 0,
		updated_at DATETIME NOT NULL
	)`); err != nil {
		return fmt.Errorf("create event_cursors: %w", err)
	}

	// 7. Create finalization_records table (FinalizationJournal)
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS finalization_records (
		id TEXT PRIMARY KEY,
		job_id TEXT NOT NULL,
		execution_id TEXT,
		staging_path TEXT NOT NULL,
		destination_path TEXT NOT NULL,
		expected_size INTEGER NOT NULL DEFAULT 0,
		expected_digest TEXT NOT NULL DEFAULT '',
		conflict_policy TEXT NOT NULL DEFAULT 'rename',
		phase TEXT NOT NULL DEFAULT 'prepared',
		cleanup_path TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		completed_at DATETIME,
		FOREIGN KEY (job_id) REFERENCES jobs(id) ON DELETE CASCADE,
		FOREIGN KEY (execution_id) REFERENCES job_executions(id) ON DELETE SET NULL
	)`); err != nil {
		return fmt.Errorf("create finalization_records: %w", err)
	}

	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_finalization_records_phase
		ON finalization_records(phase)`); err != nil {
		return fmt.Errorf("create index idx_finalization_records_phase: %w", err)
	}

	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_finalization_records_job_id
		ON finalization_records(job_id)`); err != nil {
		return fmt.Errorf("create index idx_finalization_records_job_id: %w", err)
	}

	// 8. Record migration completion marker if first run
	if migrationDone == 0 {
		if _, err := tx.Exec(`INSERT INTO app_settings (key, value, updated_at)
			VALUES ('v08_fnd1_migrated', '1', ?)`, time.Now()); err != nil {
			return fmt.Errorf("write V0.8 FND-1 migration marker: %w", err)
		}
	}

	return tx.Commit()
}

func (db *DB) migrateToV07NetworkControls() error {
	tx, err := db.conn.Begin()
	if err != nil {
		return fmt.Errorf("begin V0.7 migration: %w", err)
	}
	defer tx.Rollback()
	var migrationDone int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE key = 'v07_network_controls_migrated'`).Scan(&migrationDone); err != nil {
		return fmt.Errorf("read V0.7 migration marker: %w", err)
	}

	addColumn := func(table, name, ddl string) error {
		rows, err := tx.Query("PRAGMA table_info(" + table + ")")
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var cid, notNull, pk int
			var colName, typ string
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &colName, &typ, &notNull, &defaultValue, &pk); err != nil {
				rows.Close()
				return err
			}
			if colName == name {
				found = true
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if found {
			return nil
		}
		_, err = tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + ddl)
		return err
	}

	jobColumns := []struct{ name, ddl string }{
		{"network_policy_json", "network_policy_json TEXT NOT NULL DEFAULT '{}'"},
		{"effective_download_limit_bps", "effective_download_limit_bps INTEGER NOT NULL DEFAULT 0"},
		{"effective_upload_limit_bps", "effective_upload_limit_bps INTEGER NOT NULL DEFAULT 0"},
		{"network_reconcile_pending", "network_reconcile_pending BOOLEAN NOT NULL DEFAULT 0"},
	}
	for _, col := range jobColumns {
		if err := addColumn("jobs", col.name, col.ddl); err != nil {
			return fmt.Errorf("add jobs.%s: %w", col.name, err)
		}
	}

	torrentColumns := []struct{ name, ddl string }{
		{"seeding_mode", "seeding_mode TEXT NOT NULL DEFAULT 'none'"},
		{"seed_ratio_limit", "seed_ratio_limit REAL"},
		{"seed_time_limit_seconds", "seed_time_limit_seconds INTEGER"},
		{"seeding_started_at", "seeding_started_at DATETIME"},
		{"seeding_stop_reason", "seeding_stop_reason TEXT NOT NULL DEFAULT ''"},
		{"seeding_reconcile_pending", "seeding_reconcile_pending BOOLEAN NOT NULL DEFAULT 0"},
		{"custom_trackers_json", "custom_trackers_json TEXT NOT NULL DEFAULT '[]'"},
	}
	for _, col := range torrentColumns {
		if err := addColumn("torrent_jobs", col.name, col.ddl); err != nil {
			return fmt.Errorf("add torrent_jobs.%s: %w", col.name, err)
		}
	}

	if migrationDone == 0 {
		if _, err := tx.Exec(`UPDATE torrent_jobs
			SET seeding_mode = CASE WHEN seed_after_complete = 1 THEN 'unlimited' ELSE 'none' END`); err != nil {
			return fmt.Errorf("backfill seeding policy: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO app_settings (key, value, updated_at)
			VALUES ('v07_network_controls_migrated', '1', ?)`, time.Now()); err != nil {
			return fmt.Errorf("write V0.7 migration marker: %w", err)
		}
	}

	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS encrypted_secrets (
		scope TEXT NOT NULL,
		owner_id TEXT NOT NULL,
		field_name TEXT NOT NULL,
		ciphertext BLOB NOT NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (scope, owner_id, field_name)
	)`); err != nil {
		return fmt.Errorf("create encrypted_secrets: %w", err)
	}

	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tracker_sources (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		url TEXT NOT NULL UNIQUE,
		enabled BOOLEAN NOT NULL DEFAULT 1,
		refresh_interval_seconds INTEGER NOT NULL,
		etag TEXT NOT NULL DEFAULT '',
		last_modified TEXT NOT NULL DEFAULT '',
		last_checked_at DATETIME,
		last_success_at DATETIME,
		last_error TEXT NOT NULL DEFAULT '',
		tracker_count INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL
	)`); err != nil {
		return fmt.Errorf("create tracker_sources: %w", err)
	}
	if err := addColumn("tracker_sources", "tracker_count", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("add tracker_sources.tracker_count: %w", err)
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tracker_source_entries (
		source_id TEXT NOT NULL,
		tracker_url TEXT NOT NULL,
		created_at DATETIME NOT NULL,
		PRIMARY KEY (source_id, tracker_url),
		FOREIGN KEY (source_id) REFERENCES tracker_sources(id) ON DELETE CASCADE
	)`); err != nil {
		return fmt.Errorf("create tracker_source_entries: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_tracker_sources_due
		ON tracker_sources(enabled, last_checked_at)`); err != nil {
		return fmt.Errorf("create tracker source index: %w", err)
	}

	return tx.Commit()
}

// migrateFromV01 handles migration from V0.1 schema.
func (db *DB) migrateFromV01(q migrationExecer) error {
	rows, err := q.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return fmt.Errorf("query pragma table_info(jobs): %w", err)
	}
	defer rows.Close()

	hasAria2GID := false
	hasEngineID := false
	hasSpeedOld := false
	hasSpeedNew := false
	hasETASeconds := false
	hasEngine := false

	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan pragma table_info(jobs): %w", err)
		}
		switch name {
		case "aria2_gid":
			hasAria2GID = true
		case "engine_id":
			hasEngineID = true
		case "speed":
			hasSpeedOld = true
		case "speed_bytes_per_second":
			hasSpeedNew = true
		case "eta_seconds":
			hasETASeconds = true
		case "engine":
			hasEngine = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows.Err pragma table_info(jobs): %w", err)
	}

	// Add missing columns for V0.2
	if !hasEngineID && hasAria2GID {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN engine_id TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column engine_id: %w", err)
		}
		if _, err := q.Exec("UPDATE jobs SET engine_id = aria2_gid WHERE aria2_gid != ''"); err != nil {
			return fmt.Errorf("update engine_id from aria2_gid: %w", err)
		}
	}
	if !hasEngine {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN engine TEXT NOT NULL DEFAULT 'aria2'"); err != nil {
			return fmt.Errorf("add column engine: %w", err)
		}
	}
	if !hasSpeedNew && hasSpeedOld {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN speed_bytes_per_second INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add column speed_bytes_per_second: %w", err)
		}
		if _, err := q.Exec("UPDATE jobs SET speed_bytes_per_second = speed"); err != nil {
			return fmt.Errorf("update speed_bytes_per_second: %w", err)
		}
	}
	if !hasETASeconds {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN eta_seconds INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add column eta_seconds: %w", err)
		}
	}

	// Convert uppercase statuses to lowercase (V0.1 → V0.2)
	if _, err := q.Exec("UPDATE jobs SET status = LOWER(status) WHERE status != LOWER(status)"); err != nil {
		return fmt.Errorf("lowercase job status: %w", err)
	}

	return nil
}

// migrateToV03 adds V0.3 media download columns.
func (db *DB) migrateToV03(q migrationExecer) error {
	rows, err := q.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return fmt.Errorf("query pragma table_info(jobs): %w", err)
	}
	defer rows.Close()

	hasType := false
	hasMediaInfo := false

	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan pragma table_info(jobs): %w", err)
		}
		switch name {
		case "type":
			hasType = true
		case "media_info":
			hasMediaInfo = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows.Err pragma table_info(jobs): %w", err)
	}

	if !hasType {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN type TEXT NOT NULL DEFAULT 'download'"); err != nil {
			return fmt.Errorf("add column type: %w", err)
		}
	}
	if !hasMediaInfo {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN media_info TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column media_info: %w", err)
		}
	}

	return nil
}

func (db *DB) migrateToV04(q migrationExecer) error {
	// Create torrent_jobs table
	if _, err := q.Exec(`CREATE TABLE IF NOT EXISTS torrent_jobs (
		job_id TEXT PRIMARY KEY,
		info_hash TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL DEFAULT '',
		total_size INTEGER NOT NULL DEFAULT 0,
		seed_after_complete INTEGER NOT NULL DEFAULT 0,
		torrent_file_path TEXT NOT NULL DEFAULT '',
		FOREIGN KEY (job_id) REFERENCES jobs(id)
	)`); err != nil {
		return fmt.Errorf("create table torrent_jobs: %w", err)
	}

	// Create torrent_files table
	if _, err := q.Exec(`CREATE TABLE IF NOT EXISTS torrent_files (
		job_id TEXT NOT NULL,
		file_index INTEGER NOT NULL,
		path TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		selected INTEGER NOT NULL DEFAULT 1,
		priority TEXT NOT NULL DEFAULT 'normal',
		PRIMARY KEY (job_id, file_index),
		FOREIGN KEY (job_id) REFERENCES jobs(id)
	)`); err != nil {
		return fmt.Errorf("create table torrent_files: %w", err)
	}

	// Add index for looking up torrent jobs by info_hash
	if _, err := q.Exec(`CREATE INDEX IF NOT EXISTS idx_torrent_jobs_info_hash ON torrent_jobs(info_hash)`); err != nil {
		return fmt.Errorf("create index idx_torrent_jobs_info_hash: %w", err)
	}

	return nil
}

func (db *DB) migrateToV05(q migrationExecer) error {
	rows, err := q.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return fmt.Errorf("query pragma table_info(jobs): %w", err)
	}
	defer rows.Close()

	hasPriority := false
	hasBatchID := false

	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan pragma table_info(jobs): %w", err)
		}
		switch name {
		case "priority":
			hasPriority = true
		case "batch_id":
			hasBatchID = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows.Err pragma table_info(jobs): %w", err)
	}

	if !hasPriority {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN priority TEXT NOT NULL DEFAULT 'normal'"); err != nil {
			return fmt.Errorf("add column priority: %w", err)
		}
	}
	if !hasBatchID {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN batch_id TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column batch_id: %w", err)
		}
	}

	// Create job_queue table
	if _, err := q.Exec(`CREATE TABLE IF NOT EXISTS job_queue (
		job_id TEXT PRIMARY KEY,
		position INTEGER NOT NULL,
		action TEXT NOT NULL,
		enqueued_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		FOREIGN KEY (job_id) REFERENCES jobs(id)
	)`); err != nil {
		return fmt.Errorf("create table job_queue: %w", err)
	}

	if _, err := q.Exec(`CREATE INDEX IF NOT EXISTS idx_job_queue_position ON job_queue(position)`); err != nil {
		return fmt.Errorf("create index idx_job_queue_position: %w", err)
	}

	// Create app_settings table
	if _, err := q.Exec(`CREATE TABLE IF NOT EXISTS app_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at DATETIME NOT NULL
	)`); err != nil {
		return fmt.Errorf("create table app_settings: %w", err)
	}

	// Insert default max_concurrent_downloads if missing
	now := time.Now()
	if _, err := q.Exec(`INSERT OR IGNORE INTO app_settings (key, value, updated_at) VALUES ('max_concurrent_downloads', '3', ?)`, now); err != nil {
		return fmt.Errorf("insert default app_settings: %w", err)
	}

	// Backfill legacy QUEUED jobs that do not have a job_queue row yet
	queuedRows, err := q.Query("SELECT j.id, j.created_at FROM jobs j LEFT JOIN job_queue q ON j.id = q.job_id WHERE j.status = 'queued' AND q.job_id IS NULL ORDER BY j.created_at ASC, j.id ASC")
	if err != nil {
		return fmt.Errorf("query backfill legacy queued jobs: %w", err)
	}
	defer queuedRows.Close()

	type queuedBackfill struct {
		id        string
		createdAt time.Time
	}
	var backfills []queuedBackfill
	for queuedRows.Next() {
		var b queuedBackfill
		if scanErr := queuedRows.Scan(&b.id, &b.createdAt); scanErr != nil {
			return fmt.Errorf("scan backfill legacy queued job: %w", scanErr)
		}
		backfills = append(backfills, b)
	}
	if err := queuedRows.Err(); err != nil {
		return fmt.Errorf("rows.Err backfill legacy queued jobs: %w", err)
	}

	var pos int64 = 1
	for _, b := range backfills {
		if _, execErr := q.Exec(`INSERT OR IGNORE INTO job_queue (job_id, position, action, enqueued_at, updated_at) VALUES (?, ?, 'start', ?, ?)`, b.id, pos, b.createdAt, b.createdAt); execErr != nil {
			return fmt.Errorf("insert backfill legacy queued job %s: %w", b.id, execErr)
		}
		pos++
	}

	return nil
}

func (db *DB) migrateToV06(q migrationExecer) error {
	// Create categories table
	if _, err := q.Exec(`CREATE TABLE IF NOT EXISTS categories (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL COLLATE NOCASE,
		directory TEXT NOT NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL
	)`); err != nil {
		return fmt.Errorf("create table categories: %w", err)
	}

	if _, err := q.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_categories_name ON categories(name COLLATE NOCASE)`); err != nil {
		return fmt.Errorf("create index idx_categories_name: %w", err)
	}

	// PRAGMA table_info to check missing V0.6 columns in jobs
	rows, err := q.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return fmt.Errorf("query pragma table_info(jobs): %w", err)
	}
	defer rows.Close()

	hasCategoryID := false
	hasDestinationDir := false
	hasWorkDir := false
	hasConflictPolicy := false
	hasFinalPath := false

	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan pragma table_info(jobs): %w", err)
		}
		switch name {
		case "category_id":
			hasCategoryID = true
		case "destination_dir":
			hasDestinationDir = true
		case "work_dir":
			hasWorkDir = true
		case "conflict_policy":
			hasConflictPolicy = true
		case "final_path":
			hasFinalPath = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows.Err pragma table_info(jobs): %w", err)
	}

	if !hasCategoryID {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN category_id TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column category_id: %w", err)
		}
	}
	if !hasDestinationDir {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN destination_dir TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column destination_dir: %w", err)
		}
	}
	if !hasWorkDir {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN work_dir TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column work_dir: %w", err)
		}
	}
	if !hasConflictPolicy {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN conflict_policy TEXT NOT NULL DEFAULT 'rename'"); err != nil {
			return fmt.Errorf("add column conflict_policy: %w", err)
		}
	}
	if !hasFinalPath {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN final_path TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add column final_path: %w", err)
		}
	}

	// Seed initial categories ONLY on first migration to V0.6 (when category_id column was missing)
	if !hasCategoryID {
		now := time.Now()
		seeds := []struct {
			name string
			dir  string
		}{
			{"Video", "Video"},
			{"Music", "Music"},
			{"Archives", "Archives"},
			{"Torrents", "Torrents"},
		}
		for _, seed := range seeds {
			catID := uuid.New().String()
			if _, err := q.Exec("INSERT OR IGNORE INTO categories (id, name, directory, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
				catID, seed.name, seed.dir, now, now); err != nil {
				return fmt.Errorf("seed default category %s: %w", seed.name, err)
			}
		}
	}

	return nil
}

func (db *DB) migrateV06EngineCleanupPending(q migrationExecer) error {
	rows, err := q.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return fmt.Errorf("query pragma table_info(jobs): %w", err)
	}
	defer rows.Close()

	hasEngineCleanupPending := false

	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan pragma table_info(jobs): %w", err)
		}
		if name == "engine_cleanup_pending" {
			hasEngineCleanupPending = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows.Err pragma table_info(jobs): %w", err)
	}

	if !hasEngineCleanupPending {
		if _, err := q.Exec("ALTER TABLE jobs ADD COLUMN engine_cleanup_pending BOOLEAN NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add column engine_cleanup_pending: %w", err)
		}
	}

	return nil
}

// Conn returns the underlying sql.DB connection.
func (db *DB) Conn() *sql.DB {
	return db.conn
}

// Close closes the database connection.
func (db *DB) Close() error {
	return db.conn.Close()
}

// Transaction executes a function within a database transaction.
func (db *DB) Transaction(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit()
}

// --- Legacy V0.1 compat methods that delegate to repository ---

// CreateJob inserts a new job into the database.
func (db *DB) CreateJob(j *job.Job) error {
	repo := NewSQLiteJobRepository(db)
	return repo.Create(context.Background(), j)
}

// GetJob retrieves a single job by ID.
func (db *DB) GetJob(id string) (*job.Job, error) {
	repo := NewSQLiteJobRepository(db)
	return repo.GetByID(context.Background(), id)
}

// GetAllJobs retrieves all jobs.
func (db *DB) GetAllJobs() ([]*job.Job, error) {
	repo := NewSQLiteJobRepository(db)
	jobs, err := repo.List(context.Background())
	if err != nil {
		return nil, err
	}
	result := make([]*job.Job, len(jobs))
	for i := range jobs {
		result[i] = &jobs[i]
	}
	return result, nil
}

// UpdateJob updates an existing job.
func (db *DB) UpdateJob(j *job.Job) error {
	j.UpdatedAt = time.Now()
	repo := NewSQLiteJobRepository(db)
	return repo.Update(context.Background(), j)
}
