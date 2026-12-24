package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"gorm.io/gorm"

	rootsqlite "gosqlite.org"
)

// DB wraps *gorm.DB so the caller can `defer db.Close()` without reaching for
// the underlying *sql.DB. The embedded *gorm.DB means every gorm method works
// unchanged:
//
//	db, err := sqlitegorm.OpenConfig(sqlite.Config{Path: "x.db"})
//	if err != nil { ... }
//	defer db.Close()
//
//	db.AutoMigrate(&Model{})  // *gorm.DB methods
//	db.Use(myPlugin)          // gorm plugins compose normally
//
// The gorm dialector has no encryption path; for an encrypted database with an
// ORM, use LiteORM (https://liteorm.org), which is built on this driver.
type DB struct {
	*gorm.DB
	// closer is the state Close needs. A pointer, because callers copy a DB
	// by value and every copy closes the same pool and the same VFS.
	closer *dbCloser
}

type dbCloser struct {
	mu  sync.Mutex
	vfs io.Closer // from Config.VFSCloser; nil once closed, or if there is none
}

// OpenConfig is the modern Go-typed entry for gorm + SQLite. Takes the same
// [sqlite.Config] the root package exposes — one Config type for raw
// database/sql AND gorm.
//
// PRAGMAs ride in via DSN `_pragma=` URL flags (same encoding the root
// [sqlite.Open] uses), so every connection in gorm's pool gets the requested
// settings — not just the one [database/sql] happens to pick for the first
// Exec. A pre-registered VFS is routed via cfg.VFS.
//
// Like [sqlite.Open], OpenConfig owns cfg.VFSCloser from the moment it is
// called: it closes it on every error return, and the returned *DB closes it
// on Close, after the pool.
//
// Backward-compat: [Open] (taking a DSN string) and [New] (taking the
// gorm-style Config{DSN: ...}) both keep working unchanged. OpenConfig is the
// new, recommended path; it's strictly additive.
func OpenConfig(cfg rootsqlite.Config, gormCfg ...*gorm.Config) (*DB, error) {
	fail := func(err error) (*DB, error) {
		if cfg.VFSCloser != nil {
			_ = cfg.VFSCloser.Close()
		}
		return nil, err
	}
	if cfg.Path == "" {
		return fail(errors.New("sqlitegorm: Config.Path is required"))
	}
	// The checks sqlite.Open makes before it opens anything, so a Config that
	// Open refuses (a URIParams entry clashing with a field, say) is refused
	// here too rather than rendered into an ambiguous DSN.
	if err := cfg.Validate(); err != nil {
		return fail(err)
	}

	// Build the DSN through the root package so PRAGMAs ride via `_pragma=`
	// URL flags — applied per connection by the driver. cfg.VFS is honored.
	dsn := rootsqlite.BuildDSN(cfg)

	var resolved *gorm.Config
	if len(gormCfg) > 0 && gormCfg[0] != nil {
		resolved = gormCfg[0]
	} else {
		resolved = &gorm.Config{}
	}

	gormDB, err := gorm.Open(Open(dsn), resolved)
	if err != nil {
		// gorm.Open returns the DB it built along with the error; its pool
		// may already be open.
		if gormDB != nil {
			if sqlDB, _ := gormDB.DB(); sqlDB != nil {
				_ = sqlDB.Close()
			}
		}
		return fail(fmt.Errorf("sqlitegorm: gorm.Open: %w", err))
	}

	sqlDB, err := gormDB.DB()
	if err != nil {
		return fail(fmt.Errorf("sqlitegorm: get *sql.DB: %w", err))
	}

	if cfg.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}

	// Force the first connection so any PRAGMA error surfaces here rather than
	// during the caller's first query.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return fail(fmt.Errorf("sqlitegorm: open first connection: %w", err))
	}

	return &DB{DB: gormDB, closer: &dbCloser{vfs: cfg.VFSCloser}}, nil
}

// Close drains the gorm pool (which drains the *sql.DB) and then closes any
// [sqlite.Config.VFSCloser]. Idempotent once it has succeeded, and safe for
// concurrent use, also through copies of a DB that [OpenConfig] returned: each
// Close waits for one already in progress. A query made after Close returns
// database/sql's own error, "sql: database is closed".
//
// database/sql's Close does not wait for connections still in use, so while
// one is, the VFS may refuse to close (an error wrapping
// gosqlite.org/vfs.ErrInUse). Close then reports that error and keeps the VFS:
// finish with those connections and call Close again to release it.
func (d *DB) Close() error {
	if d == nil || d.DB == nil {
		return nil
	}
	c := d.closer
	if c == nil {
		// A DB the caller built themselves.
		c = &dbCloser{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	sqlDB, err := d.DB.DB()
	if err != nil {
		errs = append(errs, fmt.Errorf("sqlitegorm: get *sql.DB for Close: %w", err))
	} else if sqlDB != nil {
		if err := sqlDB.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlitegorm: close *sql.DB: %w", err))
		}
	}
	if c.vfs != nil {
		if err := c.vfs.Close(); err != nil {
			// Keep it, so a later Close can retry once the VFS is free.
			errs = append(errs, fmt.Errorf("sqlitegorm: close VFS: %w", err))
		} else {
			c.vfs = nil
		}
	}
	return errors.Join(errs...)
}
