package database

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// Event numbers are stored in blocks. A new start never repeats one, and a window that loads its list learns the last one.
func TestEventNumbersAfterARestart(t *testing.T) {
	ctx := context.Background()
	db, err := New(filepath.Join(t.TempDir(), "cursor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	last := int64(0)
	for start := range 3 {
		repo := NewSQLiteExecutionRepository(db)
		current, err := repo.GetEventCursor(ctx, "global")
		if err != nil || current < last {
			t.Fatalf("start %d begins with %d, %v after %d", start, current, err, last)
		}
		last = current
		for range cursorBlock + 2 { // also into the next block
			n, err := repo.AdvanceEventCursor(ctx, "global")
			if err != nil || n != last+1 {
				t.Fatalf("got %d, %v after %d", n, err, last)
			}
			last = n
			if n, err := repo.GetEventCursor(ctx, "global"); err != nil || n != last {
				t.Fatalf("the current number is %d, %v, want %d", n, err, last)
			}
		}
	}
}

// A window that loads its list while the first event is stored must not take the end of the block for the current number: it
// would ignore every event up to there.
func TestCurrentNumberWhileTheFirstBlockIsStored(t *testing.T) {
	ctx := context.Background()
	db, err := New(filepath.Join(t.TempDir(), "cursor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for n := range 50 {
		scope := fmt.Sprint(n)
		repo := NewSQLiteExecutionRepository(db)
		done := make(chan error, 1)
		go func() {
			_, err := repo.AdvanceEventCursor(ctx, scope)
			done <- err
		}()
		for running := true; running; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				running = false
			default:
			}
			if current, err := repo.GetEventCursor(ctx, scope); err != nil || current > 1 {
				t.Fatalf("the current number is %d, %v, but only one was given out", current, err)
			}
		}
	}
}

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
	for range cursorBlock { // the first block is used up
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
	if n, err := NewSQLiteExecutionRepository(db).AdvanceEventCursor(ctx, "global"); err != nil || n != cursorBlock+1 {
		t.Errorf("a new start got %d, %v", n, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	next()
	if stored, err := NewSQLiteExecutionRepository(db).GetEventCursor(ctx, "global"); err != nil || stored < last {
		t.Fatalf("stored %d, %v, want at least %d", stored, err, last)
	}

	// Other writes got their connections back with the long wait.
	var wait int
	for range 3 {
		if err := db.conn.QueryRow(`PRAGMA busy_timeout`).Scan(&wait); err != nil || wait != int(busyTimeout.Milliseconds()) {
			t.Fatalf("other writes wait %d ms, %v", wait, err)
		}
	}
}
