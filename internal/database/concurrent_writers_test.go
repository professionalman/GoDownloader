package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
)

// Transactions that read before they write wait for each other. Without the write lock at their start they fail with
// "database is locked" as soon as somebody else has written in between.
func TestTransactionsThatReadFirstWaitForEachOther(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "writers.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.conn.Exec(`CREATE TABLE counter (n INTEGER); INSERT INTO counter VALUES (0)`); err != nil {
		t.Fatal(err)
	}
	const writers, each = 6, 15
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range each {
				err := db.Transaction(ctx, func(tx *sql.Tx) error {
					var n int
					if err := tx.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `UPDATE counter SET n = ?`, n+1)
					return err
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	var n int
	if err := db.conn.QueryRow(`SELECT n FROM counter`).Scan(&n); err != nil || n != writers*each {
		t.Fatalf("counter is %d (%v), want %d", n, err, writers*each)
	}
}
