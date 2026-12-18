package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"testing"
)

// TestCloseFinalizesOpenStatements: closing a connection the driver's user
// left a statement and its rows open on finalizes them, so the connection does
// not live on as a zombie holding its transaction's lock, and closing or using
// them afterwards is safe.
func TestCloseFinalizesOpenStatements(t *testing.T) {
	for _, dsnq := range []string{"", "?_stmt_cache_size=0"} {
		t.Run("dsn"+dsnq, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.db")
			d := newDriver()
			ci, err := d.Open(path + dsnq)
			if err != nil {
				t.Fatal(err)
			}
			c := ci.(*conn)
			if _, err := c.Exec("CREATE TABLE t(x); INSERT INTO t VALUES(1),(2)", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Exec("BEGIN IMMEDIATE", nil); err != nil {
				t.Fatal(err)
			}
			s, err := c.Prepare("SELECT x FROM t")
			if err != nil {
				t.Fatal(err)
			}
			r, err := s.(*stmt).query(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Next(make([]driver.Value, 1)); err != nil {
				t.Fatal(err)
			}
			s2, err := c.Prepare("SELECT 1") // prepared, never run
			if err != nil {
				t.Fatal(err)
			}

			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// The write lock is gone with the connection.
			c2i, err := d.Open(path + "?_pragma=busy_timeout(0)")
			if err != nil {
				t.Fatal(err)
			}
			defer c2i.Close()
			if _, err := c2i.(*conn).Exec("INSERT INTO t VALUES(3)", nil); err != nil {
				t.Fatalf("write after the other connection closed: %v", err)
			}

			// Using them afterwards reports a bad connection.
			if err := r.Next(make([]driver.Value, 1)); !errors.Is(err, driver.ErrBadConn) {
				t.Errorf("rows.Next after conn.Close: %v, want driver.ErrBadConn", err)
			}
			if _, err := s.(*stmt).exec(context.Background(), nil); !errors.Is(err, driver.ErrBadConn) {
				t.Errorf("stmt exec after conn.Close: %v, want driver.ErrBadConn", err)
			}
			if _, err := s2.(*stmt).query(context.Background(), nil); !errors.Is(err, driver.ErrBadConn) {
				t.Errorf("stmt query after conn.Close: %v, want driver.ErrBadConn", err)
			}
			if _, err := c.Prepare("SELECT 1"); !errors.Is(err, driver.ErrBadConn) {
				t.Errorf("Prepare after conn.Close: %v, want driver.ErrBadConn", err)
			}
			if n := s2.(*stmt).ColumnCount(); n != 0 {
				t.Errorf("ColumnCount after conn.Close: %d, want 0", n)
			}
			if got := r.(*rows).ColumnTypeDatabaseTypeName(0); got != "" {
				t.Errorf("ColumnTypeDatabaseTypeName after conn.Close: %q, want \"\"", got)
			}

			// Closing them afterwards, twice, does nothing.
			for range 2 {
				if err := r.Close(); err != nil {
					t.Errorf("rows.Close after conn.Close: %v", err)
				}
				if err := s.Close(); err != nil {
					t.Errorf("stmt.Close after conn.Close: %v", err)
				}
				if err := s2.Close(); err != nil {
					t.Errorf("stmt.Close after conn.Close: %v", err)
				}
			}
		})
	}
}

// TestPreparedStatementsKeepLookaside: statements Prepare returns are
// prepared with SQLITE_PREPARE_PERSISTENT, so keeping many open does not use
// up the connection's lookaside memory; prepared without it, the same
// statements hold most of it.
func TestPreparedStatementsKeepLookaside(t *testing.T) {
	ci, err := newDriver().Open(":memory:?_stmt_cache_size=0")
	if err != nil {
		t.Fatal(err)
	}
	c := ci.(*conn)
	defer c.Close()

	used := func() int {
		cur, _, err := c.Status(DBStatusLookasideUsed, false)
		if err != nil {
			t.Fatal(err)
		}
		return cur
	}
	const n = 64
	query := "SELECT value FROM json_each('[1,2,3]') WHERE value > ?"

	base := used()
	var kept []driver.Stmt
	for range n {
		s, err := c.Prepare(query)
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, s)
	}
	persistent := used() - base
	for _, s := range kept {
		s.Close()
	}

	base = used()
	kept = kept[:0]
	for range n {
		s, err := c.newStmtContext(context.Background(), query, false)
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, s)
	}
	transient := used() - base
	for _, s := range kept {
		s.Close()
	}

	t.Logf("lookaside slots held by %d statements: persistent %d, not persistent %d", n, persistent, transient)
	if transient == 0 || persistent*4 > transient {
		t.Errorf("lookaside held: persistent %d, not persistent %d; want persistent well below", persistent, transient)
	}
}
