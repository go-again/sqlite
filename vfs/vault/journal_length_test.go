package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
	"gosqlite.org/vfs"
)

// TestJournalExactLengthAfterCrash: a crash after a transaction across ATTACHed
// databases has committed (its super-journal deleted), but before the journals
// are cleaned up, keeps the transaction in every database. SQLite finds the
// super-journal's name at the end of each journal by its length; an encrypted
// journal used to be rounded up to whole cipher units, which hid the name, so
// the journal was played back and the committed transaction rolled back. With
// PERSIST and a journal_size_limit, under a cipher unit included, SQLite
// truncates the journal to lengths that are not whole units either.
func TestJournalExactLengthAfterCrash(t *testing.T) {
	key := randKey(t)
	r, id, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	members := Options{Recipients: []keyring.Recipient{r}, Identities: []keyring.Identity{id}}
	for _, mode := range []struct {
		name       string
		open, read Options
	}{
		{"plain", Options{}, Options{}},
		{"encrypted", Options{Key: key}, Options{Key: key}},
		{"recipients", members, Options{Identities: []keyring.Identity{id}}},
		{"authenticated", Options{Key: key, Authenticate: true}, Options{Key: key}},
	} {
		for _, jm := range []struct {
			mode  sqlite.JournalMode
			limit int
			spill bool // a transaction that spills the cache, so its journal is synced mid-way
		}{
			{sqlite.JournalDelete, -1, false},
			{sqlite.JournalDelete, -1, true},
			{sqlite.JournalTruncate, -1, false},
			{sqlite.JournalPersist, -1, false},
			{sqlite.JournalPersist, 600, false},
			{sqlite.JournalPersist, 600, true},
			{sqlite.JournalPersist, 100, false},
		} {
			t.Run(fmt.Sprintf("%s/%s/%d/spill=%v", mode.name, jm.mode, jm.limit, jm.spill), func(t *testing.T) {
				testJournalExactLength(t, mode.open, mode.read, jm.mode, jm.limit, jm.spill)
			})
		}
	}
}

func testJournalExactLength(t *testing.T, open, read Options, jm sqlite.JournalMode, limit int, spill bool) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.dbz"), filepath.Join(dir, "b.dbz")
	pragmas := sqlite.Pragmas{JournalMode: jm, Extra: map[string]string{"journal_size_limit": fmt.Sprint(limit)}}
	for _, p := range []string{a, b} {
		db, err := Open(context.Background(), sqlite.Config{Path: p, Pragmas: pragmas}, open)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `CREATE TABLE t(v)`)
		_ = db.Close()
	}
	db, err := Open(context.Background(), sqlite.Config{Path: a, MaxOpenConns: 1, Pragmas: pragmas}, open)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `ATTACH '`+b+`' AS b`)
	mustExec(t, db, fmt.Sprintf(`PRAGMA b.journal_mode = %s`, jm))
	mustExec(t, db, fmt.Sprintf(`PRAGMA b.journal_size_limit = %d`, limit))
	txn := `BEGIN; INSERT INTO main.t VALUES (randomblob(3000)); INSERT INTO b.t VALUES (randomblob(3000)); COMMIT`
	if spill {
		mustExec(t, db, `PRAGMA cache_size = 10`)
		mustExec(t, db, `PRAGMA b.cache_size = 10`)
		txn = `BEGIN; INSERT INTO main.t VALUES (randomblob(3000)); INSERT INTO b.t VALUES (randomblob(3000));
			CREATE TABLE IF NOT EXISTS main.big(v); CREATE TABLE IF NOT EXISTS b.big(v);
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 40) INSERT INTO main.big SELECT randomblob(70000) FROM n;
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 40) INSERT INTO b.big SELECT randomblob(70000) FROM n;
			COMMIT`
	}
	const warm = 2
	for range warm {
		mustExec(t, db, txn)
	}

	// A crash at each deletion from the super-journal's on: it is the commit
	// point, and the journals are cleaned up after it.
	var crashes []string
	committed := false
	testHookDeleted = func(name string) {
		if strings.Contains(filepath.Base(name), "-mj") {
			committed = true
		}
		if !committed {
			return
		}
		crashDir := t.TempDir()
		crashes = append(crashes, crashDir)
		for _, p := range []string{a, b} {
			for _, suffix := range []string{"", "-journal"} {
				data, err := os.ReadFile(p + suffix)
				if os.IsNotExist(err) && suffix != "" {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if err := os.WriteFile(filepath.Join(crashDir, filepath.Base(p)+suffix), data, 0o600); err != nil {
					t.Error(err)
				}
			}
		}
	}
	defer func() { testHookDeleted = nil }()
	mustExec(t, db, txn)
	testHookDeleted = nil
	if !committed {
		t.Fatal("no super-journal was deleted; the test needs a transaction across both databases")
	}
	if _, err := os.Stat(filepath.Join(crashes[0], "a.dbz-journal")); err != nil {
		t.Fatalf("no journal at the commit point: %v", err)
	}
	for i, crashDir := range crashes {
		for _, p := range []string{"a.dbz", "b.dbz"} {
			if n, err := rowsIn(filepath.Join(crashDir, p), read); err != nil || n != warm+1 {
				t.Errorf("%s after crash %d past the commit: %d rows, %v; want %d", p, i, n, err, warm+1)
			}
		}
	}
}

