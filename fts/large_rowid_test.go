package fts_test

import (
	"context"
	"reflect"
	"strconv"
	"testing"

	"gosqlite.org/fts"
)

// TestSearchPreservesInt64RowidAbove2_53 pins the contract that rowids
// above 2^53 — the largest exact integer representable as float64 —
// round-trip through Search without precision loss. Before the
// direct-int64 path in assignSQLType, the rowid was detoured through
// float64 and silently mangled, which broke FTS5 indexes keyed by
// snowflake IDs or unix-nano timestamps.
func TestSearchPreservesInt64RowidAbove2_53(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx, err := fts.New[int64, string](ctx, db, "docs", fts.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const bigRowid int64 = 1 << 60
	if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: bigRowid, Value: "hello world"}); err != nil {
		t.Fatal(err)
	}
	hits, err := idx.SearchSlice(ctx, fts.Term("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits=%d, want 1", len(hits))
	}
	if hits[0].Key != bigRowid {
		t.Errorf("rowid round-trip: got %d, want %d (delta %d)",
			hits[0].Key, bigRowid, hits[0].Key-bigRowid)
	}
}

// roundTrip indexes key, searches it back, and checks that a Delete with the
// returned key removes the row.
func roundTrip[K fts.SQLType](t *testing.T, key K) {
	t.Helper()
	db := openDB(t)
	ctx := context.Background()
	idx, err := fts.New[K, string](ctx, db, "docs", fts.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Insert(ctx, fts.Attr[K, string]{Key: key, Value: "hello world"}); err != nil {
		t.Fatal(err)
	}
	hits, err := idx.SearchSlice(ctx, fts.Term("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !reflect.DeepEqual(hits[0].Key, key) {
		t.Fatalf("%T key: hits = %+v, want key %v", key, hits, key)
	}
	if err := idx.Delete(ctx, hits[0].Key); err != nil {
		t.Fatal(err)
	}
	if hits, err = idx.SearchSlice(ctx, fts.Term("hello")); err != nil || len(hits) != 0 {
		t.Errorf("%T key: after Delete with the returned key hits = %+v, err = %v; want none", key, hits, err)
	}
}

type namedKey int64

// TestKeysAbove2_53ForEveryIntegerType: int, uint and uint64 keys used to be
// read back through float64, so a key above 2^53 came back rounded and Delete
// with it missed the row. Named integer types used to fail outright.
func TestKeysAbove2_53ForEveryIntegerType(t *testing.T) {
	var big int64 = 1<<60 + 1 // a variable, so int(big) compiles on 32-bit targets
	if strconv.IntSize == 64 {
		roundTrip(t, int(big))
		roundTrip(t, uint(big))
	}
	roundTrip(t, uint64(big))
	roundTrip(t, namedKey(big))
	roundTrip(t, int32(-7))
	roundTrip(t, uint32(1<<32-1))
	roundTrip(t, "1234567") // used to come back as "1.234567e+06"
}

// TestKeyOverflowIsAnError: a rowid that doesn't fit K is an error from Search,
// not a silently saturated or wrapped key.
func TestKeyOverflowIsAnError(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	if _, err := fts.New[int64, string](ctx, db, "docs", fts.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO docs(rowid, value) VALUES (1 << 40, 'big'), (-1, 'neg')"); err != nil {
		t.Fatal(err)
	}
	i32, err := fts.Open[int32, string](db, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if hits, err := i32.SearchSlice(ctx, fts.Term("big")); err == nil {
		t.Errorf("int32 key for rowid 2^40: hits = %+v, want an overflow error", hits)
	}
	u64, err := fts.Open[uint64, string](db, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if hits, err := u64.SearchSlice(ctx, fts.Term("neg")); err == nil {
		t.Errorf("uint64 key for rowid -1: hits = %+v, want an overflow error", hits)
	}
}
