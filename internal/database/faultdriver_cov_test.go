package database

// Test-only fault-injecting database/sql driver.
//
// It wraps go-sqlite3 and makes the k-th driver operation (prepare, exec, query, begin or commit) fail with
// errCovInjected. Sweeping k from 1 upward until an operation completes without the fault firing exercises every
// database error branch of the code under test deterministically, without touching production code.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"
)

const covFaultDriverName = "sqlite3_cov_fault"

var errCovInjected = errors.New("cov: injected driver fault")

type covFaultState struct {
	mu     sync.Mutex
	n      int
	failAt int
	fired  bool
	query  string
}

var covFaults = &covFaultState{}

func (s *covFaultState) hit(q string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failAt == 0 {
		return nil
	}
	s.n++
	if s.n == s.failAt {
		s.fired = true
		s.query = q
		return errCovInjected
	}
	return nil
}

func (s *covFaultState) arm(k int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n, s.failAt, s.fired, s.query = 0, k, false, ""
}

func (s *covFaultState) disarm() (fired bool, query string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fired, query = s.fired, s.query
	s.n, s.failAt, s.fired, s.query = 0, 0, false, ""
	return fired, query
}

func init() {
	sql.Register(covFaultDriverName, &covFaultDriver{base: &sqlite3.SQLiteDriver{}})
}

type covFaultDriver struct{ base driver.Driver }

func (d *covFaultDriver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &covFaultConn{c: c}, nil
}

type covFaultConn struct{ c driver.Conn }

func (f *covFaultConn) Prepare(q string) (driver.Stmt, error) {
	return f.PrepareContext(context.Background(), q)
}

func (f *covFaultConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	if err := covFaults.hit(q); err != nil {
		return nil, err
	}
	return f.c.(driver.ConnPrepareContext).PrepareContext(ctx, q)
}

func (f *covFaultConn) Close() error { return f.c.Close() }

func (f *covFaultConn) Begin() (driver.Tx, error) {
	return f.BeginTx(context.Background(), driver.TxOptions{})
}

func (f *covFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := covFaults.hit("BEGIN"); err != nil {
		return nil, err
	}
	tx, err := f.c.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &covFaultTx{tx: tx}, nil
}

func (f *covFaultConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := covFaults.hit(q); err != nil {
		return nil, err
	}
	return f.c.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (f *covFaultConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := covFaults.hit(q); err != nil {
		return nil, err
	}
	return f.c.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (f *covFaultConn) Ping(ctx context.Context) error {
	if p, ok := f.c.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (f *covFaultConn) CheckNamedValue(nv *driver.NamedValue) error {
	if c, ok := f.c.(driver.NamedValueChecker); ok {
		return c.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type covFaultTx struct{ tx driver.Tx }

func (t *covFaultTx) Commit() error {
	if err := covFaults.hit("COMMIT"); err != nil {
		_ = t.tx.Rollback()
		return err
	}
	return t.tx.Commit()
}

func (t *covFaultTx) Rollback() error { return t.tx.Rollback() }

// openCovFaultConn opens a raw *sql.DB on the fault driver for a file in dir.
func openCovFaultConn(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn, err := sql.Open(covFaultDriverName, path+"?_busy_timeout=5000&_sync=OFF")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

var covDBSeq int

// newCovFaultDB returns a fully migrated DB whose connection goes through the fault driver.
func newCovFaultDB(t *testing.T) *DB {
	t.Helper()
	covDBSeq++
	path := filepath.Join(t.TempDir(), fmt.Sprintf("cov%d.db", covDBSeq))
	db := &DB{conn: openCovFaultConn(t, path), path: path}
	if err := db.migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

type covFaultOutcome struct {
	k     int
	query string
	err   error
}

// covFaultSweep runs prepare+run once per k, failing the k-th driver operation performed by run, until run completes
// without reaching k. prepare must build fresh state each time; its own operations are not counted.
func covFaultSweep(t *testing.T, prepare func(t *testing.T) func() error) []covFaultOutcome {
	t.Helper()
	var outcomes []covFaultOutcome
	for k := 1; k <= 400; k++ {
		run := prepare(t)
		covFaults.arm(k)
		err := run()
		fired, q := covFaults.disarm()
		if !fired {
			if err != nil {
				t.Fatalf("unfaulted run (k=%d) failed: %v", k, err)
			}
			if k == 1 {
				t.Fatalf("run performed no driver operations")
			}
			return outcomes
		}
		outcomes = append(outcomes, covFaultOutcome{k: k, query: q, err: err})
	}
	t.Fatalf("fault sweep did not terminate")
	return nil
}

// requireAllFaultsSurface asserts that every injected fault surfaced as an error wrapping errCovInjected.
func requireAllFaultsSurface(t *testing.T, outcomes []covFaultOutcome) {
	t.Helper()
	if len(outcomes) == 0 {
		t.Fatal("no faults injected")
	}
	for _, o := range outcomes {
		if !errors.Is(o.err, errCovInjected) {
			t.Errorf("fault at op %d (%q) was not surfaced: err=%v", o.k, shortSQL(o.query), o.err)
		}
	}
}

func shortSQL(q string) string {
	if len(q) > 80 {
		return q[:80] + "..."
	}
	return q
}

// covSchema returns the sorted list of schema object names (tables and indexes) plus column lists of tables.
func covSchema(t *testing.T, conn *sql.DB) []string {
	t.Helper()
	rows, err := conn.Query(`SELECT type, name FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	var objs, tables []string
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, typ+":"+name)
		if typ == "table" {
			tables = append(tables, name)
		}
	}
	rows.Close()
	for _, tbl := range tables {
		cols, err := conn.Query(`SELECT name FROM pragma_table_info(?)`, tbl)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for cols.Next() {
			var n string
			_ = cols.Scan(&n)
			names = append(names, n)
		}
		cols.Close()
		sort.Strings(names)
		objs = append(objs, fmt.Sprintf("cols:%s=%v", tbl, names))
	}
	return objs
}
