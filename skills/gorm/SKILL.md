---
name: gorm
description: Use when using gorm.io/gorm with gosqlite — the gosqlite.org/gorm dialector, a CGo-free drop-in for glebarez/sqlite and gorm.io/driver/sqlite, shipped as its own module.
---

# gorm with gosqlite

`gosqlite.org/gorm` is a `gorm.Dialector` — a drop-in for `glebarez/sqlite` and `gorm.io/driver/sqlite`. It is its **own module** (`go get gosqlite.org/gorm`); the gosqlite core does not depend on gorm.

```go
import (
	"gorm.io/gorm"
	sqlite "gosqlite.org/gorm" // package is `sqlite` — drop-in for glebarez/sqlite + gorm.io/driver/sqlite
)

db, _ := gorm.Open(sqlite.Open("file:my.db?_pragma=foreign_keys(1)"), &gorm.Config{})
```

The package name is `sqlite`, so existing glebarez / go-gorm call sites compile unchanged: `sqlite.Open(dsn)` and `sqlite.New(Config{...})` both exist.

For the modern typed config, also import the root `gosqlite.org` (also `package sqlite`) and alias the dialector `sqlitegorm`:

```go
import (
	sqlite "gosqlite.org"
	sqlitegorm "gosqlite.org/gorm"
)

db, _ := sqlitegorm.OpenConfig(sqlite.Config{Path: "my.db", Pragmas: sqlite.RecommendedPragmas()})
```

## Good to know

- **`OpenConfig` returns a `*sqlitegorm.DB`** that embeds `*gorm.DB`; `defer db.Close()` drains the pool — no separate `*sql.DB` teardown.
- **No encryption via the dialector** — for an encrypted database with an ORM, use [LiteORM](https://liteorm.org) (built on this driver), which integrates `vfs/crypto` itself.
- **Error translation** needs `&gorm.Config{TranslateError: true}`: the dialector then maps unique / primary-key violations to `gorm.ErrDuplicatedKey` and foreign-key violations to `gorm.ErrForeignKeyViolated`. Without it gorm returns the raw driver error.
- **In-memory:** `sqlitegorm.OpenInMemory()` is one fresh database shared by every connection in the pool (a uniquely named shared-cache database); `sqlitegorm.Open(":memory:")` gives each pooled connection its own empty one. Either is gone once the pool closes its last connection.
- **`OpenConfig` owns `Config.VFSCloser`:** it closes it on an error return, and `db.Close()` closes it after the pool.
- **`time.Time` columns**: the dialector injects `_texttotime=1` so `DATE` / `DATETIME` / `TIMESTAMP` scan back as `time.Time`; opt out with `_texttotime=0` in the DSN.
- **ext/ virtual tables** (`csv`, `lines`, `closure`, `bloom`, `spellfix1`, …) work through gorm: register the module on the pool, pin it with `sqlDB.SetMaxOpenConns(1)`, create the vtab with `db.Exec` (AutoMigrate can't emit `CREATE VIRTUAL TABLE`), then read with `db.Raw` / `db.Table(...).Scan`. See [`gorm/examples/ext-vtabs`](../../gorm/examples/ext-vtabs/main.go).

## Migrations

- `DropColumn` is SQLite's own `ALTER TABLE DROP COLUMN` (rows, indexes, triggers kept); SQLite refuses it, naming the reason, for a primary key, a UNIQUE column, or one a foreign key, CHECK, generated column, expression/partial index, trigger or view uses.
- `AlterColumn` / `CreateConstraint` / `DropConstraint` rebuild the table in one transaction on one connection, keeping every column's rows, `STRICT` / `WITHOUT ROWID`, indexes and triggers, with foreign keys off and `PRAGMA foreign_key_check` after.
- Inside a transaction SQLite ignores `PRAGMA foreign_keys`, so a rebuild of a referenced table there (with foreign keys on) fails with `sqlitegorm.ErrRebuildInTransaction`; migrate outside the transaction. `DropTable` of a parent in such a transaction runs the children's `ON DELETE` actions.
- `db.Migrator().(sqlitegorm.Migrator).RunWithoutForeignKey(func(tx *gorm.DB) error { ... })` runs the callback with enforcement off on one connection; send every statement through `tx`.

Runnable demos: [`gorm/examples/`](../../gorm/examples/) (getting-started, from-glebarez, vfs, ext-scalars, ext-vtabs, vec, fts).
