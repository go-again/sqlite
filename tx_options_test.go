package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

// TestBeginTxReadOnly: a ReadOnly transaction refuses a statement that
// writes, before it runs, with SQLITE_READONLY; reads work, and the
// connection writes again once it ends. ReadOnly used to change only the
// BEGIN mode, so an INSERT inside it succeeded.
func TestBeginTxReadOnly(t *testing.T) {
	ctx := context.Background()
	_, sc, _ := withSQLite3Conn(t, ":memory:")
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	for _, end := range []string{"commit", "rollback"} {
		tx, err := sc.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `EXPLAIN INSERT INTO t VALUES (1)`); err != nil {
			tx.Rollback()
			t.Fatalf("EXPLAIN INSERT in a read-only transaction: %v", err)
		}
		for _, q := range []string{`INSERT INTO t VALUES (1)`, `SELECT 1; DELETE FROM t`, `CREATE TEMP TABLE tt(y)`, `PRAGMA user_version = 5`} {
			_, err := tx.ExecContext(ctx, q)
			var se *Error
			if !errors.As(err, &se) || se.Code() != sqlite3.SQLITE_READONLY {
				tx.Rollback() // a Tx left open would block the cleanup's Close
				t.Fatalf("%s in a read-only transaction: %v, want SQLITE_READONLY", q, err)
			}
		}
		if rows, err := tx.QueryContext(ctx, `INSERT INTO t VALUES (1) RETURNING x`); err == nil {
			rows.Close()
			tx.Rollback()
			t.Fatal("INSERT … RETURNING through Query in a read-only transaction succeeded")
		}
		if err := sc.Raw(func(dc any) error { return dc.(*conn).Deserialize([]byte("x")) }); !errors.Is(err, errReadOnlyTx) {
			tx.Rollback()
			t.Fatalf("Deserialize in a read-only transaction: %v, want errReadOnlyTx", err)
		}
		if end == "commit" {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sc.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
			t.Fatalf("after %s: %v", end, err)
		}
	}
	var n int
	if err := sc.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("count = %d, %v; want the 2 inserts made outside the transactions", n, err)
	}
}

// TestBeginTxIsolation: every level up to serializable is satisfied by
// SQLite's serializable transactions; a stronger one is refused. Every
// level used to be accepted silently.
func TestBeginTxIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for level := sql.LevelDefault; level <= sql.LevelSerializable; level++ {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: level})
		if err != nil {
			t.Fatalf("%v: %v", level, err)
		}
		tx.Rollback()
	}
	for _, level := range []sql.IsolationLevel{sql.LevelLinearizable, -1} {
		if tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: level}); err == nil {
			tx.Rollback()
			t.Fatalf("%v accepted", level)
		}
	}
}
