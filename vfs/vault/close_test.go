package vault

import (
	"database/sql"
	"errors"
	"sync"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"path/filepath"
)

// TestCloseRefusedWhileOpen checks that closing the VFS while a database
// opened through it still has files open is refused with vfs.ErrInUse —
// freeing it then would leave the open files calling through freed memory —
// and that the database stays fully usable, data intact; once the database
// is closed, Close succeeds and stays idempotent.
func TestCloseRefusedWhileOpen(t *testing.T) {
	v, err := NewVFS(Options{})
	if err != nil {
		t.Fatal(err)
	}
	dsn, closeFS := filepath.Join(t.TempDir(), "x.db")+"?vfs="+v.Name(), v.Close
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
	// The final Close really unregistered the VFS.
	if _, ok := vfs.Find(v.Name()); ok {
		t.Fatalf("VFS %q still registered after Close succeeded", v.Name())
	}
}

// TestCloseConcurrent checks that concurrent Close calls are safe: exactly one
// unregisters, the rest are no-ops, and none reports an error.
func TestCloseConcurrent(t *testing.T) {
	v, err := NewVFS(Options{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- v.Close() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Close = %v, want nil", err)
		}
	}
	if _, ok := vfs.Find(v.Name()); ok {
		t.Fatalf("VFS %q still registered", v.Name())
	}
}
