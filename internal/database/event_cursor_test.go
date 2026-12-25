package database

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Events are published while downloads are locked. When another program keeps the database busy, they still get rising
// numbers soon, and later ones never fall behind the numbers that were given out meanwhile.
func TestEventNumbersDoNotWaitForABusyDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cursor.db")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewSQLiteExecutionRepository(db)
	last := int64(0)
	next := func() {
		t.Helper()
		n, err := repo.AdvanceEventCursor(ctx, "global")
		if err != nil || n != last+1 {
			t.Fatalf("got %d, %v after %d", n, err, last)
		}
		last = n
	}
	for range 3 {
		next()
	}

	other, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	for range 50 {
		next()
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("50 events took %s", took)
	}
	// A window that loads its list now has to know about them.
	if n, err := repo.GetEventCursor(ctx, "global"); err != nil || n != last {
		t.Errorf("the current number is %d, %v, want %d", n, err, last)
	}
	// Started while the database is busy: the numbers go on after the stored one.
	if n, err := NewSQLiteExecutionRepository(db).AdvanceEventCursor(ctx, "global"); err != nil || n != 4 {
		t.Errorf("a new start got %d, %v", n, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	next()
	if stored, err := NewSQLiteExecutionRepository(db).GetEventCursor(ctx, "global"); err != nil || stored != last {
		t.Fatalf("stored %d, %v, want %d", stored, err, last)
	}

	// Other writes got their connections back with the long wait.
	var wait int
	for range 3 {
		if err := db.conn.QueryRow(`PRAGMA busy_timeout`).Scan(&wait); err != nil || wait != int(busyTimeout.Milliseconds()) {
			t.Fatalf("other writes wait %d ms, %v", wait, err)
		}
	}
}
