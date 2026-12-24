---
title: gorm integration
description: The gosqlite.org/gorm dialector — a CGo-free drop-in for glebarez/sqlite and gorm.io/driver/sqlite, shipped as its own module.
sidebar:
  order: 4
---

# gorm

`gosqlite.org/gorm` is a `gorm.Dialector` — a drop-in for both `glebarez/sqlite` and the official `gorm.io/driver/sqlite`. It ships as its **own module**, so the gosqlite core stays free of `gorm.io/gorm`; add it with `go get gosqlite.org/gorm`.

```go
import (
	"gorm.io/gorm"
	sqlite "gosqlite.org/gorm"
)

db, _ := gorm.Open(sqlite.Open("file:my.db?_pragma=foreign_keys(1)"), &gorm.Config{})
```

`sqlite.Open(dsn)` and `sqlite.New(sqlite.Config{...})` are both provided so either upstream import path swaps in unchanged. For the modern typed entry, also import the root `gosqlite.org` (also `package sqlite`) and alias the dialector `sqlitegorm`:

```go
import (
	sqlite "gosqlite.org"
	sqlitegorm "gosqlite.org/gorm"
)

db, _ := sqlitegorm.OpenConfig(sqlite.Config{Path: "my.db", Pragmas: sqlite.RecommendedPragmas()})
```

See [Configuration](configuration.md); coverage matrix: [`dev/coverage/gorm.md`](../../dev/coverage/gorm.md).

`OpenConfig` owns `Config.VFSCloser` from the moment it is called: it closes it on every error return, and the returned `*DB` closes it on `Close`, after the pool.

## In-memory databases

`sqlitegorm.OpenInMemory()` gives a fresh in-memory database shared by every connection of the gorm pool, under a unique name, so two `OpenInMemory` dialectors never see each other's tables. `sqlitegorm.OpenShared(name)` is the named form, shared by every connection in the process that opens the same name. The data lives while a connection to it is open, so a pool tuned to close all its idle connections discards it with the last one. `sqlitegorm.Open(":memory:")` is different: each pooled connection gets a private, empty database of its own.

## Errors

gorm translates driver errors only when asked. Set `TranslateError: true` in `gorm.Config` to get `gorm.ErrDuplicatedKey` for a UNIQUE or PRIMARY KEY violation and `gorm.ErrForeignKeyViolated` for a foreign-key one:

```go
db, _ := gorm.Open(sqlitegorm.Open("app.db"), &gorm.Config{TranslateError: true})
```

## Migrations

- `DropColumn` uses SQLite's own `ALTER TABLE DROP COLUMN`, which keeps the table's rows, indexes, triggers and options, and drops the indexes the column is part of. SQLite refuses it, with an error naming the reason, when the column is a primary key, has a UNIQUE constraint, or is used by a foreign key, a CHECK constraint, a generated column, an expression or partial index, a trigger or a view.
- `AlterColumn`, `CreateConstraint` and `DropConstraint` (and `AutoMigrate` through them) rebuild the table by SQLite's documented procedure, in one transaction on one connection. Every column's rows are copied, and the table options (`STRICT`, `WITHOUT ROWID`), indexes and triggers are kept. Foreign-key enforcement is off for the rebuild and `PRAGMA foreign_key_check` runs after it, so dropping the old copy can't cascade into referencing rows.
- SQLite ignores `PRAGMA foreign_keys` inside a transaction. A rebuild of a referenced table inside a transaction with foreign keys on therefore fails with `ErrRebuildInTransaction` rather than lose rows; run the migration outside the transaction, or turn foreign keys off before beginning it. For the same reason, `DropTable` of a parent inside such a transaction runs the children's `ON DELETE` actions.
- `Migrator().RunWithoutForeignKey(func(tx *gorm.DB) error { ... })` runs the callback on one connection with enforcement off. Run every statement through `tx`: the pool may hand any other connection out with enforcement still on.

## Vector & full-text search in an ORM

For an ORM with **native** vector (sqlite-vec) and full-text (FTS5) search — declarative `vec:` / `fts:` tags, `AutoMigrate`-provisioned sidecars kept in sync on every write, and typed ranked results — use **[LiteORM](https://liteorm.org)**, the data layer built on gosqlite.

If you're staying on `gorm.io/gorm`, drive gosqlite's gorm-free [`vec`](vector-search.md) / [`fts`](full-text-search.md) primitives directly via `db.Exec` / `db.Raw` over the underlying `*sql.DB`.

Runnable: [`gorm/examples/getting-started/`](../../gorm/examples/getting-started/main.go) and [`gorm/examples/from-glebarez/`](../../gorm/examples/from-glebarez/main.go).
