package vec_test

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"

	"gosqlite.org/vec"
)

// Regression: Update on an Int8 or Bit table reads the row before it writes
// it, in a deferred transaction. Under concurrent writers in WAL mode the
// upgrade to a write failed with SQLITE_BUSY at once instead of waiting out
// the busy timeout. It now begins IMMEDIATE.
func TestUpdate_QuantizedConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	db, err := sql.Open("sqlite3", path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	ctx := t.Context()
	tbl, err := vec.Create(ctx, db, "docs", 4, vec.Options{Encoding: vec.Int8})
	if err != nil {
		t.Fatal(err)
	}
	const writers = 4
	for i := range writers {
		if err := tbl.Insert(ctx, int64(i+1), []float32{0.1, 0.2, 0.3, 0.4}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Add(1)
		go func(rowid int64) {
			defer wg.Done()
			for j := range 25 {
				f := float32(j) / 25
				if err := tbl.Update(ctx, rowid, []float32{f, -f, f, -f}); err != nil {
					errs <- err
					return
				}
			}
		}(int64(i + 1))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent Update: %v", err)
	}
}
