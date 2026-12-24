package fts_test

import (
	"context"
	"database/sql"
	"testing"

	"gosqlite.org/fts"
)

// newExternal creates a source table src(id, body) holding rows, and an
// external-content index over it with no sync triggers, built by Rebuild.
func newExternal(t *testing.T, db *sql.DB, rows map[int64]string) *fts.Index[int64, string] {
	t.Helper()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE src(id INTEGER PRIMARY KEY, body TEXT)"); err != nil {
		t.Fatal(err)
	}
	for id, body := range rows {
		if _, err := db.ExecContext(ctx, "INSERT INTO src VALUES (?, ?)", id, body); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := fts.New[int64, string](ctx, db, "src_fts", fts.Options{
		Columns:  []string{"body"},
		External: &fts.External{ContentTable: "src", ContentRowid: "id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	return idx
}

func searchKeys(t *testing.T, idx *fts.Index[int64, string], term string) []int64 {
	t.Helper()
	hits, err := idx.SearchSlice(context.Background(), fts.Term(term))
	if err != nil {
		t.Fatalf("Search %q: %v", term, err)
	}
	return keysOf(hits)
}

// TestExternal_DeleteAfterSourceGone pins both halves of an external-content
// Delete that runs after its source row is gone: the entry it leaves behind is
// reported by IntegrityCheck (which used to check the index's internal
// structure only, and returned nil), and DeleteValues with the old values
// removes it.
func TestExternal_DeleteAfterSourceGone(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx := newExternal(t, db, map[int64]string{1: "apple pie", 2: "apple tart"})

	if _, err := db.ExecContext(ctx, "DELETE FROM src WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := idx.Delete(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := idx.IntegrityCheck(ctx); err == nil {
		t.Fatal("IntegrityCheck = nil, want it to report the entry Delete left behind")
	}
	if _, err := idx.SearchSlice(ctx, fts.Term("apple")); err == nil {
		t.Error("Search over the orphaned entry: err = nil, want SQLITE_CORRUPT_VTAB")
	}

	if err := idx.DeleteValues(ctx, fts.Attr[int64, string]{Key: 1, Value: "apple pie"}); err != nil {
		t.Fatalf("DeleteValues: %v", err)
	}
	if err := idx.IntegrityCheck(ctx); err != nil {
		t.Errorf("IntegrityCheck after DeleteValues: %v", err)
	}
	if got := searchKeys(t, idx, "apple"); len(got) != 1 || got[0] != 2 {
		t.Errorf("Search apple = %v, want [2]", got)
	}
}

// TestExternal_ReindexChangedRow re-indexes a source row that has already
// changed: Insert alone leaves the old tokens, which IntegrityCheck reports;
// DeleteValues with the old values first keeps the index exact.
func TestExternal_ReindexChangedRow(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx := newExternal(t, db, map[int64]string{1: "apple pie"})

	if _, err := db.ExecContext(ctx, "UPDATE src SET body = 'banana split' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: "banana split"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.IntegrityCheck(ctx); err == nil {
		t.Fatal("IntegrityCheck = nil after a replacing Insert left stale tokens")
	}

	// Start over, the documented way.
	if err := idx.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE src SET body = 'cherry cake' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := idx.DeleteValues(ctx, fts.Attr[int64, string]{Key: 1, Value: "banana split"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: "cherry cake"}); err != nil {
		t.Fatal(err)
	}
	if err := idx.IntegrityCheck(ctx); err != nil {
		t.Errorf("IntegrityCheck: %v", err)
	}
	if got := searchKeys(t, idx, "banana"); len(got) != 0 {
		t.Errorf("Search banana = %v, want none", got)
	}
	if got := searchKeys(t, idx, "cherry"); len(got) != 1 || got[0] != 1 {
		t.Errorf("Search cherry = %v, want [1]", got)
	}
}

// TestContentless_ReindexWithDeleteValues: a plain contentless index can't
// replace an entry on Insert, and refuses Delete; DeleteValues removes it.
func TestContentless_ReindexWithDeleteValues(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx, err := fts.New[int64, string](ctx, db, "log_fts", fts.Options{
		Columns:     []string{"msg", "tag"},
		Contentless: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	old := fts.Attr[int64, string]{Key: 7, Value: "apple pie", Extras: map[string]any{"tag": "dessert"}}
	if err := idx.Insert(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := idx.Delete(ctx, 7); err == nil {
		t.Error("Delete on a contentless index: err = nil, want FTS5's refusal")
	}
	if err := idx.DeleteValues(ctx, old); err != nil {
		t.Fatalf("DeleteValues: %v", err)
	}
	if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 7, Value: "banana", Extras: map[string]any{"tag": "fruit"}}); err != nil {
		t.Fatal(err)
	}
	for term, want := range map[string]int{"apple": 0, "dessert": 0, "banana": 1, "fruit": 1} {
		if got := searchKeys(t, idx, term); len(got) != want {
			t.Errorf("Search %q = %v, want %d hit(s)", term, got, want)
		}
	}
	if err := idx.IntegrityCheck(ctx); err != nil {
		t.Errorf("IntegrityCheck: %v", err)
	}
}

// TestDeleteValues_RefusedOnOrdinaryIndex: FTS5 refuses the 'delete' command on
// an index that stores its own content, and DeleteValues reports it.
func TestDeleteValues_RefusedOnOrdinaryIndex(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx := newIdx(t, db, fts.Options{})
	if err := idx.Insert(ctx, fixtureCorpus...); err != nil {
		t.Fatal(err)
	}
	if err := idx.DeleteValues(ctx, fixtureCorpus[0]); err == nil {
		t.Error("DeleteValues on an ordinary index: err = nil, want an error")
	}
	if got := searchKeys(t, idx, "fox"); len(got) != 1 {
		t.Errorf("Search fox = %v after a refused DeleteValues, want [1]", got)
	}
}

// TestObservable_DeleteValuesRecorded: the wrapper records DeleteValues as a
// delete.
func TestObservable_DeleteValuesRecorded(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	inner, err := fts.New[int64, string](ctx, db, "log_fts", fts.Options{Contentless: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := &stubRecorder{}
	idx := fts.Wrap(inner, fts.WithRecorder(rec))
	a := fts.Attr[int64, string]{Key: 1, Value: "alpha"}
	if err := idx.Insert(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := idx.DeleteValues(ctx, a); err != nil {
		t.Fatal(err)
	}
	if n := rec.deletes.Load(); n != 1 {
		t.Errorf("OnDelete fired %d times, want 1", n)
	}
}

// TestInsert_ReplaceByIndexKind pins where Insert's replace of an indexed key
// works: on a contentless index with ContentlessDelete the old tokens go, on a
// plain contentless index they stay and keep matching, as the Insert doc says.
func TestInsert_ReplaceByIndexKind(t *testing.T) {
	for _, tc := range []struct {
		name      string
		opts      fts.Options
		oldRemain bool
	}{
		{"ordinary", fts.Options{}, false},
		{"contentless_delete", fts.Options{Contentless: true, ContentlessDelete: true}, false},
		{"contentless", fts.Options{Contentless: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			ctx := context.Background()
			idx := newIdx(t, db, tc.opts)
			if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: "apple"}); err != nil {
				t.Fatal(err)
			}
			if err := idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: "banana"}); err != nil {
				t.Fatal(err)
			}
			if got := searchKeys(t, idx, "banana"); len(got) != 1 {
				t.Errorf("Search banana = %v, want [1]", got)
			}
			if got := searchKeys(t, idx, "apple"); (len(got) == 1) != tc.oldRemain {
				t.Errorf("Search apple = %v; old tokens remain = %v, want %v", got, len(got) == 1, tc.oldRemain)
			}
		})
	}
}

// TestExternal_IntegrityCheckUnindexedRow: with rank = 1 the check also fails a
// content row the index never received, as the IntegrityCheck doc says.
func TestExternal_IntegrityCheckUnindexedRow(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	idx := newExternal(t, db, map[int64]string{1: "apple pie"})
	if _, err := db.ExecContext(ctx, "INSERT INTO src VALUES (2, 'banana')"); err != nil {
		t.Fatal(err)
	}
	if err := idx.IntegrityCheck(ctx); err == nil {
		t.Error("IntegrityCheck = nil with a content row that was never indexed")
	}
}
