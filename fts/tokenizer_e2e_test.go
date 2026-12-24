package fts_test

import (
	"context"
	"strings"
	"testing"

	"gosqlite.org/fts"
)

// TestTokenizer_NoInjectionViaTokenchars is the end-to-end proof for sweep #3
// F1: a single quote in a free-form tokenizer field used to break out of the
// tokenize='…' literal and could corrupt / inject into the CREATE VIRTUAL
// TABLE. After the fix the apostrophe is doubled, so a payload crafted to drop
// a table is inert — it stays inside one SQL string literal, FTS5 reads it as
// plain tokenchars, and the target table survives.
func TestTokenizer_NoInjectionViaTokenchars(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE victim(x)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO victim VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	// Crafted to terminate the literal and run a DROP. Post-fix New returns a
	// contained error (or succeeds); either way the injection must not execute.
	_, _ = fts.New[int64, string](ctx, db, "docs", fts.Options{
		Tokenizer: fts.Unicode61{Tokenchars: "'); DROP TABLE victim; --"},
	})
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM victim`).Scan(&n); err != nil {
		t.Fatalf("victim table should still exist (no injection): %v", err)
	}
	if n != 1 {
		t.Errorf("victim row count = %d, want 1 (the injected DROP must not have run)", n)
	}
}

// TestTokenizer_NULRejected confirms a NUL in a tokenizer arg is refused with a
// clear error rather than silently truncating the generated SQL.
func TestTokenizer_NULRejected(t *testing.T) {
	db := openDB(t)
	_, err := fts.New[int64, string](context.Background(), db, "docs", fts.Options{
		Tokenizer: fts.Unicode61{Tokenchars: "a\x00b"},
	})
	if err == nil {
		t.Fatal("New with a NUL in Tokenchars should error")
	}
	if !strings.Contains(err.Error(), "NUL") {
		t.Errorf("error = %v, want it to mention the NUL byte", err)
	}
}

// TestTokenizer_OptionsTakeEffect creates an index with each free-form
// tokenizer option and checks FTS5 both accepts it and tokenizes by it: each
// match term is found only if the option took effect. One value holds both
// quote characters, which must reach FTS5 as plain characters.
func TestTokenizer_OptionsTakeEffect(t *testing.T) {
	cases := []struct {
		name    string
		tk      fts.Tokenizer
		doc     string
		match   string // a Term that must match doc
		noMatch string // a Term that must not, if set
	}{
		{"unicode61 tokenchars", fts.Unicode61{Tokenchars: "-"}, "foo-bar", "foo-bar", "foo"},
		{"unicode61 tokenchars quotes", fts.Unicode61{Tokenchars: `'"`}, `o'reilly say"so`, `o'reilly`, "reilly"},
		{"unicode61 separators", fts.Unicode61{Separators: "x"}, "fooxbar", "bar", ""},
		{"unicode61 categories", fts.Unicode61{Categories: "L*"}, "abc123def", "def", ""},
		{"ascii tokenchars", fts.Ascii{Tokenchars: "@."}, "me@host.org", "me@host.org", "host"},
		{"ascii separators", fts.Ascii{Separators: "x"}, "fooxbar", "bar", ""},
		{"porter over unicode61", fts.Porter{Base: fts.Unicode61{Tokenchars: "-"}}, "running-fast now", "running-fast", "running"},
		{"porter over ascii", fts.Porter{Base: fts.Ascii{Separators: "x"}}, "jumpsxover", "jump", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := openDB(t)
			ctx := context.Background()
			idx := newIdx(t, db, fts.Options{Tokenizer: c.tk})
			if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: c.doc}); err != nil {
				t.Fatal(err)
			}
			for _, q := range []struct {
				term string
				want int
			}{{c.match, 1}, {c.noMatch, 0}} {
				if q.term == "" {
					continue
				}
				got, err := idx.SearchSlice(ctx, fts.Term(q.term))
				if err != nil {
					t.Fatalf("Term(%q): %v", q.term, err)
				}
				if len(got) != q.want {
					t.Errorf("Term(%q) over %q: %d matches, want %d", q.term, c.doc, len(got), q.want)
				}
			}
		})
	}
}

// TestTokenizer_KeepDiacritics: no RemoveDiacritics value turned removal off,
// because 0 meant FTS5's default (remove). KeepDiacritics does.
func TestTokenizer_KeepDiacritics(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx := newIdx(t, db, fts.Options{Tokenizer: fts.Unicode61{KeepDiacritics: true}})
	if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: "café"}); err != nil {
		t.Fatal(err)
	}
	if hits, err := idx.SearchSlice(ctx, fts.Term("cafe")); err != nil || len(hits) != 0 {
		t.Errorf("Search cafe = %v, %v; want no hits with diacritics kept", hits, err)
	}
	if hits, err := idx.SearchSlice(ctx, fts.Term("café")); err != nil || len(hits) != 1 {
		t.Errorf("Search café = %v, %v; want 1 hit", hits, err)
	}
	for _, tk := range []fts.Tokenizer{
		fts.Unicode61{KeepDiacritics: true, RemoveDiacritics: 2},
		fts.Unicode61{RemoveDiacritics: 3},
		fts.Porter{Base: fts.Unicode61{RemoveDiacritics: -1}},
	} {
		if _, err := fts.New[int64, string](ctx, db, "bad", fts.Options{Tokenizer: tk}); err == nil {
			t.Errorf("New with %+v: err = nil, want an error", tk)
		}
	}
}
