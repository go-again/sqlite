package vfs_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	sqlite "gosqlite.org"
	"gosqlite.org/internal/cabi"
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
	{"vfs.New", func(t *testing.T) (string, func() error) {
		name, fs, err := vfs.New(fstest.MapFS{})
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
	// reenter, if set, runs in the blocked Open after it is released — as a
	// VFS's Open calling back into this package might.
	reenter func()
}

func (b *blockingVFS) Open(name string, flags vfs.OpenFlags) (vfs.File, vfs.OpenFlags, error) {
	if flags&vfs.OpenMainDB != 0 {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
			if b.reenter != nil {
				b.reenter()
			}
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
	db, err := sqlite.Open(context.Background(), sqlite.Config{Path: "/x.db", VFS: name, VFSCloser: fs})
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

// TestStackOverVFSNewRefused checks that the FS from vfs.New also refuses to
// close while another VFS wraps it.
func TestStackOverVFSNewRefused(t *testing.T) {
	lowerName, lower, err := vfs.New(fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lower.Close() })
	_, upper, err := cksm.New(cksm.Options{WrapVFS: lowerName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upper.Close() })
	if err := lower.Close(); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("vfs.New FS Close under a wrapper = %v, want vfs.ErrInUse", err)
	}
	if err := upper.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lower.Close(); err != nil {
		t.Fatalf("Close after the wrapper closed = %v, want nil", err)
	}
}

// TestCountedUnderActualVFSName checks that a connection counts as a user of
// the VFS SQLite actually opened, not of the DSN text as Go decodes it: in a
// file: URI SQLite keeps a literal '+', which url.ParseQuery turns into a
// space.
func TestCountedUnderActualVFSName(t *testing.T) {
	name := "probe+plus"
	if err := vfs.Register(name, newRefMemVFS()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vfs.Unregister(name) })
	db, err := sql.Open(sqlite.DriverName, "file::memory:?vfs="+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := vfs.Unregister(name); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Unregister with a connection open = %v, want vfs.ErrInUse", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := vfs.Unregister(name); err != nil {
		t.Fatal(err)
	}
}

// TestDefaultVFSCounted checks that a VFS registered as the process default
// counts the connections that open on it without naming it, and the VFSes
// that wrap the default.
func TestDefaultVFSCounted(t *testing.T) {
	tls := libc.NewTLS()
	defer tls.Close()
	prevDefault := sqlite3.Xsqlite3_vfs_find(tls, 0)
	name := "default-" + t.Name()
	if err := vfs.Register(name, newRefMemVFS(), vfs.WithMakeDefault()); err != nil {
		t.Fatal(err)
	}
	defer sqlite3.Xsqlite3_vfs_register(tls, prevDefault, 1) // restore the process default
	t.Cleanup(func() { _ = vfs.Unregister(name) })

	db, err := sql.Open(sqlite.DriverName, "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := vfs.Unregister(name); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Unregister of the default VFS with a connection on it = %v, want vfs.ErrInUse", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	_, upper, err := cksm.New(cksm.Options{}) // wraps the default: name
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upper.Close() })
	if err := vfs.Unregister(name); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Unregister of the default VFS under a wrapper = %v, want vfs.ErrInUse", err)
	}
	if err := upper.Close(); err != nil {
		t.Fatal(err)
	}
	if err := vfs.Unregister(name); err != nil {
		t.Fatal(err)
	}
}

// TestClosedVFSUnseenUserFailsCleanly: a temp database ATTACHed through a VFS
// opens no file until it spills, so nothing tells Close it is in use. After
// Close the attachment must fail with an error when it reaches the VFS — not
// read freed memory.
func TestClosedVFSUnseenUserFailsCleanly(t *testing.T) {
	for _, tc := range closeTargets {
		if tc.kind == "vfs.New" { // read-only: no temp files
			continue
		}
		t.Run(tc.kind, func(t *testing.T) {
			name, closeFS := tc.make(t)
			db, err := sql.Open(sqlite.DriverName, ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`ATTACH 'file:?vfs=` + name + `' AS t; PRAGMA t.cache_size = 2; CREATE TABLE t.x(v)`); err != nil {
				t.Fatal(err)
			}
			if err := closeFS(); err != nil {
				t.Fatalf("Close = %v (the temp attachment is not visible to it; want nil)", err)
			}
			// Enough rows to spill the temp database to a file through the
			// closed VFS, whose callbacks no longer find their state. Had its
			// memory been freed, this could crash, hang or succeed; bounded
			// so a hang fails the test rather than the package timeout.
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
		})
	}
}

