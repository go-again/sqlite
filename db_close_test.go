package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite "gosqlite.org"
)

// slowCloser counts Close calls and the ones that succeeded. It fails while
// refuse is set, and takes long enough that concurrent callers overlap.
type slowCloser struct {
	refuse       atomic.Bool
	calls, wins  atomic.Int32
	errWhenInUse error
}

func (c *slowCloser) Close() error {
	c.calls.Add(1)
	time.Sleep(5 * time.Millisecond)
	if c.refuse.Load() {
		return c.errWhenInUse
	}
	c.wins.Add(1)
	return nil
}

func openForClose(t *testing.T, c *slowCloser) *sqlite.DB {
	t.Helper()
	cfg := sqlite.Config{Path: filepath.Join(t.TempDir(), "close.db")}
	if c != nil {
		cfg.VFSCloser = c
	}
	db, err := sqlite.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestUseAfterCloseReturnsError: a closed DB reports database/sql's own closed
// error from every method, promoted or its own.
func TestUseAfterCloseReturnsError(t *testing.T) {
	db := openForClose(t, nil)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, use := range map[string]func() error{
		"Ping": db.Ping,
		"Exec": func() error { _, err := db.Exec(`SELECT 1`); return err },
		"Query": func() error {
			rows, err := db.Query(`SELECT 1`)
			if err != nil {
				return err
			}
			defer rows.Close()
			return rows.Err()
		},
		"Begin": func() error {
			tx, err := db.Begin()
			if err != nil {
				return err
			}
			return tx.Rollback()
		},
		"PinConn": func() error {
			_, release, err := db.PinConn(ctx)
			if err != nil {
				return err
			}
			return release()
		},
		"IncrementalVacuum": func() error { return db.IncrementalVacuum(ctx, 0) },
		"SetAutoVacuum":     func() error { return db.SetAutoVacuum(ctx, sqlite.AutoVacuumNone) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := use(); err == nil || !strings.Contains(err.Error(), "sql: database is closed") {
				t.Errorf("after Close = %v, want \"sql: database is closed\"", err)
			}
		})
	}
}

// TestCloseConcurrent: any number of goroutines may Close, through the handle
// or copies of it; the VFS closes once, and no Close returns before it has.
func TestCloseConcurrent(t *testing.T) {
	c := &slowCloser{}
	db := openForClose(t, c)
	cp := *db
	var wg sync.WaitGroup
	for i := range 32 {
		h := db
		if i%2 == 1 {
			h = &cp
		}
		wg.Go(func() {
			if err := h.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			if c.wins.Load() != 1 {
				t.Error("Close returned before the VFS was closed")
			}
		})
	}
	wg.Wait()
	if n := c.calls.Load(); n != 1 {
		t.Errorf("VFSCloser closed %d times, want 1", n)
	}
}

// TestCloseCopy: a copy of the struct shares the pool and the VFS, so closing
// both closes the VFS once.
func TestCloseCopy(t *testing.T) {
	c := &slowCloser{}
	db := openForClose(t, c)
	cp := *db
	if err := cp.Close(); err != nil {
		t.Fatalf("copy Close: %v", err)
	}
	if err := db.Ping(); err == nil {
		t.Error("the original is still open after closing its copy")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("original Close: %v", err)
	}
	if n := c.calls.Load(); n != 1 {
		t.Errorf("VFSCloser closed %d times, want 1", n)
	}
}

// TestCloseRetriesVFSThroughCopy: a VFS that refused to close is kept for a
// later Close, whichever copy makes it.
func TestCloseRetriesVFSThroughCopy(t *testing.T) {
	c := &slowCloser{errWhenInUse: errors.New("in use")}
	c.refuse.Store(true)
	db := openForClose(t, c)
	cp := *db
	if err := cp.Close(); !errors.Is(err, c.errWhenInUse) {
		t.Fatalf("Close with the VFS in use = %v, want %v", err, c.errWhenInUse)
	}
	c.refuse.Store(false)
	for _, h := range []*sqlite.DB{db, &cp} {
		if err := h.Close(); err != nil {
			t.Fatalf("Close once the VFS is free: %v", err)
		}
	}
	if n := c.calls.Load(); n != 2 {
		t.Errorf("VFSCloser called %d times, want 2 (one refused, one closed)", n)
	}
}

// TestCloseWithoutOpen: a DB value that did not come from Open closes too.
func TestCloseWithoutOpen(t *testing.T) {
	if err := (&sqlite.DB{}).Close(); err != nil {
		t.Errorf("zero DB Close: %v", err)
	}
	db := &sqlite.DB{DB: openForClose(t, nil).DB}
	for range 2 {
		if err := db.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
	if err := db.Ping(); err == nil {
		t.Error("the pool is still open")
	}
}
