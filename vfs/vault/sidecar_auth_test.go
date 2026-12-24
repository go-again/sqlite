package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
)

// openAuthWAL opens path in WAL mode with no automatic checkpoint, so every
// commit stays in the -wal.
func openAuthWAL(t *testing.T, path string, opts Options) *sqlite.DB {
	t.Helper()
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL, Extra: map[string]string{"wal_autocheckpoint": "0"},
	}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// snapshotFiles copies the container at path and its sidecars to a fresh path,
// as a crash at this moment would leave them, and returns that path.
func snapshotFiles(t *testing.T, path string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), filepath.Base(path))
	copyDBFiles(t, path, dst)
	return dst
}

func rowsIn(path string, opts Options) (int, error) {
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		return 0, err
	}
	var ok string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		return n, errors.Join(err, errors.New("integrity_check: "+ok))
	}
	return n, nil
}

// withFile returns a copy of the files at base with suffix's file replaced by
// the one at from (or removed, when from is "").
func withFile(t *testing.T, base, suffix, from string) string {
	t.Helper()
	dst := snapshotFiles(t, base)
	if from == "" {
		if err := os.Remove(dst + suffix); err != nil {
			t.Fatal(err)
		}
		return dst
	}
	b, err := os.ReadFile(from + suffix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst+suffix, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

// TestSealedWAL: in an authenticated container the -wal is sealed into the
// superblock at each commit. A crash keeps every commit; a -wal put back from
// earlier, cut short, removed or changed fails the open with ErrTampered; bytes
// appended past the seal are never shown to SQLite. Without the seal, the open
// served whatever -wal was there.
func TestSealedWAL(t *testing.T) {
	writerCreate, writerRead := writerOptions(t)
	key := randKey(t)
	for _, mode := range []struct {
		name         string
		create, read Options
	}{
		{"authenticated", Options{Key: key, Authenticate: true}, Options{Key: key}},
		{"writer-signed", writerCreate, writerRead},
	} {
		t.Run(mode.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "w.dbz")
			db := openAuthWAL(t, path, mode.create)
			defer db.Close()
			mustExec(t, db, `CREATE TABLE t(v)`)
			mustExec(t, db, `INSERT INTO t VALUES ('one')`)
			early := snapshotFiles(t, path)
			mustExec(t, db, `INSERT INTO t VALUES ('two')`)
			mustExec(t, db, `INSERT INTO t VALUES ('three')`)
			late := snapshotFiles(t, path)

			if n, err := rowsIn(snapshotFiles(t, late), mode.read); err != nil || n != 3 {
				t.Fatalf("crash copy: %d rows, %v; want 3", n, err)
			}
			if n, err := rowsIn(snapshotFiles(t, early), mode.read); err != nil || n != 1 {
				t.Fatalf("earlier crash copy: %d rows, %v; want 1", n, err)
			}

			tampered := map[string]string{
				"the -wal put back from earlier": withFile(t, late, "-wal", early),
				"the -wal removed":               withFile(t, late, "-wal", ""),
			}
			cut := snapshotFiles(t, late)
			fi, err := os.Stat(cut + "-wal")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(cut+"-wal", fi.Size()/2); err != nil {
				t.Fatal(err)
			}
			tampered["the -wal cut short"] = cut
			changed := snapshotFiles(t, late)
			flipByte(t, changed+"-wal", 100)
			tampered["a byte of the -wal changed"] = changed
			for what, p := range tampered {
				if _, err := rowsIn(p, mode.read); !errors.Is(err, ErrTampered) {
					t.Errorf("%s: %v, want ErrTampered", what, err)
				}
			}

			// The early container with the late -wal: what is past its seal is not
			// shown.
			if n, err := rowsIn(withFile(t, early, "-wal", late), mode.read); err != nil || n != 1 {
				t.Errorf("a -wal longer than its seal: %d rows, %v; want 1", n, err)
			}
		})
	}
}

