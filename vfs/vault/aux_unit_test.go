package vault

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/crypto"
)

// TestJournalSizeLimitKeepsWholeUnits truncates an encrypted -wal inside a
// 512-byte cipher unit, as journal_size_limit does after the first commit that
// follows a WAL restart. The cut unit used to read back as raw ciphertext, which
// the checkpoint then copied into the container.
func TestJournalSizeLimitKeepsWholeUnits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limit.dbz")
	// One 64 KiB frame after a restart ends at byte 32+24+65536 = 65592; the
	// limit leaves 8 bytes of the next unit, which starts at 65536.
	cfg := sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL,
		Extra:       map[string]string{"journal_size_limit": "65600", "wal_autocheckpoint": "0"},
	}}
	key := randKey(t)
	db, err := Open(context.Background(), cfg, Options{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB)`)
	for range 4 {
		mustExec(t, db, `INSERT INTO t(v) VALUES (randomblob(30000))`)
	}
	mustExec(t, db, `PRAGMA wal_checkpoint(PASSIVE)`)
	want := bytes.Repeat([]byte("after the restart "), 100)
	mustExec(t, db, `UPDATE t SET v = ? WHERE id = 1`, want)
	mustExec(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ic string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
		t.Fatalf("integrity_check = (%q, %v), want ok", ic, err)
	}
	var got []byte
	if err := db.QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("row 1 = (%d bytes, %v), want the updated value", len(got), err)
	}
}

// TestPassFilePartialUnit checks the pass-through file directly: a truncation
// inside a unit keeps the unit whole, and a cut unit someone else left on disk
// fails the read rather than returning ciphertext.
func TestPassFilePartialUnit(t *testing.T) {
	dir := t.TempDir()
	cph, err := crypto.NewCipher(crypto.Adiantum, randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "x-wal")
	p, err := openPass(name, vfs.OpenReadWrite|vfs.OpenCreate|vfs.OpenWAL, cph)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	data := bytes.Repeat([]byte{0xA5}, 1000)
	if _, err := p.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.Truncate(600); err != nil {
		t.Fatal(err)
	}
	if sz, _ := p.Size(); sz != 1024 {
		t.Fatalf("size after Truncate(600) = %d, want 1024 (whole units)", sz)
	}
	got := make([]byte, 600)
	if _, err := p.ReadAt(got, 0); err != nil || !bytes.Equal(got, data[:600]) {
		t.Fatalf("read after truncate = %v, data equal %v", err, bytes.Equal(got, data[:600]))
	}

	// A unit cut short (a write torn by a crash) is past the end: never read
	// back as data, and rewritten from zeros by a write into it.
	if err := p.f.Truncate(700); err != nil {
		t.Fatal(err)
	}
	if sz, _ := p.Size(); sz != 512 {
		t.Fatalf("size with a cut unit = %d, want 512", sz)
	}
	if n, err := p.ReadAt(make([]byte, 100), 462); n != 50 || err != io.EOF {
		t.Fatalf("read across a cut unit = %d, %v; want 50, EOF", n, err)
	}
	if _, err := p.WriteAt([]byte{1}, 600); err != nil {
		t.Fatal(err)
	}
	got = make([]byte, 512)
	if n, err := p.ReadAt(got, 512); n != 512 || err != nil {
		t.Fatalf("read of the rewritten unit = %d, %v", n, err)
	}
	want := make([]byte, 512)
	want[600-512] = 1
	if !bytes.Equal(got, want) {
		t.Fatal("the rewritten unit kept bytes of the cut one")
	}
}
