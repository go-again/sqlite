package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// crashedWithWAL builds the files a WAL session leaves when its process dies
// with commits still in the -wal: it copies the container and its -wal while the
// database is open (wal_autocheckpoint=0 keeps every commit in the WAL), then
// closes the original. It returns the copy's path.
func crashedWithWAL(t *testing.T, opts Options) string {
	t.Helper()
	dir := t.TempDir()
	live := filepath.Join(dir, "live.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: live, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL, Extra: map[string]string{"wal_autocheckpoint": "0"},
	}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(v TEXT)`)
	mustExec(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	for range 3 {
		mustExec(t, db, `INSERT INTO t VALUES ('in the wal')`)
	}
	crashed := filepath.Join(dir, "crashed.dbz")
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(crashed+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return crashed
}

func countRows(t *testing.T, path string, opts Options) int {
	t.Helper()
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestOfflineOpsKeepLeftoverWAL runs each offline operation on a database whose
// last session left committed transactions in its -wal. Those under a new data
// key used to make the -wal unreadable, which dropped them without an error.
func TestOfflineOpsKeepLeftoverWAL(t *testing.T) {
	alice, aliceID, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	bob, _, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	key := randKey(t)
	members := keyring.Membership{Members: []keyring.Recipient{alice, bob}}
	readAlice := Options{Identities: []keyring.Identity{aliceID}}
	for _, tc := range []struct {
		name   string
		create Options
		op     func(path string) error
		read   Options
	}{
		{"Compact/key", Options{Key: key}, func(p string) error {
			return Compact(sqlite.Config{Path: p}, Options{Key: key})
		}, Options{Key: key}},
		{"Compact/authenticated", Options{Key: key, Authenticate: true}, func(p string) error {
			return Compact(sqlite.Config{Path: p}, Options{Key: key, Authenticate: true})
		}, Options{Key: key, Authenticate: true}},
		{"Rekey/authenticated", Options{Recipients: []keyring.Recipient{alice}, Authenticate: true}, func(p string) error {
			return Rekey(p, aliceID, nil, members)
		}, Options{Identities: []keyring.Identity{aliceID}, Authenticate: true}},
		{"Compact/recipients", Options{Recipients: []keyring.Recipient{alice}}, func(p string) error {
			return Compact(sqlite.Config{Path: p}, Options{Recipients: []keyring.Recipient{alice}, Identities: []keyring.Identity{aliceID}})
		}, readAlice},
		{"Compact/identities", Options{Recipients: []keyring.Recipient{alice}}, func(p string) error {
			return Compact(sqlite.Config{Path: p}, readAlice)
		}, readAlice},
		{"Rekey", Options{Recipients: []keyring.Recipient{alice}}, func(p string) error {
			return Rekey(p, aliceID, nil, members)
		}, readAlice},
		{"Rewrap", Options{Recipients: []keyring.Recipient{alice}}, func(p string) error {
			return Rewrap(p, aliceID, nil, members)
		}, readAlice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := crashedWithWAL(t, tc.create)
			if n := countRows(t, filepath.Join(filepath.Dir(path), "live.dbz"), tc.read); n != 3 {
				t.Fatalf("control: %d rows, want 3", n)
			}
			if err := tc.op(path); err != nil {
				t.Fatalf("op: %v", err)
			}
			// Before the reopen, which would fold a -wal in itself.
			_, walErr := os.Stat(path + "-wal")
			if n := countRows(t, path, tc.read); n != 3 {
				t.Fatalf("after the op: %d rows, want 3", n)
			}
			if !errors.Is(walErr, os.ErrNotExist) {
				t.Fatalf("-wal after the op: %v, want it gone", walErr)
			}
		})
	}
}

// TestSnapshotRefusesLeftoverWAL: a backup of a source whose -wal still holds
// commits would leave them out, so Snapshot refuses it rather than write an
// incomplete copy (and leaves the source alone).
func TestSnapshotRefusesLeftoverWAL(t *testing.T) {
	key := randKey(t)
	path := crashedWithWAL(t, Options{Key: key})
	dst := filepath.Join(filepath.Dir(path), "backup.dbz")
	if err := Snapshot(dst, path, Options{Key: key}, Options{Key: key}); err == nil {
		t.Fatal("Snapshot of a source with a leftover -wal succeeded")
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dst after a refused Snapshot: %v, want none", err)
	}
	if n := countRows(t, path, Options{Key: key}); n != 3 {
		t.Fatalf("source after a refused Snapshot: %d rows, want 3", n)
	}
}

// TestOfflineOpsAfterCleanJournal: a clean close in journal_mode=TRUNCATE or
// PERSIST leaves a -journal that holds nothing to fold in, which Snapshot and
// Compact take as it is.
func TestOfflineOpsAfterCleanJournal(t *testing.T) {
	for _, jm := range []sqlite.JournalMode{sqlite.JournalTruncate, sqlite.JournalPersist} {
		t.Run(string(jm), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "j.dbz")
			key := randKey(t)
			db, err := Open(context.Background(), sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{JournalMode: jm}}, Options{Key: key})
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `CREATE TABLE t(v TEXT)`)
			mustExec(t, db, `INSERT INTO t VALUES ('a'), ('b')`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if !exists(path + "-journal") {
				t.Fatal("the close left no -journal; the test needs one")
			}
			snap := filepath.Join(dir, "snap.dbz")
			if err := Snapshot(snap, path, Options{Key: key}, Options{Key: key}); err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if n := countRows(t, snap, Options{Key: key}); n != 2 {
				t.Fatalf("snapshot rows = %d, want 2", n)
			}
			if err := Compact(sqlite.Config{Path: path}, Options{Key: key}); err != nil {
				t.Fatalf("Compact: %v", err)
			}
			if n := countRows(t, path, Options{Key: key}); n != 2 {
				t.Fatalf("rows after Compact = %d, want 2", n)
			}
		})
	}
}
