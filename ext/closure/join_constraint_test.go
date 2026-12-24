package closure_test

import (
	"context"
	"testing"
)

// Regression: SQLite's planner also asks BestIndex for a plan in which the
// root = o.id constraint of a join cannot be fed yet, and answering that probe
// with an error failed the whole statement ("root = ? constraint required").
// The module now refuses only that plan.
func TestClosure_JoinFeedsRoot(t *testing.T) {
	_, sc := openDB(t)
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx,
		`CREATE VIRTUAL TABLE temp.tc USING transitive_closure(
			tablename=org, idcolumn=id, parentcolumn=manager)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sc.QueryRowContext(ctx,
		`SELECT count(*) FROM org o JOIN temp.tc ON tc.root = o.id WHERE o.id IN (4, 5)`).Scan(&n); err != nil {
		t.Fatalf("join feeding root: %v", err)
	}
	if n != 4 { // 4 → {4, 6}, 5 → {5, 7}
		t.Fatalf("count = %d, want 4", n)
	}
	// A query that never constrains root still gets the descriptive error.
	if _, err := sc.ExecContext(ctx, `SELECT * FROM temp.tc`); err == nil {
		t.Fatal("query without root: want an error")
	}
}

// Regression: a join that overrides a create-time tablename (tc.tablename =
// c.t) was planned with that constraint unfed, so the module walked the
// create-time table and SQLite then dropped every row for not matching c.t.
func TestClosure_JoinOverridesCreateTimeTable(t *testing.T) {
	_, sc := openDB(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE org2 AS SELECT * FROM org`,
		`CREATE TABLE cfg(t TEXT)`,
		`INSERT INTO cfg VALUES ('org2')`,
		`CREATE VIRTUAL TABLE temp.tc USING transitive_closure(
			tablename=org, idcolumn=id, parentcolumn=manager)`,
	} {
		if _, err := sc.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	count := func(join string) int {
		t.Helper()
		var n int
		if err := sc.QueryRowContext(ctx,
			`SELECT count(*) FROM cfg c `+join+` temp.tc WHERE tc.root = 1 AND tc.tablename = c.t`).Scan(&n); err != nil {
			t.Fatalf("%s: %v", join, err)
		}
		return n
	}
	want := count("CROSS JOIN") // forces cfg first, so tablename is fed
	if want == 0 {
		t.Fatal("CROSS JOIN baseline found no rows")
	}
	if got := count(","); got != want {
		t.Fatalf("planner's own join order: count = %d, want %d", got, want)
	}
}
