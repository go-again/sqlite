package sqlitex_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	sqlite "gosqlite.org"
	"gosqlite.org/sqlitex"
)

// assertNoOpenTx fails the test when conn still has a transaction open: BEGIN
// is refused inside one.
func assertNoOpenTx(t *testing.T, conn *sql.Conn) {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatalf("a transaction is still open on the connection: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, conn *sql.Conn, table string) int64 {
	t.Helper()
	n, err := sqlitex.ResultInt(context.Background(), conn, "SELECT count(*) FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newConn(t *testing.T) *sql.Conn {
	t.Helper()
	db := openDB(t)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(context.Background(), `CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	return conn
}

// Regression: Save ran its ROLLBACK TO and RELEASE under the caller's context.
// After a cancel, database/sql refused both, the savepoint stayed open with the
// aborted insert in it, and the connection's next COMMIT saved that insert.
func TestSave_RollsBackAfterCancel(t *testing.T) {
	conn := newConn(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := func() (err error) {
		release, err := sqlitex.Save(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		defer release(&err)
		if _, err := conn.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		cancel()
		return ctx.Err()
	}()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	assertNoOpenTx(t, conn)
	if n := countRows(t, conn, "t"); n != 0 {
		t.Fatalf("the canceled savepoint's insert was kept: %d rows", n)
	}
}

// Regression: ImmediateTransaction's ROLLBACK ran under the canceled context
// and never executed, leaving BEGIN IMMEDIATE (and its write lock) open.
func TestImmediateTransaction_RollsBackAfterCancel(t *testing.T) {
	conn := newConn(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := sqlitex.ImmediateTransaction(ctx, conn, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
			return err
		}
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	assertNoOpenTx(t, conn)
	if n := countRows(t, conn, "t"); n != 0 {
		t.Fatalf("the canceled transaction's insert was kept: %d rows", n)
	}
}

// A cancel that lands after fn's work still rolls back, as Transaction does,
// and the error is returned as is.
func TestImmediateTransaction_RollsBackAfterLateCancel(t *testing.T) {
	conn := newConn(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := sqlitex.ImmediateTransaction(ctx, conn, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO t VALUES (1)`)
		cancel()
		return err
	})
	if err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled itself", err)
	}
	assertNoOpenTx(t, conn)
	if n := countRows(t, conn, "t"); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
}

// fn's own error comes back unchanged (not wrapped) when the cleanup works.
func TestSaveAndImmediateTransaction_ReturnErrorUnchanged(t *testing.T) {
	conn := newConn(t)
	ctx := context.Background()
	sentinel := errors.New("sentinel")
	err := sqlitex.ImmediateTransaction(ctx, conn, func(*sql.Conn) error { return sentinel })
	if err != sentinel {
		t.Fatalf("ImmediateTransaction: err = %#v, want the sentinel itself", err)
	}
	err = func() (err error) {
		release, err := sqlitex.Save(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		defer release(&err)
		return sentinel
	}()
	if err != sentinel {
		t.Fatalf("Save: err = %#v, want the sentinel itself", err)
	}
}

// A savepoint the work itself rolled back (here by an inner ROLLBACK) is gone
// when release tries to keep it, and release reports that.
func TestSave_ReportsLostWork(t *testing.T) {
	conn := newConn(t)
	ctx := context.Background()
	err := func() (err error) {
		release, err := sqlitex.Save(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		defer release(&err)
		if _, err := conn.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		_, err = conn.ExecContext(ctx, `ROLLBACK`)
		return err
	}()
	if err == nil || !strings.Contains(err.Error(), "release savepoint") {
		t.Fatalf("err = %v, want the failed release", err)
	}
}

var migrateCancel context.CancelFunc

func init() {
	sqlite.MustRegisterScalarFunction("sqlitex_test_cancel", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		if migrateCancel != nil {
			migrateCancel()
		}
		return int64(0), nil
	})
}

// Regression: a migration canceled mid-way kept its transaction open (the
// ROLLBACK ran under the canceled context), and Migrate returned the connection
// to the pool with the half-applied migration in it.
func TestMigrate_RollsBackAfterCancel(t *testing.T) {
	db := openDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	migrateCancel = cancel
	defer func() { migrateCancel = nil }()
	fsys := fstest.MapFS{
		"0001_half.sql": {Data: []byte(`CREATE TABLE half(x); SELECT sqlitex_test_cancel();`)},
	}
	if _, err := sqlitex.Migrate(ctx, db, fsys); err == nil {
		t.Fatal("Migrate after a mid-migration cancel: want an error")
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	assertNoOpenTx(t, conn)
	n, err := sqlitex.ResultInt(context.Background(), conn, `SELECT count(*) FROM sqlite_master WHERE name = 'half'`)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the canceled migration's table was kept")
	}
}

// Regression: a 0000_ migration was skipped silently, since a fresh
// database's user_version 0 reads as "version 0 applied".
func TestLoadMigrations_RejectsVersionZero(t *testing.T) {
	fsys := fstest.MapFS{"0000_init.sql": {Data: []byte(`CREATE TABLE a(x);`)}}
	_, err := sqlitex.LoadMigrations(fsys)
	if err == nil || !strings.Contains(err.Error(), "versions start at 1") {
		t.Fatalf("LoadMigrations(0000_init.sql) = %v, want a versions-start-at-1 error", err)
	}
}
