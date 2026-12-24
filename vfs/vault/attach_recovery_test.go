package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// TestAttachRecoveryBeforeCommitPoint: a crash during a transaction across
// ATTACHed databases, after a database has committed its part but before the
// super-journal goes, recovers each database alone, in either order, to the
// same state: the transaction is rolled back in both. Recovering one reads the
// other's journal, to see whether it still names the super-journal, while that
// database is not open; it was read under a key of the VFS's own, the name read
// as noise, the super-journal was deleted, and the other database kept the
// transaction. In authenticated mode no journal is played back, so each
// database keeps what it committed.
func TestAttachRecoveryBeforeCommitPoint(t *testing.T) {
	key := randKey(t)
	r, id, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		name       string
		open, read Options
		atomic     bool
	}{
		{"plain", Options{}, Options{}, true},
		{"encrypted", Options{Key: key}, Options{Key: key}, true},
		{"recipients", Options{Recipients: []keyring.Recipient{r}, Identities: []keyring.Identity{id}}, Options{Identities: []keyring.Identity{id}}, true},
		{"authenticated", Options{Key: key, Authenticate: true}, Options{Key: key}, false},
	} {
		for _, order := range [][]string{{"a.dbz", "b.dbz"}, {"b.dbz", "a.dbz"}} {
			t.Run(mode.name+"/"+order[0]+" first", func(t *testing.T) {
				testAttachRecovery(t, mode.open, mode.read, mode.atomic, order)
			})
		}
	}
}

func testAttachRecovery(t *testing.T, open, read Options, atomic bool, order []string) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.dbz"), filepath.Join(dir, "b.dbz")
	for _, p := range []string{a, b} {
		db, err := Open(context.Background(), sqlite.Config{Path: p}, open)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `CREATE TABLE t(v)`)
		mustExec(t, db, `INSERT INTO t VALUES (1)`)
		_ = db.Close()
	}
	db, err := Open(context.Background(), sqlite.Config{Path: a, MaxOpenConns: 1}, open)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `ATTACH '`+b+`' AS b`)
	var snaps []map[string][]byte
	testHookCommitted = func() {
		if super, _ := filepath.Glob(a + "-mj*"); len(super) == 0 {
			return
		}
		snap := map[string][]byte{}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err == nil {
				snap[e.Name()] = data
			}
		}
		snaps = append(snaps, snap)
	}
	defer func() { testHookCommitted = nil }()
	mustExec(t, db, `BEGIN; INSERT INTO main.t VALUES (randomblob(3000)); INSERT INTO b.t VALUES (randomblob(3000)); COMMIT`)
	testHookCommitted = nil
	_ = db.Close()
	if len(snaps) == 0 {
		t.Fatal("no commit while the super-journal was there; the test needs one")
	}
	for i, snap := range snaps {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
		for name, data := range snap {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got := map[string]int{}
		for _, p := range order {
			n, err := rowsIn(filepath.Join(dir, p), read)
			if err != nil || n < 1 || n > 2 {
				t.Fatalf("crash %d: %s: %d rows, %v", i, p, n, err)
			}
			got[p] = n
		}
		if atomic && got["a.dbz"] != got["b.dbz"] {
			t.Errorf("crash %d: a has %d rows and b %d: the transaction is in one only", i, got["a.dbz"], got["b.dbz"])
		}
	}
}
