package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
)

// crashAnchor snapshots the file at path each time a generation is stored in it:
// what a crash right after the store would leave.
type crashAnchor struct {
	memAnchor
	path  string
	image []byte
}

func (a *crashAnchor) StoreGeneration(g uint64) error {
	if b, err := os.ReadFile(a.path); err == nil {
		a.image = b
	}
	return a.memAnchor.StoreGeneration(g)
}

// TestCompactAnchorAfterRename: Compact moves the anchor only once the compacted
// file has replaced the original. It used to store the new generation first, so
// a crash before the rename left an original the anchor called rolled back.
func TestCompactAnchorAfterRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.dbz")
	anchor := &crashAnchor{path: path}
	opts := Options{Key: randKey(t), Authenticate: true, Anchor: anchor}
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Compact(sqlite.Config{Path: path}, opts); err != nil {
		t.Fatal(err)
	}
	// Put back the file as it was when Compact stored the new generation.
	if err := os.WriteFile(path, anchor.image, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := openErr(path, opts); err != nil {
		t.Fatalf("open of the file at the anchor store: %v, want it to open", err)
	}
}