// TestUnsealedWALIgnored: a -wal next to a container that seals none — one
// dropped there, or a database's own after a clean close put back — is not
// read: the open sees the committed rows only.
func TestUnsealedWALIgnored(t *testing.T) {
	key := randKey(t)
	opts := Options{Key: key, Authenticate: true}
	path := filepath.Join(t.TempDir(), "u.dbz")
	db := openAuthWAL(t, path, opts)
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	closed := snapshotFiles(t, path)
	db = openAuthWAL(t, path, opts)
	mustExec(t, db, `INSERT INTO t VALUES (2)`)
	live := snapshotFiles(t, path)
	_ = db.Close()
	if exists(closed + "-wal") {
		t.Fatal("the clean close left a -wal")
	}
	if n, err := rowsIn(withFile(t, live, "", closed), opts); err != nil || n != 1 {
		t.Fatalf("a closed container beside a live -wal: %d rows, %v; want 1", n, err)
	}
}

// TestJournalNotPlayedAcrossSessions: in an authenticated container a rollback
// journal left by an earlier session is never played back (the container holds
// every transaction whole), so one put next to a later state of the database
// can't take it back: the open reports the journal absent, and the next
// transaction starts it afresh. Without that, the journal's old pages were
// written over the later state.
func TestJournalNotPlayedAcrossSessions(t *testing.T) {
	key := randKey(t)
	opts := Options{Key: key, Authenticate: true}
	path := filepath.Join(t.TempDir(), "j.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalPersist,
	}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (1), (2)`)
	// A journal with the real records of a later transaction, hot: the header of
	// a persisted journal is zeroed at commit, so take it mid-transaction.
	mustExec(t, db, `PRAGMA cache_size = 1`)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN; DELETE FROM t; WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 40) INSERT INTO t SELECT randomblob(70000) FROM n`); err != nil {
		t.Fatal(err)
	}
	mid := snapshotFiles(t, path)
	if _, err := conn.ExecContext(context.Background(), `COMMIT`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	_ = db.Close()
	if fi, err := os.Stat(mid + "-journal"); err != nil || fi.Size() == 0 {
		t.Fatalf("no journal mid-transaction (%v); the test needs one", err)
	}
	later := withFile(t, path, "-journal", mid)
	if n, err := rowsIn(later, opts); err != nil || n != 40 {
		t.Fatalf("with a journal of an earlier session: %d rows, %v; want 40", n, err)
	}
	// The next transaction starts its journal afresh.
	db, err = Open(context.Background(), sqlite.Config{Path: later, Pragmas: sqlite.Pragmas{JournalMode: sqlite.JournalPersist}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO t VALUES (3)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := rowsIn(later, opts); err != nil || n != 41 {
		t.Fatalf("after a transaction: %d rows, %v; want 41", n, err)
	}
}

// TestSidecarChangedInSession: a -wal changed on disk while the session runs
// fails the read with ErrTampered.
func TestSidecarChangedInSession(t *testing.T) {
	key := randKey(t)
	path := filepath.Join(t.TempDir(), "s.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 2, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL, Extra: map[string]string{"wal_autocheckpoint": "0"},
	}}, Options{Key: key, Authenticate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (randomblob(1000))`)
	flipByte(t, path+"-wal", 2000)
	// A fresh connection reads the page from the -wal.
	c1, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	var n int
	err1 := c1.QueryRowContext(context.Background(), `SELECT count(*) FROM t`).Scan(&n)
	err2 := c2.QueryRowContext(context.Background(), `SELECT count(*) FROM t`).Scan(&n)
	if !errors.Is(err1, ErrTampered) && !errors.Is(err2, ErrTampered) {
		t.Fatalf("reads after the -wal changed: %v, %v; want ErrTampered", err1, err2)
	}
}

// TestReadOnlyRecipientWritesNoSidecar: a read-only recipient of a writer-signed
// container can't write its journal or -wal. In WAL mode the main file is not
// written until a checkpoint, so the -wal used to take a recipient's commit,
// unsigned, which a writer's checkpoint then signed into the container. Now the
// write fails, and the database keeps only the writer's rows.
func TestReadOnlyRecipientWritesNoSidecar(t *testing.T) {
	create, read := writerOptions(t)
	for _, jm := range []sqlite.JournalMode{sqlite.JournalDelete, sqlite.JournalWAL} {
		t.Run(string(jm), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "r.dbz")
			db, err := Open(context.Background(), sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{JournalMode: jm}}, create)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `CREATE TABLE t(v)`)
			mustExec(t, db, `INSERT INTO t VALUES (1)`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1}, read)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO t VALUES (2)`); !errors.Is(err, ErrReadOnlyRecipient) {
				t.Errorf("a read-only recipient's write: %v, want ErrReadOnlyRecipient", err)
			}
			_ = db.Close()
			for _, suffix := range []string{"-wal", "-journal"} {
				if fi, err := os.Stat(path + suffix); err == nil && fi.Size() > 0 {
					t.Errorf("the recipient left a %s of %d bytes", suffix, fi.Size())
				}
			}
			if n, err := rowsIn(path, read); err != nil || n != 1 {
				t.Errorf("after the recipient's write: %d rows, %v; want 1", n, err)
			}
		})
	}
}

