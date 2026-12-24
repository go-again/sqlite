package vec_test

import (
	"context"
	"errors"
	"testing"

	"gosqlite.org/vec"
)

func TestKeyed_StringKeys(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tbl, err := vec.CreateKeyed[string](ctx, db, "items", 4, vec.Options{})
	if err != nil {
		t.Fatalf("CreateKeyed[string]: %v", err)
	}
	if tbl.KeyColumn() != "id" {
		t.Errorf("KeyColumn() = %q, want id", tbl.KeyColumn())
	}
	if err := tbl.BatchInsert(ctx, []vec.KeyedRow[string]{
		{Key: "alpha", Embedding: []float32{1, 0, 0, 0}},
		{Key: "beta", Embedding: []float32{0, 1, 0, 0}},
	}); err != nil {
		t.Fatalf("BatchInsert: %v", err)
	}

	matches, err := tbl.KNNSlice(ctx, []float32{1, 0, 0, 0}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 2 || matches[0].Key != "alpha" {
		t.Fatalf("KNN = %+v, want alpha first", matches)
	}
	if matches[0].Distance != 0 {
		t.Errorf("self-match distance = %v, want 0", matches[0].Distance)
	}

	// Update moves beta onto the query vector; Delete removes alpha.
	if err := tbl.Update(ctx, "beta", []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := tbl.Delete(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	matches, err = tbl.KNNSlice(ctx, []float32{1, 0, 0, 0}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0].Key != "beta" {
		t.Errorf("after update+delete = %+v, want only beta", matches)
	}
}

func TestKeyed_Int64Keys(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tbl, err := vec.CreateKeyed[int64](ctx, db, "ints", 4, vec.Options{})
	if err != nil {
		t.Fatalf("CreateKeyed[int64]: %v", err)
	}
	if err := tbl.Insert(ctx, 42, []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	matches, err := tbl.KNNSlice(ctx, []float32{1, 0, 0, 0}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0].Key != 42 {
		t.Errorf("KNN = %+v, want key 42", matches)
	}
}

func TestKeyed_CustomColumnFilterAndExists(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tbl, err := vec.CreateKeyed[string](ctx, db, "k", 4, vec.Options{}, vec.WithKeyColumn("uuid"))
	if err != nil {
		t.Fatalf("CreateKeyed with custom key column: %v", err)
	}
	if tbl.KeyColumn() != "uuid" {
		t.Errorf("KeyColumn() = %q, want uuid", tbl.KeyColumn())
	}
	if err := tbl.BatchInsert(ctx, []vec.KeyedRow[string]{
		{Key: "u-1", Embedding: []float32{1, 0, 0, 0}},
		{Key: "u-2", Embedding: []float32{1, 0, 0, 0}},
		{Key: "u-3", Embedding: []float32{0, 1, 0, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	// Filter on the (custom) key column alongside the MATCH. vec0 takes an IN
	// list of two or more keys (a one-value IN becomes =, which it refuses).
	matches, err := tbl.KNNSlice(ctx, []float32{1, 0, 0, 0}, 5, vec.WithFilter("uuid IN (?, ?)", "u-1", "u-3"))
	if err != nil {
		t.Fatalf("filtered KNN: %v", err)
	}
	if len(matches) != 2 || matches[0].Key != "u-1" || matches[1].Key != "u-3" {
		t.Errorf("filtered = %+v, want u-1 then u-3", matches)
	}

	// Second create wraps ErrAlreadyExists.
	if _, err := vec.CreateKeyed[string](ctx, db, "k", 4, vec.Options{}, vec.WithKeyColumn("uuid")); !errors.Is(err, vec.ErrAlreadyExists) {
		t.Errorf("second CreateKeyed err = %v, want ErrAlreadyExists", err)
	}
}

// TestKeyed_FilterAppliedBeforeTopK: a filter on the key column used to be
// emitted with "k = N", so vec0 picked the k nearest rows first and the filter
// then dropped them: a row that exists came back as no result. The filter now
// goes with LIMIT, so vec0 either applies it during the search or refuses it.
func TestKeyed_FilterAppliedBeforeTopK(t *testing.T) {
	ctx := context.Background()
	t.Run("string", func(t *testing.T) {
		db := openDB(t)
		tbl, err := vec.CreateKeyed[string](ctx, db, "k", 2, vec.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for i, key := range []string{"a", "b", "c", "d", "far"} {
			if err := tbl.Insert(ctx, key, []float32{float32(i) * 0.1, 0}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tbl.Update(ctx, "far", []float32{9, 9}); err != nil {
			t.Fatal(err)
		}
		got, err := tbl.KNNSlice(ctx, []float32{0, 0}, 2, vec.WithFilter("id IN (?, ?)", "far", "a"))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Key != "a" || got[1].Key != "far" {
			t.Errorf("KNN filtered to {a, far} = %+v, want [a far]", got)
		}
		// A sqlite-vec quirk the WithFilter doc warns about: on a text key, an
		// IN list naming a key that isn't stored matches nothing at all.
		if got, err := tbl.KNNSlice(ctx, []float32{0, 0}, 2, vec.WithFilter("id IN (?, ?)", "far", "missing")); err != nil || len(got) != 0 {
			t.Errorf("IN with a missing text key = %+v, %v; the quirk changed, update the WithFilter doc", got, err)
		}
		if got, err := tbl.KNNSlice(ctx, []float32{0, 0}, 2, vec.WithFilter("id = ?", "far")); err == nil {
			t.Errorf("KNN with a key equality = %+v, want vec0's refusal, not a post-filtered result", got)
		}
	})
	t.Run("int64", func(t *testing.T) {
		db := openDB(t)
		tbl, err := vec.CreateKeyed[int64](ctx, db, "k", 2, vec.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range int64(5) {
			if err := tbl.Insert(ctx, i+1, []float32{float32(i) * 0.1, 0}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := tbl.KNNSlice(ctx, []float32{0, 0}, 2, vec.WithFilter("id IN (?, ?, ?)", int64(5), int64(4), int64(99)))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Key != 4 || got[1].Key != 5 {
			t.Errorf("KNN filtered to {4, 5, 99} = %+v, want [4 5]", got)
		}
	})
}
