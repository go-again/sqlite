package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	sqlite "gosqlite.org"
	sqlitegorm "gosqlite.org/gorm"
	"gosqlite.org/vfs/memdb"
)

func openForClose(t *testing.T) *sqlitegorm.DB {
	t.Helper()
	db, err := sqlitegorm.OpenConfig(sqlite.Config{Path: filepath.Join(t.TempDir(), "close.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestUseAfterClose: gorm calls on a closed DB report database/sql's closed
// error, and Close stays idempotent.
func TestUseAfterClose(t *testing.T) {
	db := openForClose(t)
	if err := db.AutoMigrate(&row{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	var got row
	var n int
	for name, err := range map[string]error{
		"First":  db.First(&got).Error,
		"Create": db.Create(&row{Body: "x"}).Error,
		"Exec":   db.Exec(`SELECT 1`).Error,
		"Raw":    db.Raw(`SELECT 1`).Scan(&n).Error,
	} {
		if err == nil || !strings.Contains(err.Error(), "sql: database is closed") {
			t.Errorf("%s after Close = %v, want \"sql: database is closed\"", name, err)
		}
	}
}

// TestCloseConcurrent: any number of goroutines may Close, through the handle
// or copies of it, and no Close returns before the pool's connections are
// closed — the VFS under them, which refuses to close while one is open, tells.
func TestCloseConcurrent(t *testing.T) {
	name, fs, err := memdb.New(memdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const conns = 16 // idle ones, so that closing the pool takes a while
	db, err := sqlitegorm.OpenConfig(sqlite.Config{Path: "/close.db", VFS: name, MaxIdleConns: conns})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	pool, err := db.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	var held []*sql.Conn
	for range conns {
		c, err := pool.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for _, c := range held {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}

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
			if err := fs.Close(); err != nil {
				t.Errorf("Close returned before the pool was closed: %v", err)
			}
		})
	}
	wg.Wait()
	if err := db.Exec(`SELECT 1`).Error; err == nil {
		t.Error("the pool is still open")
	}
}

// TestCloseWithoutOpenConfig: a DB value that did not come from OpenConfig
// closes too.
func TestCloseWithoutOpenConfig(t *testing.T) {
	if err := (&sqlitegorm.DB{}).Close(); err != nil {
		t.Errorf("zero DB Close: %v", err)
	}
	db := &sqlitegorm.DB{DB: openForClose(t).DB}
	for range 2 {
		if err := db.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
}
