package spellfix1_test

import (
	"context"
	"testing"
)

// Regression: JOIN v ON v.word MATCH q.w failed with "WHERE word MATCH ?
// constraint required", because the planner's probe with the constraint
// unusable was answered with an error instead of refusing that plan.
func TestSpellfix1_JoinFeedsMatch(t *testing.T) {
	_, sc := openDB(t)
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx, `CREATE VIRTUAL TABLE v USING spellfix1`); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"apple", "banana", "cherry"} {
		if _, err := sc.ExecContext(ctx, `INSERT INTO v(word) VALUES (?)`, w); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE q(w TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO q VALUES ('aple'), ('banan')`); err != nil {
		t.Fatal(err)
	}
	rows, err := sc.QueryContext(ctx,
		`SELECT q.w, v.word FROM q JOIN v ON v.word MATCH q.w AND v.top = 1 ORDER BY q.w`)
	if err != nil {
		t.Fatalf("join feeding MATCH: %v", err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var q, w string
		if err := rows.Scan(&q, &w); err != nil {
			t.Fatal(err)
		}
		got[q] = w
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got["aple"] != "apple" || got["banan"] != "banana" {
		t.Fatalf("matches = %v", got)
	}
}
