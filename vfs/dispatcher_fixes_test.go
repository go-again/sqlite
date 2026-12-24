package vfs_test

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
)

// TestShmGroupKeysAcrossVFSInstances pins the ShmGroup contract: a key is
// process-wide, so two VFS instances with storage of their own must return
// distinct keys for files of the same name, and then each gets a WAL index of
// its own. walVFS used to key by the bare file name, so the two instances
// shared one WAL index and the second failed with SQLITE_IOERR_SHORT_READ
// following the first's index into frames its -wal did not have.
func TestShmGroupKeysAcrossVFSInstances(t *testing.T) {
	open := func(t *testing.T) *sql.DB {
		name := uniqueVFSName("walinst")
		if err := vfs.Register(name, newWalVFS()); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open(sqlite.DriverName, "file:wal.db?vfs="+name)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() {
			db.Close()
			if err := vfs.Unregister(name); err != nil {
				t.Errorf("Unregister: %v", err)
			}
		})
		var jm string
		if err := db.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&jm); err != nil || jm != "wal" {
			t.Fatalf("journal_mode=%q err=%v, want wal", jm, err)
		}
		return db
	}
	a, b := open(t), open(t)
	if _, err := a.Exec(`CREATE TABLE a(x); INSERT INTO a VALUES (1), (2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Exec(`CREATE TABLE b(x); INSERT INTO b VALUES (3)`); err != nil {
		t.Fatalf("second instance: %v", err)
	}
	for range 20 {
		if _, err := a.Exec(`INSERT INTO a VALUES (4)`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Exec(`INSERT INTO b VALUES (5)`); err != nil {
			t.Fatalf("second instance: %v", err)
		}
	}
	for _, db := range []*sql.DB{a, b} {
		var ic string
		if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
			t.Fatalf("integrity_check = %q, %v", ic, err)
		}
	}
	var na, nb int
	if err := a.QueryRow(`SELECT count(*) FROM a`).Scan(&na); err != nil || na != 22 {
		t.Fatalf("a: n=%d err=%v, want 22", na, err)
	}
	if err := b.QueryRow(`SELECT count(*) FROM b`).Scan(&nb); err != nil || nb != 21 {
		t.Fatalf("b: n=%d err=%v, want 21", nb, err)
	}
}

// TestWrapKeepsShm pins that vfs.Wrap keeps a File's ShmFile capability, so a
// WAL-capable VFS stays WAL-capable when wrapped for metrics. It also pins
// that a ShmGroup key is shared across VFS registrations: the base and the
// wrapped VFS reach the same storage, and a connection through each sees the
// other's commits through one WAL index.
func TestWrapKeepsShm(t *testing.T) {
	base := newWalVFS()
	rec := &countRec{}
	plain, wrapped := uniqueVFSName("walbase"), uniqueVFSName("walwrapped")
	if err := vfs.Register(plain, base); err != nil {
		t.Fatal(err)
	}
	if err := vfs.Register(wrapped, vfs.Wrap(base, rec)); err != nil {
		t.Fatal(err)
	}
	dbw, err := sql.Open(sqlite.DriverName, "file:w.db?vfs="+wrapped)
	if err != nil {
		t.Fatal(err)
	}
	dbw.SetMaxOpenConns(1)
	dbp, err := sql.Open(sqlite.DriverName, "file:w.db?vfs="+plain)
	if err != nil {
		t.Fatal(err)
	}
	dbp.SetMaxOpenConns(1)
	t.Cleanup(func() {
		dbw.Close()
		dbp.Close()
		for _, n := range []string{wrapped, plain} {
			if err := vfs.Unregister(n); err != nil {
				t.Errorf("Unregister: %v", err)
			}
		}
	})

	var jm string
	if err := dbw.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&jm); err != nil || jm != "wal" {
		t.Fatalf("journal_mode through Wrap = %q, %v; want wal", jm, err)
	}
	if _, err := dbw.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := dbp.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("through the base VFS: n=%d err=%v, want 1", n, err)
	}
	if _, err := dbp.Exec(`INSERT INTO t VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	if err := dbw.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("through Wrap: n=%d err=%v, want 2", n, err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.writes == 0 {
		t.Error("the Recorder saw no writes")
	}
}

// TestOpenErrorClosesFile pins that a File an Open returns together with an
// error is closed: the dispatcher reports the error to SQLite and never sees
// the file again.
func TestOpenErrorClosesFile(t *testing.T) {
	v := &partialOpenVFS{refMemVFS: newRefMemVFS()}
	name := uniqueVFSName("partialopen")
	if err := vfs.Register(name, v); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := vfs.Unregister(name); err != nil {
			t.Errorf("Unregister: %v", err)
		}
	})
	db, err := sql.Open(sqlite.DriverName, "file:p.db?vfs="+name)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err == nil {
		t.Fatal("open succeeded, want the Open error")
	}
	db.Close()
	if got := v.closed.Load(); got != v.opened.Load() || got == 0 {
		t.Fatalf("closed %d of the %d files Open returned with an error", got, v.opened.Load())
	}
}

type partialOpenVFS struct {
	*refMemVFS
	opened, closed atomic.Int32
}

func (v *partialOpenVFS) Open(name string, flags vfs.OpenFlags) (vfs.File, vfs.OpenFlags, error) {
	f, granted, err := v.refMemVFS.Open(name, flags)
	if err != nil {
		return nil, granted, err
	}
	v.opened.Add(1)
	return &closeCounter{File: f, n: &v.closed}, granted, errors.New("partial open")
}

type closeCounter struct {
	vfs.File
	n *atomic.Int32
}

func (f *closeCounter) Close() error {
	f.n.Add(1)
	return f.File.Close()
}

// TestVFS_NewFromZip pins that vfs.New reads a database out of an
// archive/zip file system, whose files are neither io.ReaderAt nor
// io.Seeker, stored or compressed.
func TestVFS_NewFromZip(t *testing.T) {
	src := filepath.Join(t.TempDir(), "seed.db")
	db, err := sql.Open(sqlite.DriverName, src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES ('zipped')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	for _, method := range []uint16{zip.Store, zip.Deflate} {
		t.Run(fmt.Sprint(method), func(t *testing.T) {
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			w, err := zw.CreateHeader(&zip.FileHeader{Name: "seed.db", Method: method})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(raw); err != nil {
				t.Fatal(err)
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
			if err != nil {
				t.Fatal(err)
			}
			name, fs, err := vfs.New(zr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := fs.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			db, err := sql.Open(sqlite.DriverName, "file:seed.db?vfs="+name+"&mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var x string
			if err := db.QueryRow(`SELECT x FROM t`).Scan(&x); err != nil || x != "zipped" {
				t.Fatalf("x=%q err=%v, want zipped", x, err)
			}
		})
	}
}