// tearSuperblock is a backing whose next superblock write, once armed, is torn:
// half of it reaches the disk, and the write fails, as a crash in the middle of
// it would leave things.
type tearSuperblock struct {
	backing
	blockSize int64
	armed     atomic.Bool
}

func (b *tearSuperblock) WriteAt(p []byte, off int64) (int, error) {
	if (off == 0 || off == b.blockSize) && len(p) == superblockSize && b.armed.CompareAndSwap(true, false) {
		_, _ = b.backing.WriteAt(p[:len(p)/2], off)
		return 0, errors.New("torn superblock write")
	}
	return b.backing.WriteAt(p, off)
}

// TestTornSealAtWALRestart: a crash while the WAL restart unseals the -wal (the
// commit that must be durable before the restart overwrites it) falls back to
// the seal before, which the -wal on disk still matches.
func TestTornSealAtWALRestart(t *testing.T) {
	key := randKey(t)
	opts := Options{Key: key, Authenticate: true}
	path := filepath.Join(t.TempDir(), "r.dbz")
	db := openAuthWAL(t, path, opts)
	defer db.Close()
	mustExec(t, db, `CREATE TABLE t(v)`)
	for range 3 {
		mustExec(t, db, `INSERT INTO t VALUES (1)`)
	}
	mustExec(t, db, `PRAGMA wal_checkpoint(PASSIVE)`)
	c := liveContainer(t, path)
	tb := &tearSuperblock{backing: c.back, blockSize: int64(c.blockSize)}
	c.mu.Lock()
	c.back = tb
	c.mu.Unlock()
	tb.armed.Store(true)
	if _, err := db.Exec(`INSERT INTO t VALUES (2)`); err == nil { // restarts the WAL
		t.Fatal("the insert whose unsealing commit was torn succeeded")
	}
	crashed := snapshotFiles(t, path)
	if n, err := rowsIn(crashed, opts); err != nil || n != 3 {
		t.Fatalf("after a torn unsealing commit: %d rows, %v; want 3", n, err)
	}
}

// TestAuthenticatedAttachTransaction: a transaction across two authenticated
// databases commits in both, through the super-journal SQLite writes for it,
// which is tagged in session like any sidecar but not encrypted.
func TestAuthenticatedAttachTransaction(t *testing.T) {
	key := randKey(t)
	opts := Options{Key: key, Authenticate: true}
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.dbz"), filepath.Join(dir, "b.dbz")
	for _, p := range []string{a, b} {
		db, err := Open(context.Background(), sqlite.Config{Path: p}, opts)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `CREATE TABLE t(v)`)
		_ = db.Close()
	}
	db, err := Open(context.Background(), sqlite.Config{Path: a, MaxOpenConns: 1}, opts)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `ATTACH '`+b+`' AS b`)
	for range 3 {
		mustExec(t, db, `BEGIN; INSERT INTO main.t VALUES (1); INSERT INTO b.t VALUES (2); COMMIT`)
	}
	// Each super-journal has a name of its own; its state goes with the file.
	containers.mu.Lock()
	ca := containers.m[a]
	containers.mu.Unlock()
	ca.sideMu.Lock()
	for name := range ca.sides {
		if strings.Contains(name, "-mj") {
			t.Errorf("the state of %s outlives it", filepath.Base(name))
		}
	}
	ca.sideMu.Unlock()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{a, b} {
		if n, err := rowsIn(p, Options{Key: key}); err != nil || n != 3 {
			t.Errorf("%s: %d rows, %v; want 3", filepath.Base(p), n, err)
		}
	}
	if left, _ := filepath.Glob(a + "-mj*"); len(left) != 0 {
		t.Errorf("super-journal left behind: %v", left)
	}
}