// TestUnregisterDoesNotBlockPackage checks that Unregister, while waiting for
// an xOpen in progress, does not hold the lock Find and Register take: an
// Open that calls them must not deadlock.
func TestUnregisterDoesNotBlockPackage(t *testing.T) {
	name := "reenter-" + t.Name()
	b := &blockingVFS{VFS: newRefMemVFS(), entered: make(chan struct{}), release: make(chan struct{})}
	b.reenter = func() {
		vfs.Find(name)
		if err := vfs.Register(name+"-other", newRefMemVFS()); err == nil {
			_ = vfs.Unregister(name + "-other")
		}
	}
	if err := vfs.Register(name, b); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqlite.DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	attached := make(chan error, 1)
	go func() {
		_, err := db.Exec(`ATTACH 'file:/a.db?vfs=` + name + `' AS a`)
		attached <- err
	}()
	<-b.entered
	unregistered := make(chan error, 1)
	go func() { unregistered <- vfs.Unregister(name) }()
	time.Sleep(50 * time.Millisecond) // let Unregister start waiting
	close(b.release)
	select {
	case err := <-attached:
		if err != nil {
			t.Fatalf("ATTACH: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: the Open calling Find/Register never returned")
	}
	select {
	case err := <-unregistered:
		if !errors.Is(err, vfs.ErrInUse) {
			t.Fatalf("Unregister after the attach = %v, want vfs.ErrInUse", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Unregister never returned after the xOpen it waited for ended")
	}
	if _, err := db.Exec(`DETACH a`); err != nil {
		t.Fatal(err)
	}
	if err := vfs.Unregister(name); err != nil {
		t.Fatal(err)
	}
}

// blockingFS is an fs.FS whose first Open blocks until released.
type blockingFS struct {
	fstest.MapFS
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (b *blockingFS) Open(name string) (fs.File, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.MapFS.Open(name)
}

// TestVFSNewCloseWaitsForOpenInProgress: the FS from vfs.New, too, waits for
// an xOpen in progress — an ATTACH from a connection on another VFS, which
// nothing else counts — instead of closing underneath it.
func TestVFSNewCloseWaitsForOpenInProgress(t *testing.T) {
	src := seedDBBytes(t)
	bfs := &blockingFS{MapFS: fstest.MapFS{"seed.db": {Data: src}}, entered: make(chan struct{}), release: make(chan struct{})}
	name, rofs, err := vfs.New(bfs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rofs.Close() })
	db, err := sql.Open(sqlite.DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	attached := make(chan error, 1)
	go func() {
		_, err := db.Exec(`ATTACH 'file:seed.db?vfs=` + name + `&mode=ro' AS s`)
		attached <- err
	}()
	select {
	case <-bfs.entered:
	case err := <-attached:
		t.Fatalf("ATTACH finished (err %v) without opening through the fs.FS", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- rofs.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while an xOpen was in progress, want it to wait", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(bfs.release)
	if err := <-attached; err != nil {
		t.Fatalf("ATTACH: %v", err)
	}
	if err := <-closed; !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Close after the attach finished = %v, want vfs.ErrInUse", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM s.t`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("reading the attached database = %d, %v; want 3 rows", n, err)
	}
	if _, err := db.Exec(`DETACH s`); err != nil {
		t.Fatal(err)
	}
	if err := rofs.Close(); err != nil {
		t.Fatalf("Close after DETACH = %v, want nil", err)
	}
	if err := rofs.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
}

// seedDBBytes returns the bytes of a small database with a table t of 3 rows.
func seedDBBytes(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seed.db")
	db, err := sql.Open(sqlite.DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1), (2), (3)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestRegisterRejectsSQLiteName: a name SQLite already has — its own default
// VFS, or one another package registered — is refused, so two VFSes never
// share a name (and its count of users).
func TestRegisterRejectsSQLiteName(t *testing.T) {
	builtin := "unix"
	if runtime.GOOS == "windows" {
		builtin = "win32"
	}
	cksmName, ck, err := cksm.New(cksm.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ck.Close() })
	for _, name := range []string{builtin, cksmName} {
		if err := vfs.Register(name, newRefMemVFS()); err == nil {
			_ = vfs.Unregister(name)
			t.Fatalf("Register(%q) succeeded, want an error: SQLite already has that name", name)
		}
	}
}

// TestClosedVFSNotCounted: a connection that SQLite resolved to a VFS it did
// not name (the default) is counted only after the open, and only if the VFS
// is still registered then — so one that closed meanwhile is never left with
// a user it cannot shed.
func TestClosedVFSNotCounted(t *testing.T) {
	name := "closed-" + t.Name()
	if err := vfs.Register(name, newRefMemVFS()); err != nil {
		t.Fatal(err)
	}
	tls := libc.NewTLS()
	defer tls.Close()
	cname, err := libc.CString(name)
	if err != nil {
		t.Fatal(err)
	}
	p := sqlite3.Xsqlite3_vfs_find(tls, cname)
	libc.Xfree(tls, cname)
	if p == 0 {
		t.Fatal("registered VFS not found")
	}
	if q, got := cabi.AcquireRegisteredVFS(tls, p); q != p || got != name {
		t.Fatalf("AcquireRegisteredVFS of a registered VFS = %#x, %q", q, got)
	}
	if err := vfs.Unregister(name); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("Unregister while counted = %v, want vfs.ErrInUse", err)
	}
	cabi.ReleaseVFS(name)
	if err := vfs.Unregister(name); err != nil {
		t.Fatal(err)
	}
	if q, _ := cabi.AcquireRegisteredVFS(tls, p); q != 0 {
		t.Fatal("AcquireRegisteredVFS counted a closed VFS")
	}
	if n := cabi.VFSUsers(name); n != 0 {
		t.Fatalf("closed VFS has %d users, want 0", n)
	}
}

// TestDefaultVFSCloseRacingOpens closes a default VFS while connections keep
// opening on it without naming it. Every open either counts before the close
// (refusing it) or fails; none may land on the closed VFS and leave a user
// behind.
func TestDefaultVFSCloseRacingOpens(t *testing.T) {
	tls := libc.NewTLS()
	defer tls.Close()
	prevDefault := sqlite3.Xsqlite3_vfs_find(tls, 0)
	defer sqlite3.Xsqlite3_vfs_register(tls, prevDefault, 1)
	for iter := range 30 {
		name := fmt.Sprintf("racedef-%s-%d", t.Name(), iter)
		if err := vfs.Register(name, newRefMemVFS(), vfs.WithMakeDefault()); err != nil {
			t.Fatal(err)
		}
		var stop atomic.Bool
		var opened atomic.Int32
		var wg sync.WaitGroup
		var mu sync.Mutex
		var held []*sql.DB
		closeHeld := func() {
			mu.Lock()
			for _, d := range held {
				d.Close()
			}
			held = nil
			mu.Unlock()
		}
		for range 8 {
			wg.Go(func() {
				for !stop.Load() {
					db, _ := sql.Open(sqlite.DriverName, ":memory:")
					if db.Ping() != nil {
						db.Close()
						continue
					}
					opened.Add(1)
					mu.Lock()
					held = append(held, db)
					mu.Unlock()
				}
			})
		}
		for opened.Load() == 0 {
			runtime.Gosched()
		}
		// Opens keep racing the first few attempts; then they stop, so the
		// close can succeed once the last ones are released.
		for attempt := 0; ; attempt++ {
			if attempt == 8 {
				stop.Store(true)
			}
			err := vfs.Unregister(name)
			if err == nil {
				break
			}
			if !errors.Is(err, vfs.ErrInUse) {
				t.Fatal(err)
			}
			closeHeld()
		}
		stop.Store(true)
		wg.Wait()
		// Connections still held opened after the close: on the restored
		// default VFS, never on name.
		n := cabi.VFSUsers(name)
		closeHeld()
		if n != 0 {
			t.Fatalf("iteration %d: closed VFS %q left with %d users", iter, name, n)
		}
		sqlite3.Xsqlite3_vfs_register(tls, prevDefault, 1)
	}
}
