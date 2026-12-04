package database

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// covV01Fixture creates a V0.1-era jobs table with legacy columns and representative rows.
func covV01Fixture(t *testing.T, conn *sql.DB) {
	t.Helper()
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := conn.Exec(`CREATE TABLE jobs (
		id TEXT PRIMARY KEY,
		source TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'DOWNLOADING',
		total_bytes INTEGER NOT NULL DEFAULT 0,
		completed_bytes INTEGER NOT NULL DEFAULT 0,
		progress REAL NOT NULL DEFAULT 0,
		speed INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		aria2_gid TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	for i, st := range []string{"QUEUED", "QUEUED", "DOWNLOADING", "COMPLETED"} {
		if _, err := conn.Exec(`INSERT INTO jobs (id, source, status, speed, aria2_gid, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, fmt.Sprintf("v01-%d", i), "http://x/"+st, st, 100*(i+1),
			fmt.Sprintf("gid-%d", i), now.Add(time.Duration(i)*time.Minute), now); err != nil {
			t.Fatal(err)
		}
	}
}

type covMigrationState struct {
	schema     []string
	settings   []string
	categories int
	jobs       []string
	queue      []string
}

func covReadMigrationState(t *testing.T, conn *sql.DB) covMigrationState {
	t.Helper()
	var st covMigrationState
	st.schema = covSchema(t, conn)
	collect := func(q string) []string {
		rows, err := conn.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	// The V0.9.1 marker value is a timestamp-free constant, the others are '1'; ordering is by key.
	st.settings = collect(`SELECT key || '=' || value FROM app_settings ORDER BY key`)
	if err := conn.QueryRow(`SELECT COUNT(*) FROM categories`).Scan(&st.categories); err != nil {
		t.Fatal(err)
	}
	st.jobs = collect(`SELECT id || '|' || status || '|' || engine_id || '|' || speed_bytes_per_second || '|' || engine FROM jobs ORDER BY id`)
	st.queue = collect(`SELECT job_id || '@' || position FROM job_queue ORDER BY job_id`)
	return st
}

var covMemSeq int

// newCovMemDB returns an unmigrated DB backed by a private in-memory SQLite database on the fault driver.
// A single pooled connection keeps the in-memory database alive and makes operation order deterministic.
func newCovMemDB(t *testing.T, fixture func(t *testing.T, conn *sql.DB)) *DB {
	t.Helper()
	covMemSeq++
	conn, err := sql.Open(covFaultDriverName, fmt.Sprintf("file:covmem%d?mode=memory&_busy_timeout=5000", covMemSeq))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	if fixture != nil {
		fixture(t, conn)
	}
	return &DB{conn: conn, path: ":memory:"}
}

// Known crash-consistency gaps (reported as bugs, not fixed here): a fault at these statements leaves state that a
// clean re-run does not repair, because the re-run detects the already-added column and skips the data step.
var covKnownNonAtomicMigrationSteps = []string{
	"UPDATE jobs SET engine_id = aria2_gid",          // V0.1: GIDs are never backfilled
	"UPDATE jobs SET speed_bytes_per_second = speed", // V0.1: speeds are never backfilled
	"INSERT OR IGNORE INTO job_queue",                // V0.5: backfill restarts positions at 1
	"ALTER TABLE jobs ADD COLUMN destination_dir",    // V0.6: default categories are never seeded
	"ALTER TABLE jobs ADD COLUMN work_dir",           // V0.6
	"ALTER TABLE jobs ADD COLUMN conflict_policy",    // V0.6
	"ALTER TABLE jobs ADD COLUMN final_path",         // V0.6
	"INSERT OR IGNORE INTO categories",               // V0.6: partially seeded categories are not completed
}

// Pre-checks that read a "migrated" marker outside the migration transaction deliberately ignore read errors and
// fall through to the transactional path, which re-reads the marker and does surface errors.
func covIsMarkerPreCheck(q string) bool {
	return strings.HasPrefix(q, "SELECT COUNT(*) FROM app_settings WHERE key")
}

func covMatchesAny(q string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(strings.TrimSpace(q), p) {
			return true
		}
	}
	return false
}

