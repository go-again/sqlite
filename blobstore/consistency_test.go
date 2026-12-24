package blobstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqlite "gosqlite.org"
)

// A dedup handle and a non-dedup handle over one store: an in-place write by
// the non-dedup handle must drop the block's content hash, or a later dedup
// write of the old content maps onto the mutated bytes.
func TestDedupHashClearedByNonDedupWrite(t *testing.T) {
	skipUnderRace(t)
	a, db := newStore(t, WithChunkSize(64), WithCompression(CompressionDefault), WithDedup())
	b, err := Open(db, "files", WithChunkSize(64))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	x := make([]byte, 64)
	if _, err := rand.Read(x); err != nil { // incompressible: stored verbatim
		t.Fatal(err)
	}
	id1, _ := a.Create(ctx)
	writeAt(t, a, id1, x, 0)
	if err := a.SetCompression(ctx, id1, CompressionNone); err != nil {
		t.Fatal(err)
	}
	// The raw block of id1 carries hash(x). b mutates it in place.
	writeAt(t, b, id1, bytes.Repeat([]byte("X"), 8), 0)

	// A full-chunk dedup write of x, through a compressed object (x is stored
	// verbatim) and a raw one, must not map onto the mutated block.
	for _, c := range []Compression{CompressionDefault, CompressionNone} {
		id2, _ := a.Create(ctx, WithObjectCompression(c))
		writeAt(t, a, id2, x, 0)
		if got := readAll(t, a, id2); !bytes.Equal(got, x) {
			t.Fatalf("object written with compression %v reads %q, want the bytes written to it", c, got[:8])
		}
	}
}

// A raw dedup store deduplicates full-chunk writes, as WithDedup says.
func TestDedupRawFullChunk(t *testing.T) {
	skipUnderRace(t)
	s, _ := newStore(t, WithChunkSize(4096), WithDedup())
	ctx := context.Background()
	content := bytes.Repeat([]byte("abcd"), 1024)
	a, _ := s.Create(ctx)
	b, _ := s.Create(ctx)
	writeAt(t, s, a, content, 0)
	writeAt(t, s, b, content, 0)
	info, err := s.Stat(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if info.SharedBytes != 4096 {
		t.Fatalf("SharedBytes = %d, want 4096 (the full chunk deduplicated)", info.SharedBytes)
	}
	// A partial write to one copy diverges it from the other.
	writeAt(t, s, a, []byte("Z"), 0)
	if got := readAll(t, s, b); !bytes.Equal(got, content) {
		t.Fatal("a partial write to one object changed the other")
	}
	if got := readAll(t, s, a); got[0] != 'Z' || !bytes.Equal(got[1:], content[1:]) {
		t.Fatal("the partial write was lost")
	}
}

// Version numbers keep increasing after a prune removes every version.
func TestVersionNumbersNotReusedAfterPrune(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	clk := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return clk }
	id, _ := s.Create(ctx, WithObjectVersioning(Policy{MaxAge: time.Hour}))
	for want := int64(1); want <= 2; want++ {
		v, err := s.NewVersion(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if v != want {
			t.Fatalf("NewVersion = %d, want %d", v, want)
		}
	}
	clk = clk.Add(2 * time.Hour)
	if err := s.Prune(ctx, id); err != nil {
		t.Fatal(err)
	}
	if vs, _ := s.ListVersions(ctx, id); len(vs) != 0 {
		t.Fatalf("Prune left %d versions, want 0", len(vs))
	}
	v, err := s.NewVersion(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v != 3 {
		t.Fatalf("NewVersion after the prune = %d, want 3", v)
	}
	if _, err := s.OpenVersion(ctx, id, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenVersion of pruned v1 = %v, want ErrNotFound", err)
	}
}

// An object id is never handed out twice, so a handle to a deleted object
// cannot write into a new one.
func TestObjectIDsNotReused(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	a, _ := s.Create(ctx)
	w, err := s.Writer(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	b, _ := s.Create(ctx)
	if b == a {
		t.Fatalf("Create after Delete reused id %d", a)
	}
	if _, err := w.WriteAt([]byte("stale"), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("WriteAt through a deleted object's Writer = %v, want ErrNotFound", err)
	}
	if size, _ := s.Size(ctx, b); size != 0 {
		t.Fatalf("the new object has size %d, want 0", size)
	}
}

// WriteAtFrom on a missing object reports ErrNotFound, through the pool and
// through a caller's connection.
func TestWriteAtFromNotFound(t *testing.T) {
	s, db := newStore(t)
	ctx := context.Background()
	if _, err := s.WriteAtFrom(ctx, 999, 0, strings.NewReader("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Store.WriteAtFrom(missing) = %v, want ErrNotFound", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := s.OnConn(conn).WriteAtFrom(ctx, 999, 0, strings.NewReader("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ConnStore.WriteAtFrom(missing) = %v, want ErrNotFound", err)
	}
}

// WriteAtFrom validates the stored chunk size like every other path, rather
// than looping forever on a zero-length buffer.
func TestWriteAtFromCorruptChunk(t *testing.T) {
	s, db := newStore(t)
	ctx := context.Background()
	id, _ := s.Create(ctx)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints = ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE files_objects SET chunk = 0 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints = OFF`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.WriteAtFrom(ctx, id, 0, strings.NewReader("data"))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "invalid chunk size") {
			t.Fatalf("WriteAtFrom over chunk=0 = %v, want an invalid-chunk-size error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WriteAtFrom over chunk=0 did not return")
	}
}

// A store whose tables an earlier, incompatible version of the package
// created is refused with a clear error, by Open and by OpenReadOnly.
func TestOpenRefusesIncompatibleSchema(t *testing.T) {
	db, err := sqlite.OpenWAL(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE files_objects (id INTEGER PRIMARY KEY, size INTEGER NOT NULL DEFAULT 0, ` +
			`chunk INTEGER NOT NULL CHECK(chunk > 0), codec INTEGER NOT NULL DEFAULT 0, ` +
			`level INTEGER NOT NULL DEFAULT 0, keep_versions INTEGER NOT NULL DEFAULT 0, ` +
			`max_age INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE files_blocks (id INTEGER PRIMARY KEY, data BLOB NOT NULL, enc INTEGER NOT NULL DEFAULT 0, refs INTEGER NOT NULL DEFAULT 1, hash BLOB)`,
		`CREATE TABLE files_chunks (obj INTEGER NOT NULL, seq INTEGER NOT NULL, block INTEGER NOT NULL, PRIMARY KEY(obj, seq)) WITHOUT ROWID`,
		`CREATE TABLE files_versions (id INTEGER PRIMARY KEY, obj INTEGER NOT NULL, version_no INTEGER NOT NULL, created_at INTEGER NOT NULL, snapshot_obj INTEGER NOT NULL, label TEXT, UNIQUE(obj, version_no))`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Open(db, "files"); err == nil || !strings.Contains(err.Error(), "incompatible") {
		t.Fatalf("Open on an old-schema store = %v, want an incompatible-schema error", err)
	}
	if _, err := OpenReadOnly(db, "files"); err == nil || !strings.Contains(err.Error(), "incompatible") {
		t.Fatalf("OpenReadOnly on an old-schema store = %v, want an incompatible-schema error", err)
	}
}
