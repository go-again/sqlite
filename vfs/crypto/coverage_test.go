package crypto_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/crypto"
	"gosqlite.org/vfs/memdb"
)

// extendedCode returns the extended result code of a *sqlite.Error in err, or 0.
func extendedCode(err error) int {
	var serr *sqlite.Error
	if errors.As(err, &serr) {
		return serr.ExtendedCode()
	}
	return 0
}

// openOver registers a crypto VFS over the named lower VFS and opens one
// pinned connection to dsnPath through it, with the DSN query extra appended.
func openOver(t *testing.T, opts crypto.Options, lower, dsnPath, extra string) *sql.DB {
	t.Helper()
	opts.WrapVFS = lower
	name, cfs, err := crypto.New(opts)
	if err != nil {
		t.Fatalf("crypto.New: %v", err)
	}
	dsn := fmt.Sprintf("file:%s?vfs=%s%s", dsnPath, name, extra)
	db, err := sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = db.Close()
		_ = cfs.Close()
	})
	return db
}

// TestTransientDBEncrypted: a DISTINCT or IN (subquery) bigger than the page
// cache spills an ephemeral b-tree to a transient database file. Its rows must
// reach the layer below crypto encrypted, like every other file's.
func TestTransientDBEncrypted(t *testing.T) {
	snoop := newSnoopVFS()
	lower := snoop.register(t)
	db := openOver(t, crypto.Options{Key: freshKey(40)}, lower, "spill.db", "&_pragma=temp_store(FILE)&_pragma=cache_size(10)")

	if _, err := db.Exec(`CREATE TABLE t (v TEXT)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50000 {
		if _, err := tx.Exec(`INSERT INTO t VALUES (?)`, fmt.Sprintf("transient-marker-%06d-%080d", i, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM (SELECT DISTINCT v FROM t)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 50000 {
		t.Fatalf("DISTINCT count = %d, want 50000", n)
	}
	if err := db.QueryRow(`SELECT count(*) FROM t WHERE v IN (SELECT v FROM t WHERE v >= 'transient-marker-010000')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 40000 {
		t.Fatalf("IN (subquery) count = %d, want 40000", n)
	}

	if !snoop.opened(vfs.OpenTransientDB) {
		t.Fatal("no transient database was written; the test no longer exercises a spill")
	}
	if snoop.wroteTo(0, []byte("transient-marker-")) {
		t.Error("plaintext row content reached the VFS below crypto")
	}
}

// TestSuperJournalEncrypted: a transaction across two attached databases writes
// a super-journal listing the journals it ties together. It goes through crypto
// encrypted, like the journals themselves.
func TestSuperJournalEncrypted(t *testing.T) {
	snoop := newSnoopVFS()
	lower := snoop.register(t)
	db := openOver(t, crypto.Options{Key: freshKey(41)}, lower, "supermarker-main.db", "")

	ctx := context.Background()
	for _, q := range []string{
		`ATTACH 'supermarker-aux.db' AS aux`,
		`CREATE TABLE main.a (v)`,
		`CREATE TABLE aux.b (v)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO main.a VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO aux.b VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	superFlag := vfs.OpenFlags(sqlite3.SQLITE_OPEN_SUPER_JOURNAL)
	if !snoop.opened(superFlag) {
		t.Fatal("no super-journal was written; the test no longer exercises one")
	}
	if snoop.wroteTo(superFlag, []byte("supermarker")) {
		t.Error("the super-journal reached the VFS below crypto in plaintext")
	}
}

// TestSuperJournalCrashNotSilent: a crash after a transaction across attached
// databases commits (SQLite deletes the super-journal) but before the
// databases' journals are cleaned up. Recovery reads each journal's
// super-journal name from a fixed distance before its end; it must find it,
// see the super-journal is gone, and keep the committed transaction, not roll
// it back. (TestCrashAtEveryPoint covers every other crash point.)
func TestSuperJournalCrashNotSilent(t *testing.T) {
	snoop := newSnoopVFS()
	var crashed map[string][]byte
	snoop.onDelete = func(name string) {
		if crashed == nil && strings.Contains(name, "-mj") { // main.db-mjXXXXXXXX
			crashed = snoop.snapshot()
		}
	}
	lower := snoop.register(t)
	key := freshKey(51)
	db := openOver(t, crypto.Options{Key: key}, lower, "main.db", "")
	for _, q := range []string{
		`ATTACH 'aux.db' AS aux`,
		`CREATE TABLE main.a (v)`,
		`CREATE TABLE aux.b (v)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`INSERT INTO main.a VALUES (1)`, `INSERT INTO aux.b VALUES (2)`} {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if crashed == nil {
		t.Fatal("no super-journal was deleted; the test no longer exercises one")
	}

	after := newSnoopVFSFrom(crashed)
	db2 := openOver(t, crypto.Options{Key: key}, after.registerAs(t, "snoop-after-"+t.Name()), "main.db", "")
	var n int
	if err := db2.QueryRow(`SELECT count(*) FROM main.a`).Scan(&n); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if n != 1 {
		t.Fatalf("recovery rolled back a committed transaction: count = %d, want 1", n)
	}
}

// TestNoShmOverVFSWithoutShm: crypto over a VFS whose files have no shared
// memory must not offer WAL, which would call the lower layer's missing xShm*
// methods. SQLite keeps the rollback journal instead.
func TestNoShmOverVFSWithoutShm(t *testing.T) {
	snoop := newSnoopVFS()
	lower := snoop.register(t)
	db := openOver(t, crypto.Options{Key: freshKey(42)}, lower, "noshm.db", "")

	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode = WAL`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode == "wal" {
		t.Fatal("journal_mode = wal over a VFS without shared memory")
	}
	if _, err := db.Exec(`CREATE TABLE t (v); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("count = %d, %v; want 1", n, err)
	}
}

// TestNoShmOverMemdb: the same over vfs/memdb, whose files have no shared
// memory either; WAL over it used to crash on its missing xShmMap.
func TestNoShmOverMemdb(t *testing.T) {
	lower, mfs, err := memdb.New(memdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mfs.Close() }) // runs after openOver's, which closes crypto first
	db := openOver(t, crypto.Options{Key: freshKey(50)}, lower, "/noshm.db", "")

	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode = WAL`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode == "wal" {
		t.Fatal("journal_mode = wal over memdb")
	}
	if _, err := db.Exec(`CREATE TABLE t (v); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
}