// runMigrateFaultSweep injects a fault at every driver operation of migrate() and then checks that a clean
// re-run of migrate() on the same database (the next application start) succeeds and converges on the state of an
// uninterrupted migration.
func runMigrateFaultSweep(t *testing.T, fixture func(t *testing.T, conn *sql.DB)) (faults int, knownDivergent []string) {
	t.Helper()
	ref := newCovMemDB(t, fixture)
	if err := ref.migrate(); err != nil {
		t.Fatalf("reference migrate: %v", err)
	}
	want := covReadMigrationState(t, ref.conn)
	ref.conn.Close()
	if want.categories != 4 || len(want.settings) < 4 {
		t.Fatalf("reference migration incomplete: %+v", want)
	}

	for k := 1; k <= 400; k++ {
		db := newCovMemDB(t, fixture)
		covFaults.arm(k)
		err := db.migrate()
		fired, q := covFaults.disarm()
		if !fired {
			if err != nil {
				t.Fatalf("unfaulted migrate failed: %v", err)
			}
			if got := covReadMigrationState(t, db.conn); !reflect.DeepEqual(got, want) {
				t.Fatalf("unfaulted migrate state differs from reference")
			}
			db.conn.Close()
			return faults, knownDivergent
		}
		faults++
		if !errors.Is(err, errCovInjected) && !covIsMarkerPreCheck(q) {
			t.Errorf("fault at op %d (%s) was swallowed: err=%v", k, shortSQL(q), err)
		}
		if err := db.migrate(); err != nil {
			t.Errorf("re-run after fault at op %d (%s) failed: %v", k, shortSQL(q), err)
			db.conn.Close()
			continue
		}
		got := covReadMigrationState(t, db.conn)
		if !reflect.DeepEqual(got.schema, want.schema) {
			t.Errorf("schema did not converge after fault at op %d (%s)", k, shortSQL(q))
		}
		if !reflect.DeepEqual(got.settings, want.settings) {
			t.Errorf("migration markers did not converge after fault at op %d (%s): %v vs %v", k, shortSQL(q), got.settings, want.settings)
		}
		if !reflect.DeepEqual(got, want) {
			if covMatchesAny(q, covKnownNonAtomicMigrationSteps) {
				knownDivergent = append(knownDivergent, shortSQL(q))
			} else {
				t.Errorf("data did not converge after fault at op %d (%s): got %+v want %+v", k, shortSQL(q), got, want)
			}
		}
		db.conn.Close()
	}
	t.Fatal("migrate fault sweep did not terminate")
	return
}

func TestCov_MigrateFaultInjectionFreshDatabase(t *testing.T) {
	faults, known := runMigrateFaultSweep(t, nil)
	if faults < 50 {
		t.Fatalf("only %d fault points exercised", faults)
	}
	t.Logf("%d fault points; known non-converging steps: %v", faults, known)
}

func TestCov_MigrateFaultInjectionFromV01(t *testing.T) {
	faults, known := runMigrateFaultSweep(t, covV01Fixture)
	if faults < 60 {
		t.Fatalf("only %d fault points exercised", faults)
	}
	t.Logf("%d fault points; known non-converging steps: %v", faults, known)
}

func TestCov_MigrateFromV01ConvertsLegacyData(t *testing.T) {
	db := newCovMemDB(t, covV01Fixture)
	defer db.conn.Close()
	if err := db.migrate(); err != nil {
		t.Fatal(err)
	}
	st := covReadMigrationState(t, db.conn)
	wantJobs := []string{
		"v01-0|queued|gid-0|100|aria2", "v01-1|queued|gid-1|200|aria2",
		"v01-2|downloading|gid-2|300|aria2", "v01-3|completed|gid-3|400|aria2",
	}
	if !reflect.DeepEqual(st.jobs, wantJobs) {
		t.Errorf("jobs = %v", st.jobs)
	}
	if !reflect.DeepEqual(st.queue, []string{"v01-0@1", "v01-1@2"}) {
		t.Errorf("legacy queued jobs not backfilled in created order: %v", st.queue)
	}
	// Running every migration again is a no-op.
	if err := db.migrate(); err != nil {
		t.Fatal(err)
	}
	if again := covReadMigrationState(t, db.conn); !reflect.DeepEqual(again, st) {
		t.Errorf("second migrate changed state")
	}
}
