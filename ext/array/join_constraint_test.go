package array_test

import (
	"context"
	"testing"

	"gosqlite.org/ext/array"
)

// Regression: a join feeding the array argument from another table failed
// with "missing required `array = ?` constraint", because the planner's
// probe with the constraint unusable was answered with an error instead of
// refusing that plan.
func TestArray_JoinFeedsArgument(t *testing.T) {
	_, sc, conn := openDB(t)
	ctx := context.Background()
	token, release := array.Bind(conn, []int{1, 2, 3})
	defer release()
	if _, err := sc.ExecContext(ctx, `CREATE TABLE toks(tok INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO toks VALUES (?)`, token); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sc.QueryRowContext(ctx,
		`SELECT count(*) FROM toks JOIN array a ON a.array = toks.tok`).Scan(&n); err != nil {
		t.Fatalf("join feeding the array argument: %v", err)
	}
	if n != 3 {
		t.Fatalf("count = %d, want 3", n)
	}
}
