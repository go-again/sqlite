package sqlite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

// Regression: a failed Backup.Step reported the source connection's stale
// error message ("attempt to write a readonly database: not an error (8)").
// SQLite sets no message for a backup step, so the code's text is reported.
func TestBackup_StepErrorHasNoStaleMessage(t *testing.T) {
	ctx := t.Context()
	_, srcSC, src := withSQLite3Conn(t, ":memory:")
	if _, err := srcSC.ExecContext(ctx, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ro.db")
	seed, err := sql.Open(DriverNameSQLite3, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE TABLE seed(x)`); err != nil {
		t.Fatal(err)
	}
	seed.Close()
	_, _, dst := withSQLite3Conn(t, "file:"+path+"?mode=ro")
	bk, err := dst.Backup("main", src, "main")
	if err != nil {
		t.Fatal(err)
	}
	_, stepErr := bk.Step(-1)
	finishErr := bk.Finish()
	for name, err := range map[string]error{"Step": stepErr, "Finish": finishErr} {
		if err == nil {
			t.Fatalf("%s after a step into a read-only destination: want an error", name)
		}
		if strings.Contains(err.Error(), "not an error") {
			t.Fatalf("%s error carries a stale message: %v", name, err)
		}
		var se *Error
		if !errors.As(err, &se) || se.Code()&0xff != sqlite3.SQLITE_READONLY {
			t.Fatalf("%s error = %v, want SQLITE_READONLY", name, err)
		}
	}
}

// Regression: the WAL hook doc said a hook error "makes the commit report an
// error" without saying the commit stands. Pin the documented behavior: the
// statement fails, yet the row is committed.
func TestWALHook_ErrorAfterDurableCommit(t *testing.T) {
	ctx, sc, c := walDB(t)
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	c.RegisterWALHook(func(string, int) error { return errors.New("replica unreachable") })
	defer c.RegisterWALHook(nil)
	if _, err := sc.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err == nil {
		t.Fatal("want the statement to report the hook's error")
	}
	c.RegisterWALHook(nil)
	var n int
	if err := sc.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rows = %d; the commit the hook saw must stand", n)
	}
}

// Regression: callbackTable reused a dropped id at once, so a drop that came
// late or twice deleted the entry of an unrelated registration that had been
// handed the same id, and lookups returned another caller's value.
func TestCallbackTable_StaleDropKeepsLiveEntry(t *testing.T) {
	tbl := newCallbackTable[string]()
	a := tbl.register("a")
	tbl.drop(a)
	b := tbl.register("b")
	if b == a {
		t.Fatalf("id %d was reused right after its drop", a)
	}
	tbl.drop(a) // a stale second drop of a
	if v, ok := tbl.lookup(b); !ok || v != "b" {
		t.Fatalf("lookup(b) = %q, %v after a stale drop of another id", v, ok)
	}
	// After a wrap the counter skips 0 and ids still live.
	tbl.last = ^uintptr(0) - 1
	x := tbl.register("x") // max
	tbl.last = b - 1
	y := tbl.register("y")
	if y == b || y == 0 || y == x {
		t.Fatalf("register handed out a live or zero id: %d", y)
	}
	tbl.last = ^uintptr(0) // the next increment wraps to 0
	if z := tbl.register("z"); z == 0 || z == b || z == x || z == y {
		t.Fatalf("register after a wrap handed out a live or zero id: %d", z)
	}
}

// Regression: SetDBConfig / QueryDBConfig passed an (int, int*) tail for any
// op, so a pointer-taking op such as MAINDBNAME made SQLite read onoff as a
// char* and crash. Non-boolean ops are refused.
func TestDBConfig_RejectsNonBooleanOps(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	for _, op := range []DBConfigOp{sqlite3.SQLITE_DBCONFIG_MAINDBNAME, sqlite3.SQLITE_DBCONFIG_LOOKASIDE, 99999} {
		if _, err := c.SetDBConfig(op, true); err == nil {
			t.Errorf("SetDBConfig(%d): want an error", op)
		}
		if _, err := c.QueryDBConfig(op); err == nil {
			t.Errorf("QueryDBConfig(%d): want an error", op)
		}
	}
	// A boolean op without an exported constant still works.
	if _, err := c.QueryDBConfig(sqlite3.SQLITE_DBCONFIG_ENABLE_QPSG); err != nil {
		t.Fatalf("QueryDBConfig(ENABLE_QPSG): %v", err)
	}
}

// Regression: FileControlPersistWAL, FileControlDataVersion and
// FileControlReserveBytes passed "" through, and SQLite has no schema named
// "", so they failed where the other file-control helpers default to "main".
func TestFileControl_EmptySchemaIsMain(t *testing.T) {
	_, _, c := withSQLite3Conn(t, filepath.Join(t.TempDir(), "fc.db"))
	if _, err := c.FileControlPersistWAL("", -1); err != nil {
		t.Errorf("FileControlPersistWAL(\"\"): %v", err)
	}
	if _, err := c.FileControlDataVersion(""); err != nil {
		t.Errorf("FileControlDataVersion(\"\"): %v", err)
	}
	if _, err := c.FileControlReserveBytes("", -1); err != nil {
		t.Errorf("FileControlReserveBytes(\"\"): %v", err)
	}
}
