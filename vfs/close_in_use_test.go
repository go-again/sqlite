package vfs_test

import (
	"database/sql"
	"errors"
	"fmt"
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
	// Unregister reports a call after it has succeeded as "not registered";
	// treat only that as a no-op, so the idempotency check matches the FS
	// Close methods without hiding a real failure.
	unregistered := false
	closeFS := func() error {
		if unregistered {
			if err := vfs.Unregister(name); err == nil || errors.Is(err, vfs.ErrInUse) {
				return fmt.Errorf("Unregister after it succeeded = %v, want not registered", err)
			}
			return nil
		}
		err := vfs.Unregister(name)
		unregistered = err == nil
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
