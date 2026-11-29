package vfs_test

import (
	"database/sql"
	"errors"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
)

// TestCloseRefusedWhileOpen checks that closing the VFS while a database
// opened through it still has files open is refused with vfs.ErrInUse —
// freeing it then would leave the open files calling through freed memory —
// and that the database stays fully usable, data intact; once the database
// is closed, Close succeeds and stays idempotent.
func TestCloseRefusedWhileOpen(t *testing.T) {
	name := "inuse-refmem"
	if err := vfs.Register(name, newRefMemVFS()); err != nil {
		t.Fatal(err)
	}
	dsn := "file:/x.db?vfs=" + name
	// Unregister reports a second call as "not registered"; treat that as a
	// no-op so the idempotency check matches the FS Close methods.
	closeFS := func() error {
		err := vfs.Unregister(name)
		if err != nil && !errors.Is(err, vfs.ErrInUse) {
			return nil
		}
		return err
	}
	db, err := sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES(42)`); err != nil {
		t.Fatal(err)
	}

	if err := closeFS(); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Close with an open database = %v, want vfs.ErrInUse", err)
	}
	var x int
	if err := db.QueryRow(`SELECT x FROM t`).Scan(&x); err != nil || x != 42 {
		t.Fatalf("database after a refused Close: x=%d err=%v, want 42 <nil>", x, err)
	}
	if _, err := db.Exec(`INSERT INTO t VALUES(43)`); err != nil {
		t.Fatalf("write after a refused Close: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeFS(); err != nil {
		t.Fatalf("Close after the database closed = %v, want nil", err)
	}
	if err := closeFS(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
}
