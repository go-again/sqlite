package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
)

// TestNoPowersafeOverwrite: no file vault serves claims powersafe overwrite, as
// an encrypted sidecar rewrites whole cipher units around a write. So SQLite
// pads every WAL commit past a sector boundary of the -wal before it syncs, and
// the next commit's first write, which rewrites the cipher unit it starts in,
// lands in that padding rather than in the frames recovery needs.
func TestNoPowersafeOverwrite(t *testing.T) {
	key := randKey(t)
	for name, opts := range map[string]Options{
		"plain":         {},
		"encrypted":     {Key: key},
		"authenticated": {Key: key, Authenticate: true},
	} {
		t.Run(name, func(t *testing.T) {
			v, err := NewVFS(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			path := filepath.Join(t.TempDir(), "p.dbz")
			rw := vfs.OpenReadWrite | vfs.OpenCreate
			files := []struct {
				name  string
				flags vfs.OpenFlags
			}{
				{path, vfs.OpenMainDB},
				{path + "-wal", vfs.OpenWAL},
				{path + "-journal", vfs.OpenMainJournal},
				{path + "-mj0123AB9CD", openSuperJournal},
				{"", vfs.OpenTempDB | vfs.OpenDeleteOnClose},
				{"", vfs.OpenTempJournal | vfs.OpenDeleteOnClose},
				{"", vfs.OpenSubJournal | vfs.OpenDeleteOnClose},
				{"", vfs.OpenTransientDB | vfs.OpenDeleteOnClose},
			}
			for _, fl := range files {
				f, _, err := v.Open(fl.name, fl.flags|rw)
				if err != nil {
					t.Fatalf("open %q (%#x): %v", fl.name, fl.flags, err)
				}
				defer f.Close()
				if f.DeviceCharacteristics()&vfs.IOCapPowersafeOverwrite != 0 {
					t.Errorf("%q (%#x) claims powersafe overwrite", fl.name, fl.flags)
				}
			}
		})
	}

	// End to end: each WAL commit ends in the frame that crosses a sector
	// boundary of the -wal. Without padding it would end wherever its last page
	// did. 512-byte pages make a frame (24 + 512 bytes) much shorter than a sector.
	opts := Options{Key: key, PageSize: 512, BlockSize: 512}
	path := filepath.Join(t.TempDir(), "w.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL, Extra: map[string]string{"wal_autocheckpoint": "0"},
	}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `CREATE TABLE t(v)`)
	const frame, sector = 24 + 512, defaultBlockSize
	for i := range 10 {
		mustExec(t, db, `INSERT INTO t VALUES (?)`, i)
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		end := fi.Size()
		if crossed := end / sector * sector; crossed == 0 || end-frame >= crossed {
			t.Fatalf("commit %d ends the -wal at %d, not in the frame that crosses a %d-byte sector boundary", i, end, sector)
		}
	}
}
