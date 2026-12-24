package vec_test

import (
	"context"
	"testing"

	"gosqlite.org/vec"
)

// TestQuery_WithFilter_RestrictsToRowidSubset is the canonical filtered-KNN
// case: combine the MATCH-driven distance ordering with a regular WHERE
// clause to limit the search to a known rowid subset. Tenant-scoped vector
// search ("only this user's documents") works this way.
func TestQuery_WithFilter_RestrictsToRowidSubset(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tbl, err := vec.Create(ctx, db, "docs", 8, vec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.BatchInsert(ctx, fixture); err != nil {
		t.Fatal(err)
	}

	// Unfiltered baseline: top-2 hits are rowid 2 then rowid 1.
	base, err := tbl.KNNSlice(ctx, fixtureQuery, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(base) != 2 || base[0].Rowid != 2 || base[1].Rowid != 1 {
		t.Fatalf("baseline KNN unexpected: %+v", base)
	}

	// Restrict to rowids {3, 4} via WithFilter. Result should never include
	// rowids 1 or 2.
	filtered, err := tbl.KNNSlice(ctx, fixtureQuery, 4,
		vec.WithFilter("rowid IN (?, ?)", int64(3), int64(4)))
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 2 {
		t.Fatalf("filtered KNN: got %d rows, want 2", len(filtered))
	}
	for _, m := range filtered {
		if m.Rowid != 3 && m.Rowid != 4 {
			t.Errorf("filtered KNN returned rowid=%d, want only {3,4}", m.Rowid)
		}
	}
}

// TestQuery_WithFilter_EmptyResult asserts that a filter excluding all rows
// returns no matches and does not error. Uses an IN-list form rather than
// a comparison; sqlite-vec's planner can downgrade certain comparison
// filters in ways that bypass the LIMIT requirement, so the IN form is the
// safer pattern to document.
func TestQuery_WithFilter_EmptyResult(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tbl, err := vec.Create(ctx, db, "docs", 8, vec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.BatchInsert(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	matches, err := tbl.KNNSlice(ctx, fixtureQuery, 4,
		vec.WithFilter("rowid IN (?, ?)", int64(99999), int64(99998)))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("filter excluding all rows returned %+v, want empty", matches)
	}
}

// TestQuery_WithFilter_InvalidSQLSurfaces shows that malformed user SQL
// surfaces as a query error rather than being silently dropped.
func TestQuery_WithFilter_InvalidSQLSurfaces(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tbl, err := vec.Create(ctx, db, "docs", 8, vec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.BatchInsert(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	_, err = tbl.KNNSlice(ctx, fixtureQuery, 1, vec.WithFilter("not a real clause"))
	if err == nil {
		t.Errorf("expected error from malformed WithFilter SQL")
	}
}

// TestQuery_WithFilterAcceptedPredicates pins the list in the WithFilter doc:
// the predicates vec0 applies during the search run, and the rest fail with an
// error rather than filtering after the top-k. The doc's old example, a range
// on rowid, is among the refused ones.
func TestQuery_WithFilterAcceptedPredicates(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	tbl, err := vec.Create(ctx, db, "docs", 2, vec.Options{Columns: []vec.Column{
		{Name: "tenant", Type: "text", Kind: vec.Metadata},
		{Name: "n", Type: "integer", Kind: vec.Metadata},
		{Name: "flag", Type: "boolean", Kind: vec.Metadata},
		{Name: "cat", Type: "integer", Kind: vec.Partition},
		{Name: "note", Type: "text", Kind: vec.Auxiliary},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		row := vec.Row{Rowid: int64(i + 1), Embedding: []float32{float32(i), 0},
			Values: map[string]any{"tenant": []string{"x", "y"}[i%2], "n": i, "flag": i % 2, "cat": i % 3, "note": "p"}}
		if err := tbl.InsertRow(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		"tenant = 'y'", "tenant != 'x'", "n < 3", "n <= 3", "n > 1", "n >= 1",
		"tenant IN ('x', 'y')", "n IN (1, 2)",
		"cat = 1", "cat != 1", "cat < 2", "cat <= 1", "cat > 0", "cat >= 1",
		"flag = 1", "flag != 1", "n BETWEEN 1 AND 3", "tenant = 'x' OR tenant = 'y'",
		"rowid IN (2, 5)", "tenant = 'x' AND cat = 0",
	} {
		got, err := tbl.KNNSlice(ctx, []float32{0, 0}, 2, vec.WithFilter(f))
		if err != nil {
			t.Errorf("accepted predicate %q: %v", f, err)
		} else if len(got) == 0 {
			t.Errorf("accepted predicate %q: no rows", f)
		}
	}
	for _, f := range []string{"rowid > 1", "rowid = 2", "rowid IN (2)", "tenant LIKE 'x'", "tenant IS NULL", "note = 'p'", "cat IN (0, 1)", "flag < 1", "flag > 0"} {
		if got, err := tbl.KNNSlice(ctx, []float32{0, 0}, 2, vec.WithFilter(f)); err == nil {
			t.Errorf("refused predicate %q: got %v, want an error", f, got)
		}
	}
}
