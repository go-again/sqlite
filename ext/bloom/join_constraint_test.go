package bloom_test

import (
	"context"
	"testing"
)

// Regression: JOIN f ON f.word = w.p failed with "WHERE word = ? constraint
// required", because the planner's probe with the constraint unusable was
// answered with an error instead of refusing that plan.
func TestBloom_JoinFeedsWord(t *testing.T) {
	_, sc := openDB(t)
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.f USING bloom(size=1000, p=0.01)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO temp.f(word) VALUES ('alpha'), ('beta')`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TEMP TABLE w(p TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO w VALUES ('alpha'), ('beta'), ('zeta-not-there')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sc.QueryRowContext(ctx,
		`SELECT count(*) FROM w JOIN temp.f ON f.word = w.p WHERE f.present`).Scan(&n); err != nil {
		t.Fatalf("join feeding word: %v", err)
	}
	if n < 2 {
		t.Fatalf("count = %d, want at least the 2 members", n)
	}
}
