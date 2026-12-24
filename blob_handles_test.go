package sqlite

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

// growStackThen recurses depth frames, each with a sizable local array, before
// running fn — so fn starts near the top of a small goroutine stack and a call
// it makes is likely to grow (move) that stack.
//
//go:noinline
func growStackThen(depth int, fn func()) {
	var pad [256]byte
	pad[depth%len(pad)] = byte(depth)
	if depth <= 0 {
		fn()
		return
	}
	growStackThen(depth-1, fn)
	_ = pad[0]
}

// Regression: ReadAt and WriteAt passed the address of the caller's buffer to
// sqlite3_blob_read / _write as a uintptr. A buffer that lived on the caller's
// stack stayed there, and when the transpiled C grew the stack the old copy was
// freed under SQLite's memcpy: reads came back as zeros with a nil error, and
// writes copied bytes from freed memory.
func TestBlob_StackBufferSurvivesStackGrowth(t *testing.T) {
	_, sc, c, rowid := openBlobConn(t, 32)
	want := bytes.Repeat([]byte{0xA5}, 32)
	b, err := c.OpenBlob("main", "t", "b", rowid, true)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.WriteAt(want, 0); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var bad, writeBad int
	var wg sync.WaitGroup
	for i := range 2000 {
		wg.Go(func() {
			growStackThen(i%64, func() {
				mu.Lock()
				defer mu.Unlock()
				var buf [32]byte
				n, err := b.ReadAt(buf[:], 0)
				if (err != nil && err.Error() != "EOF") || n != 32 || !bytes.Equal(buf[:], want) {
					bad++
				}
				src := [32]byte{}
				copy(src[:], want)
				if _, err := b.WriteAt(src[:], 0); err != nil {
					writeBad++
				}
			})
		})
	}
	wg.Wait()
	if bad != 0 || writeBad != 0 {
		t.Fatalf("%d of 2000 stack-buffer reads returned wrong bytes, %d writes failed", bad, writeBad)
	}
	var got []byte
	if err := sc.QueryRowContext(t.Context(), "SELECT b FROM t WHERE id = ?", rowid).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("stored blob changed: %x", got)
	}
}

// openFileConn opens a file database pinned to one connection and returns the
// pool, the pinned *sql.Conn and the *Conn behind it.
func openFileConn(t *testing.T, path string) (*sql.DB, *sql.Conn, *Conn) {
	t.Helper()
	db, err := sql.Open(DriverNameSQLite3, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	sc, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Close the Conn before the DB (cleanups run last-first): db.Close does
	// not close a Conn still held, which keeps the file open, and Windows
	// then can't remove the test's temp directory.
	t.Cleanup(func() { sc.Close() })
	var c *Conn
	if err := sc.Raw(func(dc any) error { c = dc.(*Conn); return nil }); err != nil {
		t.Fatal(err)
	}
	return db, sc, c
}

// Regression: closing a connection with a Blob still open left the database a
// zombie (file and locks held), and the Blob's later Close called SQLite with
// the released TLS and panicked, so the zombie could never be finished. Close
// now closes the Blob, completing the close.
func TestConnClose_ReleasesOpenHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	db, sc, c := openFileConn(t, path)
	ctx := t.Context()
	for _, q := range []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, b BLOB)`,
		`INSERT INTO t VALUES (1, zeroblob(16))`,
	} {
		if _, err := sc.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	b, err := c.OpenBlob("main", "t", "b", 1, false)
	if err != nil {
		t.Fatal(err)
	}

	sc.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if err := b.Close(); err != nil {
		t.Fatalf("Blob.Close after conn close: %v", err)
	}
	var buf [4]byte
	if _, err := b.ReadAt(buf[:], 0); err == nil {
		t.Fatal("ReadAt after conn close: want error")
	}

	// The zombie is gone: another connection can take the write lock at once.
	db2, sc2, _ := openFileConn(t, path+"?_busy_timeout=0")
	defer db2.Close()
	if _, err := sc2.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatalf("BEGIN EXCLUSIVE after closing the first connection: %v", err)
	}
	if _, err := sc2.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
}

// Regression: a Session used or closed after its connection closed ran
// sqlite3session_* on the freed database handle with a nil TLS. It is now
// deleted when the connection closes, before the handle is freed.
func TestConnClose_ClosesOpenSessions(t *testing.T) {
	for _, withHook := range []bool{false, true} {
		db, sc, c := openFileConn(t, filepath.Join(t.TempDir(), "s.db"))
		ctx := t.Context()
		if _, err := sc.ExecContext(ctx, `CREATE TABLE t(id INTEGER PRIMARY KEY, v)`); err != nil {
			t.Fatal(err)
		}
		if withHook {
			c.RegisterPreUpdateHook(func(SQLitePreUpdateData) {})
		}
		sess, err := c.CreateSession("main")
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Attach("t"); err != nil {
			t.Fatal(err)
		}
		if _, err := sc.ExecContext(ctx, `INSERT INTO t VALUES (1, 'a')`); err != nil {
			t.Fatal(err)
		}
		sc.Close()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := sess.Attach("t"); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("Attach after conn close: %v, want ErrSessionClosed", err)
		}
		if _, err := sess.Changeset(); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("Changeset after conn close: %v, want ErrSessionClosed", err)
		}
		if !sess.IsEmpty() || sess.IsEnabled() {
			t.Fatal("closed session reports recorded changes or recording")
		}
		if err := sess.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A Snapshot does not depend on the connection that captured it: it opens on
// another connection, and closes, after that one closed.
func TestSnapshot_OutlivesItsConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.db")
	dbA, scA, a := openFileConn(t, path)
	ctx := t.Context()
	for _, q := range []string{`PRAGMA journal_mode=WAL`, `CREATE TABLE t(x)`, `INSERT INTO t VALUES (1)`} {
		if _, err := scA.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	dbB, scB, b := openFileConn(t, path)
	defer dbB.Close()
	if _, err := scA.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := scA.ExecContext(ctx, `SELECT count(*) FROM t`); err != nil {
		t.Fatal(err)
	}
	snap, err := a.GetSnapshot("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scA.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	if _, err := scB.ExecContext(ctx, `INSERT INTO t VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	scA.Close()
	if err := dbA.Close(); err != nil {
		t.Fatal(err)
	}
	if snap.Cmp(snap) != 0 {
		t.Fatal("Cmp of a snapshot with itself is not 0")
	}
	if _, err := scB.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if err := b.OpenSnapshot("main", snap); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := scB.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if _, err := scB.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("snapshot read %d rows, want the 1 it captured", n)
	}
	snap.Close()
}
