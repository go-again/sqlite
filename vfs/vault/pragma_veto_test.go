package vault

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlite "gosqlite.org"
)

// TestAuthenticatedWALNeedsFullSync: an authenticated container in WAL mode
// runs only at synchronous=FULL or EXTRA, as a WAL commit is sealed into the
// container at its sync. NORMAL and OFF are refused at the open and on a live
// connection, and so is a switch to WAL below FULL. Rollback-journal mode and
// unauthenticated containers keep every level.
func TestAuthenticatedWALNeedsFullSync(t *testing.T) {
	key := randKey(t)
	auth := Options{Key: key, Authenticate: true}
	refused := func(t *testing.T, what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "needs synchronous=FULL") {
			t.Errorf("%s: %v, want the synchronous refusal", what, err)
		}
	}
	open := func(t *testing.T, path string, p sqlite.Pragmas, opts Options) (*sqlite.DB, error) {
		t.Helper()
		db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: p}, opts)
		if err == nil {
			err = db.Ping()
		}
		return db, err
	}

	for _, s := range []sqlite.Synchronous{sqlite.SynchronousNormal, sqlite.SynchronousOff} {
		path := filepath.Join(t.TempDir(), "a.dbz")
		db, err := open(t, path, sqlite.Pragmas{JournalMode: sqlite.JournalWAL, Synchronous: s}, auth)
		if db != nil {
			_ = db.Close()
		}
		refused(t, "open in WAL at "+string(s), err)
		db, err = open(t, path, sqlite.Pragmas{JournalMode: sqlite.JournalWAL, Extra: map[string]string{"synchronous": strings.ToLower(string(s))}}, auth)
		if db != nil {
			_ = db.Close()
		}
		refused(t, "open in WAL with Extra synchronous "+string(s), err)
		db, err = Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1,
			Pragmas:   sqlite.Pragmas{JournalMode: sqlite.JournalWAL},
			URIParams: url.Values{"_pragma": {"synchronous(" + string(s) + ")"}}}, auth)
		if err == nil {
			err = db.Ping()
			_ = db.Close()
		}
		refused(t, "open in WAL with URIParams synchronous "+string(s), err)
	}

	path := filepath.Join(t.TempDir(), "b.dbz")
	db, err := open(t, path, sqlite.Pragmas{JournalMode: sqlite.JournalWAL}, auth)
	if err != nil {
		t.Fatal(err)
	}
	// SQLite reads "on", "yes" and "true" as NORMAL, takes a number modulo 256
	// (7 and 255 are OFF), and anything it doesn't know as NORMAL.
	for _, v := range []string{"NORMAL", "OFF", "1", "0", "ON", "true", "yes", "7", "255", "-1", "bogus", "'1.5'", "' full'"} {
		_, err := db.Exec(`PRAGMA synchronous = ` + v)
		refused(t, "PRAGMA synchronous = "+v, err)
		var level int
		if err := db.QueryRow(`PRAGMA synchronous`).Scan(&level); err != nil || level < 2 {
			t.Errorf("after PRAGMA synchronous = %s: level %d, %v; want FULL or EXTRA", v, level, err)
		}
	}
	for _, v := range []string{"FULL", "EXTRA", "2", "3", "0x2", "'full'", "Full"} {
		if _, err := db.Exec(`PRAGMA synchronous = ` + v); err != nil {
			t.Errorf("PRAGMA synchronous = %s: %v", v, err)
		}
	}
	// Each level the veto lets through is FULL or above in SQLite too.
	for _, v := range []string{"FULL", "2", "0x2", "'full'", "Full", "258"} {
		mustExec(t, db, `PRAGMA synchronous = EXTRA`)
		mustExec(t, db, `PRAGMA synchronous = `+v)
		var level int
		if err := db.QueryRow(`PRAGMA synchronous`).Scan(&level); err != nil || level != 2 {
			t.Errorf("PRAGMA synchronous = %s: level %d, %v; want FULL", v, level, err)
		}
	}
	mustExec(t, db, `CREATE TABLE t(v)`)
	_ = db.Close()

	// Rollback-journal mode takes any level, but not a switch to WAL below FULL.
	path = filepath.Join(t.TempDir(), "c.dbz")
	db, err = open(t, path, sqlite.Pragmas{Synchronous: sqlite.SynchronousNormal}, auth)
	if err != nil {
		t.Fatalf("authenticated, rollback journal, NORMAL: %v", err)
	}
	mustExec(t, db, `CREATE TABLE t(v)`)
	_, err = db.Exec(`PRAGMA journal_mode = WAL`)
	refused(t, "PRAGMA journal_mode = WAL at NORMAL", err)
	// SQLite refuses a change of level inside a transaction, after the VFS has
	// seen it, so a request for FULL while the connection holds a lock is no
	// proof of the level.
	if _, err := db.Exec(`BEGIN; SELECT count(*) FROM t; PRAGMA synchronous = FULL`); err == nil {
		t.Fatal("SQLite changed the level inside a transaction; the test needs it refused")
	}
	mustExec(t, db, `COMMIT`)
	_, err = db.Exec(`PRAGMA journal_mode = WAL`)
	refused(t, "PRAGMA journal_mode = WAL after FULL was refused in a transaction", err)
	var level int
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&level); err != nil || level != 1 {
		t.Fatalf("level %d, %v; want NORMAL still", level, err)
	}
	// Set back to FULL outside a transaction, it switches: a bulk load at OFF,
	// then WAL.
	mustExec(t, db, `PRAGMA synchronous = OFF`)
	mustExec(t, db, `INSERT INTO t VALUES (1)`)
	mustExec(t, db, `PRAGMA synchronous = FULL`)
	mustExec(t, db, `PRAGMA journal_mode = WAL`)
	_ = db.Close()

	// A connection at NORMAL holds every other one back from WAL.
	path = filepath.Join(t.TempDir(), "e.dbz")
	pool, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 2}, auth)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `CREATE TABLE t(v)`)
	ctx := context.Background()
	slow, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slow.ExecContext(ctx, `PRAGMA synchronous = NORMAL`); err != nil {
		t.Fatal(err)
	}
	other, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.ExecContext(ctx, `PRAGMA journal_mode = WAL`)
	refused(t, "PRAGMA journal_mode = WAL beside a connection at NORMAL", err)
	_ = slow.Close()
	_ = other.Close()
	_ = pool.Close()

	// An ATTACHed database below FULL is not switched to WAL with the main one.
	dir := t.TempDir()
	main, side := filepath.Join(dir, "main.dbz"), filepath.Join(dir, "side.dbz")
	for _, p := range []string{main, side} {
		db, err := open(t, p, sqlite.Pragmas{}, auth)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `CREATE TABLE t(v)`)
		_ = db.Close()
	}
	db, err = open(t, main, sqlite.Pragmas{}, auth)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `ATTACH '`+side+`' AS side`)
	mustExec(t, db, `PRAGMA side.synchronous = OFF`)
	// SQLite tells only the main database of an unqualified journal_mode; the
	// other one's header write fails.
	if _, err := db.Exec(`PRAGMA journal_mode = WAL`); err == nil {
		t.Error("PRAGMA journal_mode = WAL with an ATTACHed database at OFF succeeded")
	}
	mustExec(t, db, `INSERT INTO side.t VALUES (1)`)
	var jm string
	if err := db.QueryRow(`PRAGMA side.journal_mode`).Scan(&jm); err != nil || jm == "wal" {
		t.Errorf("the ATTACHed database at OFF: journal_mode %q, %v; want it kept out of WAL", jm, err)
	}
	if _, err := os.Stat(side + "-wal"); err == nil {
		t.Error("the ATTACHed database at OFF has a -wal")
	}
	_, err = db.Exec(`PRAGMA side.journal_mode = WAL`)
	refused(t, "PRAGMA side.journal_mode = WAL at OFF", err)
	_ = db.Close()

	// An unauthenticated container keeps every level.
	path = filepath.Join(t.TempDir(), "d.dbz")
	db, err = open(t, path, sqlite.Pragmas{JournalMode: sqlite.JournalWAL, Synchronous: sqlite.SynchronousOff}, Options{Key: key})
	if err != nil {
		t.Fatalf("unauthenticated, WAL, OFF: %v", err)
	}
	mustExec(t, db, `PRAGMA synchronous = NORMAL`)
	_ = db.Close()
}
