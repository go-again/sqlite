package encode_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/ext/encode"
	"gosqlite.org/internal/testhelp"
)

func openDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	testhelp.WithConnectHook(t, encode.Register)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return context.Background(), db
}

func TestEncode_KnownVectors(t *testing.T) {
	ctx, db := openDB(t)
	cases := []struct{ format, want string }{
		{"base64", "aGVsbG8="},
		{"base64url", "aGVsbG8="},
		{"base32", "NBSWY3DP"},
		{"hex", "68656c6c6f"},
		{"base16", "68656c6c6f"},
	}
	for _, c := range cases {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT encode('hello', ?)`, c.format).Scan(&got); err != nil {
			t.Fatalf("encode(%q): %v", c.format, err)
		}
		if got != c.want {
			t.Errorf("encode('hello', %q) = %q, want %q", c.format, got, c.want)
		}
	}
}

func TestEncode_RoundTrip(t *testing.T) {
	ctx, db := openDB(t)
	for _, format := range []string{"base64", "base64url", "base32", "base32hex", "hex", "ascii85", "url"} {
		var got []byte
		if err := db.QueryRowContext(ctx,
			`SELECT decode(encode('round trip ☺', ?), ?)`, format, format).Scan(&got); err != nil {
			t.Fatalf("round trip %q: %v", format, err)
		}
		if string(got) != "round trip ☺" {
			t.Errorf("%q round trip = %q, want 'round trip ☺'", format, got)
		}
	}
}

func TestEncode_UnknownFormat(t *testing.T) {
	ctx, db := openDB(t)
	var s string
	if err := db.QueryRowContext(ctx, `SELECT encode('x', 'rot13')`).Scan(&s); err == nil {
		t.Error("unknown encode format should error")
	}
	if err := db.QueryRowContext(ctx, `SELECT decode('x', 'rot13')`).Scan(&s); err == nil {
		t.Error("unknown decode format should error")
	}
}

func TestDecode_Malformed(t *testing.T) {
	ctx, db := openDB(t)
	for _, c := range []struct{ text, format string }{
		{"@@@ not base64 @@@", "base64"},
		{"xyz", "hex"}, // odd length, non-hex
		{"8888888", "base32"},
	} {
		var got []byte
		if err := db.QueryRowContext(ctx, `SELECT decode(?, ?)`, c.text, c.format).Scan(&got); err == nil {
			t.Errorf("decode(%q, %q) should error on malformed input", c.text, c.format)
		}
	}
}

var _ func(*sqlite.Conn) error = encode.Register

// Each 'z' in ascii85 stands for four zero bytes, so the decoded form can be
// four times the text's length. A destination sized to the text truncated it
// silently.
func TestDecode_Ascii85ZeroGroups(t *testing.T) {
	ctx, db := openDB(t)
	cases := []struct{ in, wantHex string }{
		{"zzzz", strings.Repeat("00", 16)},
		{"z", "00000000"},
	}
	for _, c := range cases {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT hex(decode(?, 'ascii85'))`, c.in).Scan(&got); err != nil {
			t.Fatalf("decode(%q): %v", c.in, err)
		}
		if got != strings.ToUpper(c.wantHex) {
			t.Errorf("decode(%q, 'ascii85') = %s, want %s", c.in, got, strings.ToUpper(c.wantHex))
		}
	}
	// A long all-zero blob round-trips, whatever the encoder chose.
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT length(decode(encode(zeroblob(1000), 'ascii85'), 'ascii85'))`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1000 {
		t.Errorf("zeroblob(1000) round-trip length = %d, want 1000", n)
	}
}

// A NULL argument returns NULL, as SQLite's own scalars do.
func TestEncode_NullInNullOut(t *testing.T) {
	ctx, db := openDB(t)
	for _, q := range []string{
		`SELECT encode(NULL, 'base64')`,
		`SELECT encode('a', NULL)`,
		`SELECT decode(NULL, 'base64')`,
		`SELECT decode('YQ==', NULL)`,
	} {
		var got any
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		if got != nil {
			t.Errorf("%s = %v, want NULL", q, got)
		}
	}
}
