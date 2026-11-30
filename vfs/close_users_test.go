package vfs_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/cksm"
	"gosqlite.org/vfs/memdb"
	"gosqlite.org/vfs/mvcc"
)

// closeTarget is one VFS kind under test: a fresh registration, its name,
// and its Close.
type closeTarget struct {
	kind string
	make func(t *testing.T) (name string, closeFS func() error)
}

var closeTargets = []closeTarget{
	{"cksm", func(t *testing.T) (string, func() error) {
		name, fs, err := cksm.New(cksm.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return name, fs.Close
	}},
	{"memdb", func(t *testing.T) (string, func() error) {
		name, fs, err := memdb.New(memdb.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return name, fs.Close
	}},
	{"mvcc", func(t *testing.T) (string, func() error) {
		name, fs, err := mvcc.New(mvcc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return name, fs.Close
	}},
	{"register", func(t *testing.T) (string, func() error) {
		name := "users-" + t.Name()
		if err := vfs.Register(name, newRefMemVFS()); err != nil {
			t.Fatal(err)
		}
		return name, func() error { return vfs.Unregister(name) }
	}},
}

// assertVFSGone checks that name is no longer registered with SQLite.
func assertVFSGone(t *testing.T, name string) {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, "file::memory:?vfs="+name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err == nil {
		t.Fatalf("VFS %q still opens after a successful Close", name)
	}
}

// TestCloseRefusedWithFilelessConn checks that a connection whose database
// has no file of its own — an in-memory one — keeps its VFS from closing: the
// connection still reaches the VFS (temp files, clock, randomness), and
// freeing it would leave the connection calling through freed memory.
func TestCloseRefusedWithFilelessConn(t *testing.T) {
	for _, tc := range closeTargets {
		t.Run(tc.kind, func(t *testing.T) {
			name, closeFS := tc.make(t)
			db, err := sql.Open(sqlite.DriverName, "file::memory:?vfs="+name)
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
				t.Fatal(err)
			}
			if err := closeFS(); !errors.Is(err, vfs.ErrInUse) {
				t.Fatalf("Close with an in-memory connection open = %v, want vfs.ErrInUse", err)
			}
			// The refused Close changed nothing: ATTACH resolves names through
			// the VFS, and the data is intact.
			if _, err := db.Exec(`ATTACH ':memory:' AS aux; DETACH aux`); err != nil {
				t.Fatalf("ATTACH after a refused Close: %v", err)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("data after a refused Close: n=%d err=%v", n, err)
			}

			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if err := closeFS(); err != nil {
				t.Fatalf("Close after the connection closed = %v, want nil", err)
			}
			assertVFSGone(t, name)
		})
	}
}

// blockingVFS wraps a VFS so the first main-database Open blocks until
// released, holding an xOpen in progress.
type blockingVFS struct {
	vfs.VFS
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (b *blockingVFS) Open(name string, flags vfs.OpenFlags) (vfs.File, vfs.OpenFlags, error) {
	if flags&vfs.OpenMainDB != 0 {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
		})
	}
	return b.VFS.Open(name, flags)
}

// TestCloseWaitsForOpenInProgress checks that Close does not free a VFS while
// one of its xOpen calls is still running — here an ATTACH from a connection
// on another VFS, which nothing else counts — but waits for it, and then
// refuses because the attached file is open.
func TestCloseWaitsForOpenInProgress(t *testing.T) {
	lower := &blockingVFS{VFS: newRefMemVFS(), entered: make(chan struct{}), release: make(chan struct{})}
	lowerName := "blocking-" + t.Name()
	if err := vfs.Register(lowerName, lower); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := vfs.Unregister(lowerName); err != nil {
			t.Errorf("Unregister lower: %v", err)
		}
	}()
	name, fs, err := cksm.New(cksm.Options{WrapVFS: lowerName})
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open(sqlite.DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	sc, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	attached := make(chan error, 1)
	go func() {
		_, err := sc.ExecContext(context.Background(), `ATTACH 'file:/a.db?vfs=`+name+`' AS a`)
		attached <- err
	}()
	select {
	case <-lower.entered:
	case err := <-attached:
		t.Fatalf("ATTACH finished (err %v) without opening through the blocking VFS", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- fs.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while an xOpen was in progress, want it to wait", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(lower.release)
	if err := <-attached; err != nil {
		t.Fatalf("ATTACH: %v", err)
	}
	if err := <-closed; !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Close after the attach finished = %v, want vfs.ErrInUse", err)
	}
	if _, err := sc.ExecContext(context.Background(), `CREATE TABLE a.t(x); DETACH a`); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatalf("Close after DETACH = %v, want nil", err)
	}
}

// TestStackedLowerCloseRefused checks that a VFS another one wraps cannot
// close underneath it, even with no file open: the upper one forwards every
// open to it.
func TestStackedLowerCloseRefused(t *testing.T) {
	// The lower layer is a Go VFS: one package cannot wrap itself (its
	// per-file map is keyed by the file both layers share).
	lowerName := "lower-" + t.Name()
	if err := vfs.Register(lowerName, newRefMemVFS()); err != nil {
		t.Fatal(err)
	}
	lower := closerFunc(func() error { return vfs.Unregister(lowerName) })
	upperName, upper, err := cksm.New(cksm.Options{WrapVFS: lowerName})
	if err != nil {
		t.Fatal(err)
	}
	if err := lower.Close(); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("lower Close under a live upper = %v, want vfs.ErrInUse", err)
	}
	// The upper one still works.
	db, err := sql.Open(sqlite.DriverName, "file:/x.db?vfs="+upperName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := upper.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lower.Close(); err != nil {
		t.Fatalf("lower Close after the upper closed = %v, want nil", err)
	}

	// A failed New does not leave its wrapped VFS counted as in use.
	if err := vfs.Register(lowerName, newRefMemVFS()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cksm.New(cksm.Options{WrapVFS: lowerName + "-missing"}); err == nil {
		t.Fatal("New over a missing VFS succeeded")
	}
	if _, _, err := cksm.New(cksm.Options{WrapVFS: lowerName, PageSize: 3}); err == nil {
		t.Fatal("New with an invalid page size succeeded")
	}
	if err := lower.Close(); err != nil {
		t.Fatalf("lower Close after failed News over it = %v, want nil", err)
	}
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// TestDBCloseRetriesVFS checks that sqlite.DB.Close keeps a VFS it could not
// close — because a connection was still checked out of the pool — so a later
// Close releases it.
func TestDBCloseRetriesVFS(t *testing.T) {
	name, fs, err := memdb.New(memdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(sqlite.Config{Path: "/x.db", VFS: name, VFSCloser: fs})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Close with a connection checked out = %v, want vfs.ErrInUse", err)
	}
	if err := sc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	assertVFSGone(t, name)
}
