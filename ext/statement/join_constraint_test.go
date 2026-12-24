package statement_test

import (
	"context"
	"testing"
)

// Regression: a join feeding a bound parameter from another table
// (JOIN q ON q."?1" = p.v) failed with "only `=` constraints on bound
// parameters are usable", because the planner's probe with the constraint
// unusable was answered with an error instead of refusing that plan.
func TestStatement_JoinFeedsParameter(t *testing.T) {
	_, sc := openDB(t)
	seed(t, sc)
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx,
		`CREATE VIRTUAL TABLE older USING statement('SELECT name FROM users WHERE age >= ?')`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE ages(a INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO ages VALUES (40), (18)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sc.QueryRowContext(ctx,
		`SELECT count(*) FROM ages JOIN older ON older."?1" = ages.a`).Scan(&n); err != nil {
		t.Fatalf("join feeding the parameter: %v", err)
	}
	if n != 3 { // 40 → carol; 18 → alice, carol
		t.Fatalf("count = %d, want 3", n)
	}
}
