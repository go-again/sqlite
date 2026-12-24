package fileio_test

import (
	"context"
	"testing"
	"testing/fstest"
)

// Regression: JOIN fsdir f ON f.path = d.p failed with "missing required
// path=? constraint", because the planner's probe with the constraint
// unusable was answered with an error instead of refusing that plan.
func TestFsdir_JoinFeedsPath(t *testing.T) {
	_, sc := openFS(t, fstest.MapFS{
		"a/x.txt": {Data: []byte("x")},
		"b/y.txt": {Data: []byte("y")},
	})
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx, `CREATE TABLE d(p TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO d VALUES ('a'), ('b')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sc.QueryRowContext(ctx,
		`SELECT count(*) FROM d JOIN fsdir f ON f.path = d.p WHERE f.name LIKE '%.txt'`).Scan(&n); err != nil {
		t.Fatalf("join feeding path: %v", err)
	}
	if n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
}

// Regression: a depth fed from a join (f.depth = d.n) was planned unfed when
// the path was constant; fsdir then walked without a depth limit and, since
// the depth column reads NULL, SQLite dropped every row for not matching d.n.
func TestFsdir_JoinFeedsDepth(t *testing.T) {
	_, sc := openFS(t, fstest.MapFS{
		"a/x.txt":   {Data: []byte("x")},
		"a/b/y.txt": {Data: []byte("y")},
	})
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx, `CREATE TABLE d(n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO d VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	count := func(join string) int {
		t.Helper()
		var n int
		if err := sc.QueryRowContext(ctx,
			`SELECT count(*) FROM fsdir f `+join+` d WHERE f.path = 'a' AND f.depth = d.n`).Scan(&n); err != nil {
			t.Fatalf("%s: %v", join, err)
		}
		return n
	}
	var want int // the root, a/b and a/x.txt
	if err := sc.QueryRowContext(ctx,
		`SELECT count(*) FROM fsdir WHERE path = 'a' AND depth = 1`).Scan(&want); err != nil || want != 3 {
		t.Fatalf("constant depth: count = %d, %v; want 3", want, err)
	}
	if got := count(","); got != want {
		t.Fatalf("planner's own join order: count = %d, want %d", got, want)
	}
}