// TestJournalChangedInSession: a rollback journal changed on disk during its
// transaction fails the rollback that reads it with ErrTampered, and a temp file
// changed under its handle fails the read.
func TestJournalChangedInSession(t *testing.T) {
	key := randKey(t)
	opts := Options{Key: key, Authenticate: true}
	path := filepath.Join(t.TempDir(), "j.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 4) INSERT INTO t SELECT randomblob(70000) FROM n`)
	mustExec(t, db, `PRAGMA cache_size = 1`)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `BEGIN; DELETE FROM t; WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 40) INSERT INTO t SELECT randomblob(70000) FROM n`); err != nil {
		t.Fatal(err)
	}
	flipByte(t, path+"-journal", defaultBlockSize+600) // in the first record, past the header sector
	// SQLite does not report a failed rollback from ROLLBACK itself; the pager
	// keeps the error, and the next statement returns it.
	_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
	var n int
	if err := conn.QueryRowContext(context.Background(), `SELECT count(*) FROM t`).Scan(&n); !errors.Is(err, ErrTampered) {
		t.Errorf("rollback through a changed journal: %v, want ErrTampered", err)
	}

	v, err := NewVFS(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	m, _, err := v.Open(filepath.Join(t.TempDir(), "m.dbz"), vfs.OpenMainDB|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	f, _, err := v.Open("", vfs.OpenTempJournal|vfs.OpenReadWrite|vfs.OpenCreate|vfs.OpenDeleteOnClose)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p := f.(*passFile)
	if p.side == nil {
		t.Fatal("a temp file of an authenticated database is not tagged")
	}
	if _, err := f.WriteAt(make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.f.WriteAt([]byte{1}, 700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadAt(make([]byte, 100), 600); !errors.Is(err, ErrTampered) {
		t.Errorf("read of a changed temp file: %v, want ErrTampered", err)
	}
}

// TestSidecarStateFound: a sidecar gets its database's state whichever way SQLite
// opens it, and a temp file is tagged once any database the VFS opened is
// authenticated, whatever it opened after.
func TestSidecarStateFound(t *testing.T) {
	key := randKey(t)
	dir := t.TempDir()
	authPath, plainPath := filepath.Join(dir, "a.dbz"), filepath.Join(dir, "p.dbz")
	for p, opts := range map[string]Options{authPath: {Key: key, Authenticate: true}, plainPath: {Key: key}} {
		db, err := Open(context.Background(), sqlite.Config{Path: p}, opts)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `CREATE TABLE t(v)`)
		_ = db.Close()
	}
	v, err := NewVFS(Options{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	main := vfs.OpenMainDB | vfs.OpenReadWrite
	for _, p := range []string{authPath, plainPath} {
		f, _, err := v.Open(p, main)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
	}
	// SQLite reopens a journal with the super-journal flag to read its pointer.
	if err := os.WriteFile(authPath+"-journal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, _, err := v.Open(authPath+"-journal", openSuperJournal|vfs.OpenReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if f.(*passFile).side == nil {
		t.Error("a journal reopened with the super-journal flag is not checked")
	}
	_ = f.Close()
	f, _, err = v.Open("", vfs.OpenSubJournal|vfs.OpenReadWrite|vfs.OpenCreate|vfs.OpenDeleteOnClose)
	if err != nil {
		t.Fatal(err)
	}
	if f.(*passFile).side == nil {
		t.Error("a statement journal is not tagged after an unauthenticated database opened")
	}
	_ = f.Close()
}
