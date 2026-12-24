package vfs_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	sqlite3 "modernc.org/sqlite/lib"
)

// readFaultVFS is a refMemVFS whose reads pass through fault first: when it
// reports true, its result is the read's.
type readFaultVFS struct {
	*refMemVFS
	fault func(name string, base io.ReaderAt, p []byte, off int64) (int, error, bool)
}

func (v *readFaultVFS) Open(name string, flags vfs.OpenFlags) (vfs.File, vfs.OpenFlags, error) {
	f, granted, err := v.refMemVFS.Open(name, flags)
	if err != nil {
		return nil, granted, err
	}
	return &readFaultFile{refMemFile: f.(*refMemFile), v: v}, granted, nil
}

type readFaultFile struct {
	*refMemFile
	v *readFaultVFS
}

// ShmGroup makes the file WAL-capable, as walFile's does.
func (f *readFaultFile) ShmGroup() string { return shmKey(f.d) }

func (f *readFaultFile) ReadAt(p []byte, off int64) (int, error) {
	if f.v.fault != nil {
		if n, err, ok := f.v.fault(f.name, f.refMemFile, p, off); ok {
			return n, err
		}
	}
	return f.refMemFile.ReadAt(p, off)
}

// openOn registers impl and opens file on it over a single connection.
func openOn(t *testing.T, impl vfs.VFS, file string) *sql.DB {
	t.Helper()
	name := uniqueVFSName(strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_")))
	if err := vfs.Register(name, impl); err != nil {
		t.Fatalf("Register: %v", err)
	}
	db, err := sql.Open(sqlite.DriverName, "file:"+file+"?vfs="+name)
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
	return db
}

// seedPages fills app.db on impl with a table spanning many pages.
func seedPages(t *testing.T, impl *refMemVFS) {
	t.Helper()
	db := openOn(t, impl, "app.db")
	if _, err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
		INSERT INTO t SELECT i, zeroblob(1000) FROM n`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	db.Close()
}

func wantExtended(t *testing.T, err error, code int) {
	t.Helper()
	var se *sqlite.Error
	if !errors.As(err, &se) || se.ExtendedCode() != code {
		t.Fatalf("error = %v, want extended code %d", err, code)
	}
}

// TestUserVFS_ReadFailure: a ReadAt that fails in the middle of the file fails
// the statement with the read's own code. SQLite must not be handed zeros, which
// it would report as a malformed or foreign database.
func TestUserVFS_ReadFailure(t *testing.T) {
	broken := errors.New("backend unavailable")
	for _, tc := range []struct {
		name    string
		partial bool // deliver half the page along with the error
		err     error
		want    int
	}{
		{"plain error", false, broken, sqlite3.SQLITE_IOERR_READ},
		{"plain error after some bytes", true, broken, sqlite3.SQLITE_IOERR_READ},
		{"io.EOF from a lower layer", true, fmt.Errorf("fetch block: %w", io.EOF), sqlite3.SQLITE_IOERR_READ},
		{"io.ErrUnexpectedEOF", true, io.ErrUnexpectedEOF, sqlite3.SQLITE_IOERR_READ},
		{"VFSError", false, &vfs.VFSError{Code: sqlite3.SQLITE_IOERR_DATA, Err: broken}, sqlite3.SQLITE_IOERR_DATA},
		{"VFSError without a code", false, &vfs.VFSError{Err: broken}, sqlite3.SQLITE_IOERR_READ},
		{"VFSError wrapping io.EOF", false, &vfs.VFSError{Code: sqlite3.SQLITE_IOERR_DATA, Err: io.EOF}, sqlite3.SQLITE_IOERR_DATA},
	} {
		for _, at := range []struct {
			name string
			off  int64
		}{{"first page", 0}, {"later page", 10 * 4096}} {
			t.Run(tc.name+"/"+at.name, func(t *testing.T) {
				impl := newRefMemVFS()
				seedPages(t, impl)
				db := openOn(t, &readFaultVFS{impl, func(name string, base io.ReaderAt, p []byte, off int64) (int, error, bool) {
					if name != "app.db" || off != at.off {
						return 0, nil, false
					}
					n := 0
					if tc.partial {
						n, _ = base.ReadAt(p[:len(p)/2], off)
					}
					return n, tc.err, true
				}}, "app.db")
				var n int
				wantExtended(t, db.QueryRow(`SELECT count(*) FROM t WHERE length(v) = 1000`).Scan(&n), tc.want)
			})
		}
	}
}

// TestUserVFS_EndOfFile: the ways a File may report the end of the file all let
// SQLite create, grow, roll back and reopen a database.
func TestUserVFS_EndOfFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(n, want int) error // the error for a read that got n of want bytes
	}{
		{"io.EOF past the end", func(n, want int) error {
			if n < want {
				return io.EOF
			}
			return nil
		}},
		{"io.EOF with the last byte too", func(int, int) error { return io.EOF }},
		{"VFSError short read", func(n, want int) error {
			if n < want {
				return vfs.Errno(sqlite3.SQLITE_IOERR_SHORT_READ)
			}
			return nil
		}},
		{"short count alone", func(int, int) error { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			impl := newRefMemVFS()
			faulty := &readFaultVFS{impl, func(_ string, base io.ReaderAt, p []byte, off int64) (int, error, bool) {
				n, _ := base.ReadAt(p, off)
				size, _ := base.(*refMemFile).Size()
				if off+int64(len(p)) < size {
					return n, nil, true
				}
				return n, tc.end(n, len(p)), true
			}}
			db := openOn(t, faulty, "app.db")
			for _, q := range []string{
				`CREATE TABLE t(v)`,
				`INSERT INTO t VALUES (1),(2)`,
				`BEGIN; DELETE FROM t; ROLLBACK`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			db.Close()
			db = openOn(t, faulty, "app.db")
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
				t.Fatalf("count = %d, %v; want 2", n, err)
			}
		})
	}
}

// TestUserVFS_JournalReadFailure: a hot rollback journal that cannot be read
// fails the open transaction's recovery, and is still there to be rolled back
// once it can be. Taken for an empty journal, it would be dropped, leaving the
// half-written transaction in the database.
func TestUserVFS_JournalReadFailure(t *testing.T) {
	impl := newRefMemVFS()
	seedPages(t, impl)

	// Spill an uncommitted transaction into the database file, and copy the files
	// as a crash would leave them.
	db := openOn(t, impl, "app.db")
	if _, err := db.Exec(`PRAGMA cache_size = 5; PRAGMA cache_spill = 5; BEGIN; UPDATE t SET v = randomblob(1000)`); err != nil {
		t.Fatal(err)
	}
	crashed := newRefMemVFS()
	impl.mu.Lock()
	for name, d := range impl.files {
		d.mu.Lock()
		crashed.files[name] = &refMemData{data: bytes.Clone(d.data)}
		d.mu.Unlock()
	}
	impl.mu.Unlock()
	if _, err := db.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if d := crashed.files["app.db-journal"]; d == nil || len(d.data) == 0 {
		t.Fatal("the transaction left no journal to recover")
	}

	for _, tc := range []struct {
		name string
		from int64 // fail reads of the journal at or past this offset
	}{{"header", 0}, {"records", 512}} {
		t.Run(tc.name, func(t *testing.T) {
			files := newRefMemVFS()
			for name, d := range crashed.files {
				files.files[name] = &refMemData{data: bytes.Clone(d.data)}
			}
			failing := true
			db := openOn(t, &readFaultVFS{files, func(name string, _ io.ReaderAt, _ []byte, off int64) (int, error, bool) {
				if failing && name == "app.db-journal" && off >= tc.from {
					return 0, errors.New("backend unavailable"), true
				}
				return 0, nil, false
			}}, "app.db")
			const changed = `SELECT count(*) FROM t WHERE v <> zeroblob(1000)`
			var n int
			wantExtended(t, db.QueryRow(changed).Scan(&n), sqlite3.SQLITE_IOERR_READ)

			failing = false
			if err := db.QueryRow(changed).Scan(&n); err != nil || n != 0 {
				t.Fatalf("after the journal is readable again: %d changed rows, %v; want 0", n, err)
			}
			var ic string
			if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
				t.Fatalf("integrity_check = %q, %v", ic, err)
			}
		})
	}
}

// TestUserVFS_WALReadFailure: a -wal file that cannot be read fails the
// connection that has to recover it. Taken for an empty one, it would hide the
// transactions committed to it.
func TestUserVFS_WALReadFailure(t *testing.T) {
	impl := newRefMemVFS()
	db := openOn(t, &walVFS{impl}, "app.db")
	if _, err := db.Exec(`PRAGMA journal_mode = WAL; CREATE TABLE t(v); INSERT INTO t VALUES (1),(2)`); err != nil {
		t.Fatal(err)
	}
	// Copy the files while the connection is open: closing it would checkpoint.
	crashed := newRefMemVFS()
	impl.mu.Lock()
	for name, d := range impl.files {
		d.mu.Lock()
		crashed.files[name] = &refMemData{data: bytes.Clone(d.data)}
		d.mu.Unlock()
	}
	impl.mu.Unlock()
	if d := crashed.files["app.db-wal"]; d == nil || len(d.data) == 0 {
		t.Fatal("no -wal to recover")
	}

	failing := true
	db = openOn(t, &readFaultVFS{crashed, func(name string, _ io.ReaderAt, _ []byte, _ int64) (int, error, bool) {
		return 0, errors.New("backend unavailable"), failing && name == "app.db-wal"
	}}, "app.db")
	var n int
	wantExtended(t, db.QueryRow(`SELECT count(*) FROM t`).Scan(&n), sqlite3.SQLITE_IOERR_READ)
	failing = false
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("after the -wal is readable again: count = %d, %v; want 2", n, err)
	}
}

// TestVFS_NewEmptyFile: an empty file is a valid, empty database, though the
// fs.FS fails a read that starts past its end with fs.ErrInvalid.
func TestVFS_NewEmptyFile(t *testing.T) {
	name, reg, err := vfs.New(fstest.MapFS{"empty.db": {}})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	db, err := sql.Open(sqlite.DriverName, "file:empty.db?mode=ro&vfs="+name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("count = %d, %v; want 0", n, err)
	}
}

// seekFS hides everything but Read and Seek from the files of an fs.FS. A read
// that reaches breakAt, if set, fails there with io.ErrUnexpectedEOF.
type seekFS struct {
	fs.FS
	breakAt int64
}

type seekFile struct {
	fs.File
	breakAt int64
}

func (s seekFS) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return seekFile{f, s.breakAt}, nil
}

func (f seekFile) Seek(off int64, whence int) (int64, error) {
	return f.File.(io.Seeker).Seek(off, whence)
}

func (f seekFile) Read(p []byte) (int, error) {
	if f.breakAt == 0 {
		return f.File.Read(p)
	}
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if pos >= f.breakAt {
		return 0, io.ErrUnexpectedEOF
	}
	return f.File.Read(p[:min(int64(len(p)), f.breakAt-pos)])
}

// TestVFS_NewSeekOnlyFiles: New reads files that can only Read and Seek, telling
// a file that ends early from a read that breaks off early.
func TestVFS_NewSeekOnlyFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seed.db")
	src, err := sql.Open(sqlite.DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec(`CREATE TABLE t(v); INSERT INTO t VALUES (1),(2)`); err != nil {
		t.Fatal(err)
	}
	src.Close()
	seed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	count := func(t *testing.T, data []byte, breakAt int64) (n int, err error) {
		t.Helper()
		name, reg, err := vfs.New(seekFS{fstest.MapFS{"seed.db": {Data: data}}, breakAt})
		if err != nil {
			t.Fatal(err)
		}
		defer reg.Close()
		db, err := sql.Open(sqlite.DriverName, "file:seed.db?mode=ro&vfs="+name)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		err = db.QueryRow(`SELECT count(*) FROM t`).Scan(&n)
		return n, err
	}

	if n, err := count(t, seed, 0); err != nil || n != 2 {
		t.Errorf("whole file: count = %d, %v; want 2", n, err)
	}
	_, err = count(t, []byte("fifty bytes that are not the start of a database.."), 0)
	wantExtended(t, err, sqlite3.SQLITE_NOTADB)
	_, err = count(t, seed, 200)
	wantExtended(t, err, sqlite3.SQLITE_IOERR_READ)
}
