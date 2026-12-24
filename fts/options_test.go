package fts_test

import (
	"context"
	"testing"

	"gosqlite.org/fts"
)

// TestNew_RejectsInvalidDetail pins that Options.Detail is checked against the
// three FTS5 levels before it reaches the CREATE VIRTUAL TABLE: a crafted value
// used to be spliced in as SQL, so it could close the option list and run a
// statement of its own.
func TestNew_RejectsInvalidDetail(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE victim(x)"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []fts.Detail{"full); DROP TABLE victim; --", "FULL", "partial", " none"} {
		if _, err := fts.New[int64, string](ctx, db, "docs", fts.Options{Detail: d}); err == nil {
			t.Errorf("New with Detail %q: err = nil, want an error", d)
		}
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'victim'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("table victim was dropped through Options.Detail")
	}
	for _, d := range []fts.Detail{"", fts.DetailFull, fts.DetailColumn, fts.DetailNone} {
		name := "ok_" + string(d)
		if d == "" {
			name = "ok_default"
		}
		if _, err := fts.New[int64, string](ctx, db, name, fts.Options{Detail: d}); err != nil {
			t.Errorf("New with Detail %q: %v", d, err)
		}
	}
}