// TestExactJournalMatchesPlainFile: an encrypted rollback journal reads back,
// and reports its length, exactly as a plain file given the same writes and
// truncations would: lengths that are not whole cipher units, under one unit,
// gaps past the end and truncations up and down included. Its length on disk
// always encodes its length.
func TestExactJournalMatchesPlainFile(t *testing.T) {
	v, err := NewVFS(Options{Key: randKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	path := filepath.Join(t.TempDir(), "j.dbz")
	m, _, err := v.Open(path, vfs.OpenMainDB|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	f, _, err := v.Open(path+"-journal", vfs.OpenMainJournal|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !f.(*passFile).exact {
		t.Fatal("an encrypted journal does not keep its exact length")
	}
	rng := rand.New(rand.NewPCG(1, 2))
	var model []byte
	for i := range 2000 {
		switch op := rng.IntN(10); {
		case op < 7:
			off := rng.Int64N(int64(len(model)) + 1200)
			b := make([]byte, 1+rng.IntN(1500))
			for j := range b {
				b[j] = byte(rng.IntN(255) + 1)
			}
			if _, err := f.WriteAt(b, off); err != nil {
				t.Fatalf("op %d: write: %v", i, err)
			}
			if end := off + int64(len(b)); end > int64(len(model)) {
				model = append(model, make([]byte, end-int64(len(model)))...)
			}
			copy(model[off:], b)
		default:
			n := rng.Int64N(int64(len(model)) + 700)
			if rng.IntN(4) == 0 {
				n = rng.Int64N(512)
			}
			if err := f.Truncate(n); err != nil {
				t.Fatalf("op %d: truncate: %v", i, err)
			}
			if n > int64(len(model)) {
				model = append(model, make([]byte, n-int64(len(model)))...)
			}
			model = model[:n]
		}
		size, err := f.Size()
		if err != nil || size != int64(len(model)) {
			t.Fatalf("op %d: size %d, %v; want %d", i, size, err, len(model))
		}
		fi, err := os.Stat(path + "-journal")
		if err != nil || fi.Size() != exactOnDisk(int64(len(model))) {
			t.Fatalf("op %d: %d bytes on disk for %d, %v", i, fi.Size(), len(model), err)
		}
		got := make([]byte, len(model)+100)
		n, err := f.ReadAt(got, 0)
		if n != len(model) || !bytes.Equal(got[:n], model) || !errors.Is(err, io.EOF) {
			t.Fatalf("op %d: read %d bytes, %v; they differ from the %d written", i, n, err, len(model))
		}
	}
}

// TestExactJournalLeavesItsTailAlone: a write past the unit holding a journal's
// last byte leaves that unit as it is on disk. SQLite writes past the end after
// a sync, at a sector boundary, so as not to touch what it has synced; the gap
// was filled from the journal's end, which rewrote the unit.
func TestExactJournalLeavesItsTailAlone(t *testing.T) {
	v, err := NewVFS(Options{Key: randKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	path := filepath.Join(t.TempDir(), "j.dbz")
	m, _, err := v.Open(path, vfs.OpenMainDB|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	f, _, err := v.Open(path+"-journal", vfs.OpenMainJournal|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{7}, 1000), 0); err != nil {
		t.Fatal(err)
	}
	// Stand-in ciphertext for the tail unit: a rewrite of it, even one to the same
	// plaintext, shows.
	orig, err := os.ReadFile(path + "-journal")
	if err != nil {
		t.Fatal(err)
	}
	mark := bytes.Repeat([]byte{0x5a}, 512)
	if _, err := f.(*passFile).f.WriteAt(mark, 512); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path + "-journal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{9}, 100), 4096); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path + "-journal")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before[:1024], after[:1024]) {
		t.Error("a write past the tail unit rewrote it")
	}
	got := make([]byte, 4196)
	if _, err := f.(*passFile).f.WriteAt(orig[512:1024], 512); err != nil {
		t.Fatal(err)
	}
	if n, err := f.ReadAt(got, 0); n != 4196 || err != nil {
		t.Fatalf("read %d, %v", n, err)
	}
	if !bytes.Equal(got[:1000], bytes.Repeat([]byte{7}, 1000)) || !allZero(got[1000:4096]) || !bytes.Equal(got[4096:], bytes.Repeat([]byte{9}, 100)) {
		t.Error("the journal does not read back as written, with zeros in the gap")
	}
}
