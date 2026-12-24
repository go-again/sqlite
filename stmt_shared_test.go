package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// seedInts creates t(x) holding 1..n.
func seedInts(t *testing.T, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, n int) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE t(x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (?)`, i); err != nil {
			t.Fatal(err)
		}
	}
}

func scanInts(t *testing.T, rows *sql.Rows) []int64 {
	t.Helper()
	var got []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// TestStmtTwoOpenRows: two Rows open at once on one connection-bound
// statement each get their own cursor. They used to step the same SQLite
// statement, so the second continued the first one's cursor and, closing,
// reset it to row 1: r1 read [1 1 2 3 4] and r2 [2 3 4], with no error.
func TestStmtTwoOpenRows(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		args []any
		q    string
	}{
		{"no args", nil, `SELECT x FROM t ORDER BY x`},
		{"with args", []any{0}, `SELECT x FROM t WHERE x > ? ORDER BY x`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, sc, _ := withSQLite3Conn(t, ":memory:")
			_ = db
			seedInts(t, sc, 4)
			tx, err := sc.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			st, err := tx.PrepareContext(ctx, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			r1, err := st.QueryContext(ctx, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer r1.Close()
			var got1 []int64
			if !r1.Next() {
				t.Fatalf("r1 has no first row: %v", r1.Err())
			}
			var v int64
			if err := r1.Scan(&v); err != nil {
				t.Fatal(err)
			}
			got1 = append(got1, v)

			r2, err := st.QueryContext(ctx, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			got2 := scanInts(t, r2)
			if err := r2.Close(); err != nil {
				t.Fatal(err)
			}
			got1 = append(got1, scanInts(t, r1)...)

			want := []int64{1, 2, 3, 4}
			if !slices.Equal(got1, want) || !slices.Equal(got2, want) {
				t.Fatalf("r1 = %v, r2 = %v; want both %v", got1, got2, want)
			}

			// The statement is reusable once both are closed.
			r1.Close()
			r3, err := st.QueryContext(ctx, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if got := scanInts(t, r3); !slices.Equal(got, want) {
				t.Fatalf("r3 = %v, want %v", got, want)
			}
			r3.Close()
		})
	}
}

// TestStmtExecWhileRowsOpen: Exec on a statement whose Rows is still open
// leaves that Rows' cursor alone. It used to drain and reset it.
func TestStmtExecWhileRowsOpen(t *testing.T) {
	ctx := context.Background()
	_, sc, _ := withSQLite3Conn(t, ":memory:")
	seedInts(t, sc, 4)
	st, err := sc.PrepareContext(ctx, `SELECT x FROM t ORDER BY x`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	r, err := st.QueryContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatal(r.Err())
	}
	var first int64
	if err := r.Scan(&first); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	got := append([]int64{first}, scanInts(t, r)...)
	if want := []int64{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

// TestStmtCloseWhileRowsOpen: closing a connection-bound statement while its
// Rows is open (database/sql closes the driver statement at once for a
// statement of a *sql.Conn or *sql.Tx) leaves the Rows working: they take
// the SQLite statement over and finalize it when they close. Before, Close
// reset the statement into the cache under the open Rows.
func TestStmtCloseWhileRowsOpen(t *testing.T) {
	ctx := context.Background()
	_, sc, _ := withSQLite3Conn(t, ":memory:")
	seedInts(t, sc, 4)
	st, err := sc.PrepareContext(ctx, `SELECT x FROM t ORDER BY x`)
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.QueryContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatal(r.Err())
	}
	var first int64
	if err := r.Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// The same SQL again, possibly from the statement cache, must not be the
	// statement the open Rows is stepping.
	if _, err := sc.ExecContext(ctx, `SELECT x FROM t ORDER BY x`); err != nil {
		t.Fatal(err)
	}
	got := append([]int64{first}, scanInts(t, r)...)
	if want := []int64{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// The rows finalized the handle rather than return it to the cache, so
	// the same SQL prepares afresh and runs from row 1.
	r2, err := sc.QueryContext(ctx, `SELECT x FROM t ORDER BY x`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := scanInts(t, r2), []int64{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Fatalf("after close: rows = %v, want %v", got, want)
	}
	r2.Close()
}

// TestScriptArgsConsumedInOrder: in a multi-statement Exec or Query,
// positional arguments are taken in order across the statements, as
// mattn/go-sqlite3 does. Every statement used to be bound from the first
// argument, so the script below inserted 1, 1.
func TestScriptArgsConsumedInOrder(t *testing.T) {
	ctx := context.Background()
	for _, driverName := range []string{DriverNameSQLite3, "sqlite"} {
		t.Run(driverName, func(t *testing.T) {
			db, err := sql.Open(driverName, ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.ExecContext(ctx, `CREATE TABLE t(x, y)`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (?, ?); INSERT INTO t VALUES (?, ?)`, 1, 2, 3, 4); err != nil {
				t.Fatal(err)
			}
			// ?NNN counts from the statement's own first argument.
			if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (?1, ?1); INSERT INTO t VALUES (?2, ?1)`, 5, 6, 7); err != nil {
				t.Fatal(err)
			}
			// A named argument is found by name in every statement, and the
			// positional ones still follow in order.
			if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (:a, ?); INSERT INTO t VALUES (:a, ?); INSERT INTO t VALUES (?, :a)`,
				sql.Named("a", 8), 9, 10, 11); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(ctx, `SELECT x, y FROM t ORDER BY rowid`)
			if err != nil {
				t.Fatal(err)
			}
			var got [][2]int64
			for rows.Next() {
				var p [2]int64
				if err := rows.Scan(&p[0], &p[1]); err != nil {
					t.Fatal(err)
				}
				got = append(got, p)
			}
			rows.Close()
			want := [][2]int64{{1, 2}, {3, 4}, {5, 5}, {7, 6}, {8, 9}, {8, 10}, {11, 8}}
			if !slices.Equal(got, want) {
				t.Fatalf("rows = %v, want %v", got, want)
			}

			// Query: the statement that returns the rows gets its own arguments.
			var y int64
			if err := db.QueryRowContext(ctx, `DELETE FROM t WHERE x = ?; SELECT y FROM t WHERE x = ?`, 1, 3).Scan(&y); err != nil {
				t.Fatal(err)
			}
			if y != 4 {
				t.Fatalf("y = %d, want 4", y)
			}
		})
	}
}