// TestWALJournalSizeLimit: with journal_size_limit, SQLite truncates the WAL
// to a length that need not end on a cipher unit. The commit whose frame ends
// in that unit must stay readable, through a checkpoint and a reopen.
func TestWALJournalSizeLimit(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(43)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	path := filepath.Join(t.TempDir(), "limit.db")
	// One 4096-byte frame after the 32-byte WAL header ends at 4152; a limit
	// of 4160 cuts the 512-byte unit [4096, 4608) short.
	dsn := fmt.Sprintf("file:%s?vfs=%s&_pragma=journal_mode(WAL)&_pragma=journal_size_limit(4160)", path, name)
	open := func() *sql.DB {
		db, err := sql.Open(sqlite.DriverName, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		return db
	}

	db := open()
	for _, q := range []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`,
		`INSERT INTO t VALUES (1, 'before')`,
		`PRAGMA wal_checkpoint(PASSIVE)`,
		`UPDATE t SET v = 'after' WHERE id = 1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("checkpoint after the limit cut a unit: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = open()
	defer db.Close()
	var v, ok string
	if err := db.QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if v != "after" {
		t.Errorf("v = %q, want %q", v, "after")
	}
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Errorf("integrity_check = %q, %v", ok, err)
	}
}

// TestWALJournalSizeLimitRecovery: the same truncation, then a copy of the
// database and its WAL taken while open, as a crash leaves them. Opening the
// copy has to recover the WAL from disk.
func TestWALJournalSizeLimitRecovery(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(44)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	dir := t.TempDir()
	dsnFor := func(path string) string {
		return fmt.Sprintf("file:%s?vfs=%s&_pragma=journal_mode(WAL)&_pragma=journal_size_limit(4160)", path, name)
	}
	path := filepath.Join(dir, "limit.db")
	db, err := sql.Open(sqlite.DriverName, dsnFor(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, q := range []string{
		`PRAGMA wal_autocheckpoint = 0`,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`,
		`INSERT INTO t VALUES (1, 'before')`,
		`PRAGMA wal_checkpoint(PASSIVE)`,
		`UPDATE t SET v = 'after' WHERE id = 1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	crashed := filepath.Join(dir, "crashed.db")
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(crashed+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	db2, err := sql.Open(sqlite.DriverName, dsnFor(crashed))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var v string
	if err := db2.QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v); err != nil {
		t.Fatalf("open the crashed copy: %v", err)
	}
	if v != "after" {
		t.Errorf("v = %q, want %q", v, "after")
	}
}

// TestSmallerPageSizeSurvivesTruncation: a database whose pages are smaller
// than Options.PageSize keeps working through a truncation to a whole number of
// its pages (here by VACUUM), which must not cut a cipher unit short and lose
// the rest of the file.
func TestSmallerPageSizeSurvivesTruncation(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(45)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	path := filepath.Join(t.TempDir(), "ps.db")
	dsn := fmt.Sprintf("file:%s?vfs=%s&_pragma=page_size(1024)", path, name)
	db, err := sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 300) INSERT INTO t SELECT i, printf('%0200d', i) FROM c`,
		`DELETE FROM t WHERE id % 3 != 0`, // leaves 27 pages: not a whole number of 4096-byte units
		`VACUUM`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	check := func(db *sql.DB) {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
			t.Fatalf("read after VACUUM: %v", err)
		}
		if n != 100 {
			t.Errorf("count = %d, want 100", n)
		}
		var ok string
		if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
			t.Errorf("integrity_check = %q, %v", ok, err)
		}
	}
	check(db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check(db)
}

// TestOpenSetsPageSize: crypto.Open creates a fresh database with
// Options.PageSize pages even in WAL mode, where a page_size set after open
// is ignored, and refuses a cfg page_size that contradicts it, however SQLite
// would read it, or that it cannot read.
func TestOpenSetsPageSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p8k.db")
	db, err := crypto.Open(context.Background(), sqlite.Config{Path: path, Pragmas: sqlite.RecommendedPragmas()}, crypto.Options{Key: freshKey(46), PageSize: 8192})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (v)`); err != nil {
		t.Fatal(err)
	}
	var ps int
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if ps != 8192 {
		t.Errorf("page_size = %d, want 8192", ps)
	}

	// A page_size in cfg that contradicts Options.PageSize is refused.
	for _, cfg := range []sqlite.Config{
		{Path: filepath.Join(t.TempDir(), "x.db"), Pragmas: sqlite.Pragmas{Extra: map[string]string{"page_size": "1024"}}},
		{Path: filepath.Join(t.TempDir(), "y.db"), URIParams: url.Values{"_pragma": {"page_size(1024)"}}},
		{Path: filepath.Join(t.TempDir(), "q.db"), Pragmas: sqlite.Pragmas{Extra: map[string]string{"page_size": "'1024'"}}},
		{Path: filepath.Join(t.TempDir(), "h.db"), URIParams: url.Values{"_pragma": {"page_size(0x400)"}}},
		{Path: filepath.Join(t.TempDir(), "n.db"), URIParams: url.Values{"_pragma": {"page_size=abc"}}},
	} {
		db, err := crypto.Open(context.Background(), cfg, crypto.Options{Key: freshKey(46)})
		if err == nil {
			_ = db.Close()
			t.Errorf("crypto.Open with %v %v under PageSize 4096: want an error", cfg.Pragmas.Extra, cfg.URIParams)
		}
	}
	// A bare page_size only reads it: Open still sets Options.PageSize.
	db3, err := crypto.Open(context.Background(), sqlite.Config{Path: filepath.Join(t.TempDir(), "r.db"), URIParams: url.Values{"_pragma": {"page_size"}}}, crypto.Options{Key: freshKey(46), PageSize: 8192})
	if err != nil {
		t.Fatalf("crypto.Open with a bare page_size: %v", err)
	}
	defer db3.Close()
	if _, err := db3.Exec(`CREATE TABLE t (v)`); err != nil {
		t.Fatal(err)
	}
	if err := db3.QueryRow(`PRAGMA page_size`).Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if ps != 8192 {
		t.Errorf("with a bare page_size: page_size = %d, want 8192", ps)
	}
	// One that agrees is kept.
	db2, err := crypto.Open(context.Background(), sqlite.Config{Path: filepath.Join(t.TempDir(), "z.db"), Pragmas: sqlite.Pragmas{Extra: map[string]string{"page_size": "4096"}}}, crypto.Options{Key: freshKey(46)})
	if err != nil {
		t.Fatalf("crypto.Open with a matching page_size: %v", err)
	}
	_ = db2.Close()
}

// TestTempDBUnderLargePageSize: a temp database gets SQLite's default page size
// unless this connection set page_size itself, whatever the main database's is.
// A truncation of it (here by temp's own auto_vacuum) must not cut a cipher
// unit sized for the main database.
func TestTempDBUnderLargePageSize(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(47), PageSize: 16384})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	path := filepath.Join(t.TempDir(), "tmp.db")
	db, err := sql.Open(sqlite.DriverName, fmt.Sprintf("file:%s?vfs=%s&_pragma=page_size(16384)", path, name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE m (v)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = sql.Open(sqlite.DriverName, fmt.Sprintf("file:%s?vfs=%s&_pragma=temp_store(FILE)", path, name))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, q := range []string{
		`PRAGMA temp.auto_vacuum = FULL`,
		`PRAGMA temp.cache_size = 10`,
		`CREATE TEMP TABLE x (v TEXT)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 3000) INSERT INTO x SELECT printf('%0500d', i) FROM c`,
		`DELETE FROM x WHERE rowid % 3 != 0`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var ps int
	if err := db.QueryRow(`PRAGMA temp.page_size`).Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if ps == 16384 {
		t.Fatal("temp.page_size = 16384; the test needs a temp database smaller than the cipher unit")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM x`).Scan(&n); err != nil {
		t.Fatalf("read temp table after truncation: %v", err)
	}
	if n != 1000 {
		t.Errorf("count = %d, want 1000", n)
	}
	var ok string
	if err := db.QueryRow(`PRAGMA temp.integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Errorf("temp.integrity_check = %q, %v", ok, err)
	}
}

// TestCutUnitMainDBIsAnError: a main database cut short of a whole cipher unit
// by something other than this VFS cannot have its last unit decrypted. Reading
// it fails with SQLITE_IOERR_DATA; its bytes never reach SQLite as page data.
func TestCutUnitMainDBIsAnError(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(48)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	path := filepath.Join(t.TempDir(), "cut.db")
	dsn := fmt.Sprintf("file:%s?vfs=%s", path, name)
	db, err := sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (v TEXT); WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 100) INSERT INTO t SELECT printf('%0200d', i) FROM c`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, fi.Size()-100); err != nil {
		t.Fatal(err)
	}

	db, err = sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	err = db.QueryRow(`SELECT count(*) FROM t`).Scan(&n)
	if code := extendedCode(err); code != sqlite3.SQLITE_IOERR_DATA {
		t.Errorf("read of a cut unit: %v (code %d), want SQLITE_IOERR_DATA", err, code)
	}
}

// TestCutWALUnitReadsAsTorn: a WAL whose last cipher unit is cut short (as an
// older build's journal_size_limit truncation left it) still opens. The frame
// in the cut unit cannot be decrypted; it reads as zeros, which its checksum
// rejects like any torn frame, so the database opens at its last intact commit.
func TestCutWALUnitReadsAsTorn(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(49)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	dir := t.TempDir()
	dsnFor := func(path string) string {
		return fmt.Sprintf("file:%s?vfs=%s&_pragma=journal_mode(WAL)", path, name)
	}
	path := filepath.Join(dir, "live.db")
	db, err := sql.Open(sqlite.DriverName, dsnFor(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, q := range []string{
		`PRAGMA wal_autocheckpoint = 0`,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`,
		`INSERT INTO t VALUES (1, 'before')`,
		`PRAGMA wal_checkpoint(PASSIVE)`,
		`UPDATE t SET v = 'after' WHERE id = 1`, // restarts the WAL: one frame, ending at 4152
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cut := filepath.Join(dir, "cut.db")
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if suffix == "-wal" {
			b = b[:4160] // inside the unit [4096, 4608) that holds the frame's tail
		}
		if err := os.WriteFile(cut+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	db2, err := sql.Open(sqlite.DriverName, dsnFor(cut))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var v, ok string
	if err := db2.QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v); err != nil {
		t.Fatalf("open with a cut WAL unit: %v", err)
	}
	if v != "before" {
		t.Errorf("v = %q, want %q (the torn frame dropped)", v, "before")
	}
	if err := db2.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Errorf("integrity_check = %q, %v", ok, err)
	}
}

// TestPowersafeOverwriteCleared: a unit rewrite rewrites bytes SQLite did not
// ask to write, so the VFS must not promise powersafe overwrite. Without the
// promise SQLite pads each synced WAL commit to a sector boundary, so the next
// frame never shares a cipher unit with a synced one: a one-page commit leaves
// a WAL longer than its header and one frame.
func TestPowersafeOverwriteCleared(t *testing.T) {
	name, cfs, err := crypto.New(crypto.Options{Key: freshKey(52)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfs.Close() })
	path := filepath.Join(t.TempDir(), "psow.db")
	db, err := sql.Open(sqlite.DriverName, fmt.Sprintf("file:%s?vfs=%s&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)", path, name))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, q := range []string{
		`PRAGMA wal_autocheckpoint = 0`,
		`CREATE TABLE t (v)`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`INSERT INTO t VALUES (1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	fi, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	const oneFrame = 32 + 24 + 4096
	if fi.Size() <= oneFrame+auxUnit {
		t.Errorf("WAL is %d bytes after a one-page synced commit: not padded, so powersafe overwrite is still advertised", fi.Size())
	}
}

// auxUnit mirrors the package's 512-byte cipher unit for the files other than
// the main database.
const auxUnit = 512
