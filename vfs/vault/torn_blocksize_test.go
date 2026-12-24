package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
)

// TestTornSuperblockAAnyBlockSize: with superblock A torn, B is found at the
// block size the container was created with, whatever the opener passes. It used
// to be looked for at the configured (or, for the offline operations, the
// default) block size only, so such a container could not be opened.
func TestTornSuperblockAAnyBlockSize(t *testing.T) {
	for _, bs := range []int{512, 1024, 8192, 65536} {
		t.Run("", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bs.dbz")
			opts := Options{BlockSize: bs, PageSize: 65536}
			db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `CREATE TABLE t(v)`)
			for range 3 {
				mustExec(t, db, `INSERT INTO t VALUES ('row')`)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			// Tear superblock A (block 0), whichever generation it holds.
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw[30] ^= 0xFF
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if n := countRows(t, path, Options{}); n < 2 {
				t.Fatalf("reopen with the default block size: %d rows, want the commit before (2) or the last (3)", n)
			}
			// The offline operations read with the default block size too.
			if err := Compact(sqlite.Config{Path: path}, Options{}); err != nil {
				t.Fatalf("Compact: %v", err)
			}
			if n := countRows(t, path, Options{}); n < 2 {
				t.Fatalf("after Compact: %d rows", n)
			}
		})
	}
}