// TestExtraArgsRejected: a positional argument no statement uses is an
// error, in a script and in a single statement; it used to be ignored, so a
// script's arguments meant for statements that never got them went unnoticed.
// Named arguments a statement doesn't use are allowed.
func TestExtraArgsRejected(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		q    string
		args []any
	}{
		{`DELETE FROM t WHERE x = 1`, []any{2}},
		{`INSERT INTO t VALUES (?)`, []any{1, 2}},
		{`INSERT INTO t VALUES (?); INSERT INTO t VALUES (?)`, []any{1, 2, 3}},
		{`CREATE TABLE IF NOT EXISTS u(y); CREATE TABLE IF NOT EXISTS v(z)`, []any{1}},
		// SQLite's tail after the last statement keeps what follows its
		// semicolon; the statement is still known to be the last.
		{"\n\tINSERT INTO t VALUES (?);\n", []any{1, 2}},
		{"INSERT INTO t VALUES (?); -- done", []any{1, 2}},
		{"INSERT INTO t VALUES (?); /* done */ ;", []any{1, 2}},
		// A positional argument skipped over, not past the last one used.
		{`INSERT INTO t VALUES (:a)`, []any{5, sql.Named("a", 8)}},
	} {
		if _, err := db.ExecContext(ctx, tc.q, tc.args...); err == nil || !strings.Contains(err.Error(), "argument") {
			t.Errorf("Exec(%q, %v) = %v, want an unused-argument error", tc.q, tc.args, err)
		}
		if rows, err := db.QueryContext(ctx, tc.q, tc.args...); err == nil {
			rows.Close()
			t.Errorf("Query(%q, %v) succeeded, want an unused-argument error", tc.q, tc.args)
		}
	}
	// A single statement is rejected before it runs. A script runs statement
	// by statement, so the check comes before its last statement runs: the
	// first INSERT of the three-argument script has run, its second has not.
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 { // one per Exec and Query of the script
		t.Fatalf("%d rows inserted, want 2", n)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (:a)`, sql.Named("a", 1), sql.Named("b", 2)); err != nil {
		t.Fatalf("unused named argument: %v", err)
	}
}
