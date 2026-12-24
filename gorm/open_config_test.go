package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	sqlite "gosqlite.org"
	sqlitegorm "gosqlite.org/gorm"
)

type row struct {
	ID   uint   `gorm:"primaryKey"`
	Body string `gorm:"not null"`
}

func TestOpenConfig_Plain(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlitegorm.OpenConfig(sqlite.Config{
		Path: filepath.Join(dir, "plain.db"),
	})
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.AutoMigrate(&row{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	if err := db.Create(&row{Body: "hi"}).Error; err != nil {
		t.Fatalf("Create: %v", err)
	}
	var got row
	if err := db.First(&got).Error; err != nil {
		t.Fatalf("First: %v", err)
	}
	if got.Body != "hi" {
		t.Errorf("Body=%q, want \"hi\"", got.Body)
	}
}

func TestOpenConfig_RecommendedPragmas(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlitegorm.OpenConfig(sqlite.Config{
		Path:    filepath.Join(dir, "wal.db"),
		Pragmas: sqlite.RecommendedPragmas(),
	})
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var mode string
	if err := db.Raw(`PRAGMA journal_mode`).Scan(&mode).Error; err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Errorf("journal_mode=%q, want \"wal\"", mode)
	}
}

// TestOpenConfig_PragmasPropagateAcrossPool — gorm version of the
// per-connection PRAGMA propagation guarantee. With pragmas riding
// via DSN `_pragma=` URL flags, every conn the gorm pool opens
// should report the configured values.
func TestOpenConfig_PragmasPropagateAcrossPool(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlitegorm.OpenConfig(sqlite.Config{
		Path:         filepath.Join(dir, "pool-pragmas.db"),
		Pragmas:      sqlite.RecommendedPragmas(),
		MaxOpenConns: 2,
	})
	if err != nil {
		t.Fatalf("OpenConfig: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sqlDB, err := db.DB.DB()
	if err != nil {
		t.Fatalf("get *sql.DB: %v", err)
	}
	ctx := context.Background()
	conns := make([]*sql.Conn, 2)
	for i := range conns {
		c, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn[%d]: %v", i, err)
		}
		conns[i] = c
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i, c := range conns {
		var fk int
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatalf("conn[%d] foreign_keys: %v", i, err)
		}
		if fk != 1 {
			t.Errorf("conn[%d] foreign_keys=%d, want 1 (pragmas should propagate)", i, fk)
		}
	}
}

func TestOpenConfig_Errors(t *testing.T) {
	cases := []struct {
		name string
		cfg  sqlite.Config
		want string
	}{
		{"missing path", sqlite.Config{}, "Path is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sqlitegorm.OpenConfig(tc.cfg)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestOpenConfig_BackwardCompat(t *testing.T) {
	// The legacy Open(dsn) entry must continue to round-trip rows —
	// gorm users on the old API shouldn't have to migrate to keep
	// CRUD working.
	dir := t.TempDir()
	dsn := "file:" + filepath.Join(dir, "compat.db")
	d := sqlitegorm.Open(dsn)
	if d == nil {
		t.Fatal("legacy sqlitegorm.Open(dsn) returned nil dialector")
	}
	gormDB, err := gorm.Open(d, &gorm.Config{})
	if err != nil {
		t.Fatalf("gorm.Open(legacy dialector): %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := gormDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := gormDB.AutoMigrate(&row{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	if err := gormDB.Create(&row{Body: "legacy"}).Error; err != nil {
		t.Fatalf("Create via legacy: %v", err)
	}
	var got row
	if err := gormDB.First(&got).Error; err != nil {
		t.Fatalf("First via legacy: %v", err)
	}
	if got.Body != "legacy" {
		t.Errorf("Body=%q, want \"legacy\"", got.Body)
	}
}

// TestOpenConfig_VariadicGormConfig pins all three call shapes:
// no gormCfg, explicit nil, explicit &gorm.Config{}. Each should
// produce a working *DB.
func TestOpenConfig_VariadicGormConfig(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		open func(path string) (*sqlitegorm.DB, error)
	}{
		{"no arg", func(p string) (*sqlitegorm.DB, error) {
			return sqlitegorm.OpenConfig(sqlite.Config{Path: p})
		}},
		{"explicit nil", func(p string) (*sqlitegorm.DB, error) {
			return sqlitegorm.OpenConfig(sqlite.Config{Path: p}, nil)
		}},
		{"empty struct", func(p string) (*sqlitegorm.DB, error) {
			return sqlitegorm.OpenConfig(sqlite.Config{Path: p}, &gorm.Config{})
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("variadic%d.db", i))
			db, err := tc.open(path)
			if err != nil {
				t.Fatalf("OpenConfig: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.AutoMigrate(&row{}); err != nil {
				t.Fatalf("AutoMigrate: %v", err)
			}
		})
	}
}

// TestOpenConfig_NilSafe pins the zero-value safety guard on the gorm
// DB wrapper so accidental `var db *sqlitegorm.DB; db.Close()` doesn't
// panic.
func TestOpenConfig_NilSafe(t *testing.T) {
	var db *sqlitegorm.DB
	if err := db.Close(); err != nil {
		t.Errorf("nil receiver Close: %v", err)
	}
}

// TestOpenConfig_URIParamsChecked: OpenConfig refuses the URIParams that
// sqlite.Open refuses, rather than rendering an ambiguous DSN (mode=rwc&mode=ro).
func TestOpenConfig_URIParamsChecked(t *testing.T) {
	for name, cfg := range map[string]sqlite.Config{
		"field key":      {URIParams: url.Values{"mode": {"ro"}}, Mode: sqlite.ModeReadWriteCreate},
		"txlock":         {URIParams: url.Values{sqlite.FlagTxLock: {"deferred"}}, TxLock: "immediate"},
		"pragma overlap": {URIParams: url.Values{sqlite.FlagPragma: {"busy_timeout(1)"}}, Pragmas: sqlite.Pragmas{BusyTimeout: time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.Path = filepath.Join(t.TempDir(), "x.db")
			db, err := sqlitegorm.OpenConfig(cfg)
			if err == nil {
				db.Close()
				t.Fatal("OpenConfig accepted a URIParams entry sqlite.Open refuses")
			}
			// Returned as sqlite.Config.Validate reports it, with no second
			// package prefix in front.
			if want := cfg.Validate(); want == nil || err.Error() != want.Error() {
				t.Fatalf("err = %v, want Config.Validate's %v", err, want)
			}
		})
	}
}

// TestOpenConfig_InvalidPragmaMatchable: an invalid pragma fails with an error
// that matches sqlite.ErrInvalidPragma.
func TestOpenConfig_InvalidPragmaMatchable(t *testing.T) {
	db, err := sqlitegorm.OpenConfig(sqlite.Config{
		Path:    filepath.Join(t.TempDir(), "x.db"),
		Pragmas: sqlite.Pragmas{Synchronous: "bogus"},
	})
	if err == nil {
		db.Close()
		t.Fatal("OpenConfig accepted an invalid pragma")
	}
	if !errors.Is(err, sqlite.ErrInvalidPragma) {
		t.Fatalf("err = %v, want one matching ErrInvalidPragma", err)
	}
}

// countingCloser counts its Close calls.
type countingCloser struct{ n int }

func (c *countingCloser) Close() error { c.n++; return nil }

// OpenConfig owns Config.VFSCloser the way sqlite.Open does: DB.Close closes it
// after the pool, and every error return closes it.
func TestOpenConfig_VFSCloser(t *testing.T) {
	t.Run("ClosedByClose", func(t *testing.T) {
		c := &countingCloser{}
		db, err := sqlitegorm.OpenConfig(sqlite.Config{Path: filepath.Join(t.TempDir(), "v.db"), VFSCloser: c})
		if err != nil {
			t.Fatal(err)
		}
		if c.n != 0 {
			t.Fatalf("VFSCloser closed %d times before Close", c.n)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if c.n != 1 {
			t.Fatalf("VFSCloser closed %d times by Close, want 1", c.n)
		}
	})
	for _, tc := range []struct {
		name string
		cfg  sqlite.Config
	}{
		{"MissingPath", sqlite.Config{}},
		{"InvalidPragma", sqlite.Config{Path: "x.db", Pragmas: sqlite.Pragmas{Synchronous: "bogus"}}},
		{"FirstConnectionFails", sqlite.Config{Path: filepath.Join("/nonexistent-dir-for-gorm-test", "v.db")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &countingCloser{}
			tc.cfg.VFSCloser = c
			if _, err := sqlitegorm.OpenConfig(tc.cfg); err == nil {
				t.Fatal("OpenConfig succeeded; want an error")
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times on the error return, want 1", c.n)
			}
		})
	}
}
