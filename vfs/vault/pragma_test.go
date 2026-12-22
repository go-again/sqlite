package vault

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
)

// TestOpenRejectsInjectedPragmas checks that the journal_mode and auto_vacuum
// values Open runs itself, after the open, are validated first: an injected
// statement fails the open with ErrInvalidPragma instead of running.
func TestOpenRejectsInjectedPragmas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for _, p := range []sqlite.Pragmas{
		{JournalMode: "delete; DROP TABLE t"},
		{AutoVacuum: "none; DROP TABLE t"},
		{JournalMode: "bogus"},
	} {
		db, err := Open(context.Background(), sqlite.Config{Path: path, Pragmas: p}, Options{})
		if err == nil {
			db.Close()
			t.Fatalf("Open with %+v succeeded, want ErrInvalidPragma", p)
		}
		if !errors.Is(err, sqlite.ErrInvalidPragma) {
			t.Fatalf("Open with %+v = %v, want ErrInvalidPragma", p, err)
		}
	}

	db, err = Open(context.Background(), sqlite.Config{Path: path}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("table after rejected opens: n=%d err=%v, want 1 row", n, err)
	}
}
