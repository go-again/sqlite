package crypto_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/cksm"
	"gosqlite.org/vfs/crypto"
)

// TestStackedLowerCloseRefused checks both compositions — crypto over cksm and
// cksm over crypto: the lower VFS cannot close while the upper one wraps it,
// even with no file open, and closes once the upper one has.
func TestStackedLowerCloseRefused(t *testing.T) {
	key := make([]byte, 32)
	t.Run("crypto over cksm", func(t *testing.T) {
		lowerName, lower, err := cksm.New(cksm.Options{})
		if err != nil {
			t.Fatal(err)
		}
		upperName, upper, err := crypto.New(crypto.Options{Key: key, WrapVFS: lowerName})
		if err != nil {
			t.Fatal(err)
		}
		checkStack(t, upperName, lower.Close, upper.Close)
	})
	t.Run("cksm over crypto", func(t *testing.T) {
		lowerName, lower, err := crypto.New(crypto.Options{Key: key})
		if err != nil {
			t.Fatal(err)
		}
		upperName, upper, err := cksm.New(cksm.Options{WrapVFS: lowerName})
		if err != nil {
			t.Fatal(err)
		}
		checkStack(t, upperName, lower.Close, upper.Close)
	})
}

func checkStack(t *testing.T, upperName string, closeLower, closeUpper func() error) {
	t.Helper()
	if err := closeLower(); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("lower Close under a live upper = %v, want vfs.ErrInUse", err)
	}
	db, err := sql.Open(sqlite.DriverName, filepath.Join(t.TempDir(), "x.db")+"?vfs="+upperName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("upper after a refused lower Close: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeUpper(); err != nil {
		t.Fatal(err)
	}
	if err := closeLower(); err != nil {
		t.Fatalf("lower Close after the upper closed = %v, want nil", err)
	}
}

// TestDefaultVFSCounted checks that crypto over the default VFS (no WrapVFS)
// counts as a user of whichever VFS is the default — here a cksm VFS made the
// default — so that one cannot close underneath it.
func TestDefaultVFSCounted(t *testing.T) {
	tls := libc.NewTLS()
	defer tls.Close()
	prevDefault := sqlite3.Xsqlite3_vfs_find(tls, 0)
	defer sqlite3.Xsqlite3_vfs_register(tls, prevDefault, 1) // restore the process default

	lowerName, lower, err := cksm.New(cksm.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lower.Close() })
	cname, err := libc.CString(lowerName)
	if err != nil {
		t.Fatal(err)
	}
	p := sqlite3.Xsqlite3_vfs_find(tls, cname)
	libc.Xfree(tls, cname)
	if rc := sqlite3.Xsqlite3_vfs_register(tls, p, 1); rc != sqlite3.SQLITE_OK {
		t.Fatalf("making the cksm VFS the default: rc=%d", rc)
	}

	upperName, upper, err := crypto.New(crypto.Options{Key: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upper.Close() })
	sqlite3.Xsqlite3_vfs_register(tls, prevDefault, 1)
	checkStack(t, upperName, lower.Close, upper.Close)
}

// TestClosedVFSUnseenUserFailsCleanly: a temp database ATTACHed through the
// crypto VFS opens no file until it spills, so nothing tells Close it is in
// use. After Close the attachment must fail with an error when it reaches the
// VFS, not read freed memory.
func TestClosedVFSUnseenUserFailsCleanly(t *testing.T) {
	name, fs, err := crypto.New(crypto.Options{Key: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqlite.DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`ATTACH 'file:?vfs=` + name + `' AS t; PRAGMA t.cache_size = 2; CREATE TABLE t.x(v)`); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatalf("Close = %v (the temp attachment is not visible to it; want nil)", err)
	}
	spilled := make(chan error, 1)
	go func() {
		_, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000) INSERT INTO t.x SELECT randomblob(200) FROM n`)
		spilled <- err
	}()
	select {
	case err = <-spilled:
	case <-time.After(30 * time.Second):
		t.Fatal("spilling a temp database through a closed VFS hung")
	}
	var se *sqlite.Error
	if !errors.As(err, &se) {
		t.Fatalf("spilling a temp database through a closed VFS = %v, want a SQLite error", err)
	}
	_, _ = db.Exec(`DETACH t`)
}
