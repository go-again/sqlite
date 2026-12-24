---
title: Configuration
description: Open shortcuts, the typed sqlite.Config, and typed pragma enums — structured setup with no DSN-string assembly.
sidebar:
  order: 2
---

# Configuration

The same `sqlite.Config` shape feeds both raw `database/sql` and gorm, so there's no per-layer duplication. Legacy DSN strings keep working — `Config` is an additive, type-safe alternative.

## Open shortcuts

Four constructors cover the cases most consumers want, each with a gorm-side helper of the same name. None needs a `Config` literal:

| Root | gorm | Equivalent to | Use case |
|---|---|---|---|
| `sqlite.OpenInMemory()` | `sqlitegorm.OpenInMemory()` | `Config{Path: sqlite.InMemory}` (root only) | Tests, REPLs, scratch DBs. The root one gives each pooled connection its own private database; the gorm one is a shared-cache database under a name unique to the call, shared by the whole gorm pool. |
| `sqlite.OpenWAL(path)` | `sqlitegorm.OpenWAL(path)` | `Config{Path: path, Pragmas: RecommendedPragmas()}` | Production preset — WAL + busy_timeout=5s + foreign_keys=on. |
| `sqlite.OpenReadOnly(path)` | `sqlitegorm.OpenReadOnly(path)` | `Config{Path: path, Mode: ModeReadOnly}` | Shipped seed DBs, replica reads. Refuses to create the file if missing; refuses writes. |
| `sqlite.OpenShared(name)` | `sqlitegorm.OpenShared(name)` | `Config{Path: name, Mode: ModeMemory, Cache: CacheShared}` | Multi-conn in-memory tests — every open against the same name sees the same rows, while a connection to it is open. |

```go
import sqlite "gosqlite.org"

db, _ := sqlite.OpenWAL("app.db")
defer db.Close() // db embeds *sql.DB — all database/sql methods work.
```

```go
import (
	"gorm.io/gorm"
	sqlitegorm "gosqlite.org/gorm"
)

db, _ := gorm.Open(sqlitegorm.OpenWAL("app.db"), &gorm.Config{})
```

`sqlite.InMemory` is the typed constant for `":memory:"` if you prefer the DSN form. A shared in-memory database lives only while some connection to it is open: once the last one closes (the `*DB` is closed, or the pool drops its idle connections under `SetMaxIdleConns(0)`, `SetConnMaxIdleTime` or `SetConnMaxLifetime`) its contents are gone. Keep the `*DB` open, and hold a `*sql.Conn` if the pool may close its idle ones. For a store that lives until you close it, and richer isolation, see [In-memory & embedded](in-memory.md).

## The typed Config

```go
import sqlite "gosqlite.org"

db, err := sqlite.Open(ctx, sqlite.Config{
	Path:         "myapp.db",
	Pragmas:      sqlite.RecommendedPragmas(), // WAL + busy_timeout=5s + foreign_keys
	MaxOpenConns: 8,
})
if err != nil { /* ... */ }
defer db.Close() // drains the *sql.DB pool
```

The context bounds the open and nothing after it: a context that is already done makes `Open` return before it creates anything, the first connection's ping runs under it, and canceling it once `Open` has returned does not affect the handle. `Open` adds no deadline of its own; the shortcuts (`OpenWAL`, `OpenInMemory`, `OpenReadOnly`, `OpenShared`) take no context and bound the open at five seconds.

For an encrypted database, the same `Config` flows through `crypto.Open` ([Encryption at rest](encryption.md)): `crypto.Open(ctx, sqlite.Config{Path: "myapp.db"}, crypto.Options{Key: key})`.

For gorm, the same `Config` via `sqlitegorm.OpenConfig`, which like `sqlite.Open` owns `Config.VFSCloser`: it closes it on an error, and `db.Close()` closes it after the pool.

```go
db, err := sqlitegorm.OpenConfig(sqlite.Config{
	Path:    "myapp.db",
	Pragmas: sqlite.RecommendedPragmas(),
})
defer db.Close()
db.AutoMigrate(&MyModel{}) // *gorm.DB methods, unchanged
```

The legacy DSN entries (`sql.Open("sqlite", "file:...")`, `sqlitegorm.Open(dsn)`, `sqlitegorm.New(Config{DSN: dsn})`) keep working unchanged. Runnable: [`examples/getting-started/config/`](../../examples/getting-started/config/main.go).

### Transaction locking mode

`Config.TxLock` sets the locking mode for transactions opened via `BeginTx` (the `_txlock` DSN flag): `"deferred"` (default), `"immediate"`, or `"exclusive"`. A `sql.TxOptions{ReadOnly: true}` transaction refuses any statement that writes with `SQLITE_READONLY`, and `BeginTx` refuses an isolation level above `sql.LevelSerializable`; see [Limits](../reference/limits.md). Reach for `"immediate"` on a **write-heavy concurrent WAL** workload: a DEFERRED transaction that reads then writes can fail to upgrade its snapshot with `SQLITE_BUSY_SNAPSHOT` (which `busy_timeout` does *not* retry), whereas IMMEDIATE takes the write lock at `BEGIN`, so writers queue cleanly on `busy_timeout` instead.

```go
db, _ := sqlite.Open(ctx, sqlite.Config{Path: "myapp.db", Pragmas: sqlite.RecommendedPragmas(), TxLock: "immediate"})
```

### Other driver parameters

`Config.URIParams` carries the [DSN flags](../reference/dsn-flags.md) `Config` has no field for (`_timezone`, `_time_format`, `_strict`, `immutable`, extra `_pragma` values, …). They are rendered into the DSN as written and validated by the driver when it opens a connection. `Open` rejects `mode`, `cache`, `vfs` and `_txlock` there (set the field instead), and any setting made twice: a pragma that `Config.Pragmas` also sets or that `URIParams` sets twice, any other key with more than one value, and `_loc` together with `_timezone` (two names for one setting). `Config.Validate` runs the same checks without opening; `sqlitegorm.OpenConfig` runs it too. `vault.Open` accepts fewer pragmas in `URIParams` and `Pragmas.Extra`; see [Pragmas in a vault](vault.md#pragmas-in-a-vault).

```go
db, _ := sqlite.Open(ctx, sqlite.Config{
	Path:      "myapp.db",
	Pragmas:   sqlite.RecommendedPragmas(),
	URIParams: url.Values{sqlite.FlagTimezone: {"Europe/Berlin"}, sqlite.FlagStrict: {"1"}},
})
```

## Typed pragma values

The `Pragmas` string-valued fields (`JournalMode`, `Synchronous`, `TempStore`) and `Config.Cache` accept typed string-derived enums — autocomplete-friendly and typo-proof:

```go
db, _ := sqlite.Open(ctx, sqlite.Config{
	Path: "app.db",
	Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL,
		Synchronous: sqlite.SynchronousNormal,
		TempStore:   sqlite.TempStoreMemory,
		BusyTimeout: 5 * time.Second,
		ForeignKeys: true,
	},
})
```

The constants live in the root package: `sqlite.JournalWAL` / `JournalDelete` / …, `sqlite.SynchronousNormal` / …, `sqlite.TempStoreMemory` / …, `sqlite.CacheShared` / `CachePrivate`. String literals (`JournalMode: "WAL"`) still compile — the typed forms are an additive type-safety win, not a breaking change. A misspelled literal does not slip through, though: every pragma is validated before the database is opened, and a value SQLite would silently ignore (`JournalMode: "wall"`) makes `Open` fail with an error wrapping `sqlite.ErrInvalidPragma` rather than leaving the default in place. `Pragmas.Validate()` runs the same check up front, for a `Pragmas` value built from configuration. It also refuses a pragma set twice — by a typed field and a `Pragmas.Extra` key, or by two `Extra` keys that name one setting (`Cache_Size` and `cache_size`, `main.foreign_keys` and `foreign_keys`) — instead of letting the order the pragmas run in pick a winner. The [DSN flags](../reference/dsn-flags.md) reference lists the rules.

## Reclaiming space (auto_vacuum)

By default SQLite keeps freed pages on a free list and reuses them, so a database file never shrinks. `Pragmas.AutoVacuum` changes that. It is special: the mode is fixed when the database is *created*, so set it on a fresh database — every `Config` pragma runs as the connection opens, before your first `CREATE TABLE` gives the database any content, so it takes hold.

```go
db, _ := sqlite.Open(ctx, sqlite.Config{
	Path:    "app.db",
	Pragmas: sqlite.Pragmas{JournalMode: sqlite.JournalWAL, AutoVacuum: sqlite.AutoVacuumIncremental},
})
// ... after deleting a lot of data:
db.IncrementalVacuum(ctx, 0) // return free pages to the OS (0 = all)
```

- `sqlite.AutoVacuumFull` returns freed pages on every commit; `sqlite.AutoVacuumIncremental` defers reclamation until you call `db.IncrementalVacuum`; `sqlite.AutoVacuumNone` is the default.
- Converting an **existing**, populated database needs a full rewrite — `db.SetAutoVacuum(ctx, sqlite.AutoVacuumIncremental)` sets the mode and runs `VACUUM` on one pinned connection. That takes an exclusive lock and rewrites the whole file, so do it as a deliberate maintenance step, never on every open.

## Process-wide switches

Two settings belong to the process rather than to a connection, so they are functions, not `Config` fields — both opt-in, documented on [pkg.go.dev](https://pkg.go.dev/gosqlite.org):

- `sqlite.Fdatasync(true)` commits with `fdatasync(2)` instead of `fsync(2)` where the platform has it — the same durability, often a faster commit. It can be changed at any time.
- `sqlite.OFDLocking(true)` (Linux) locks database files with open-file-description locks, so an unrelated `os.Open` + `Close` of the file elsewhere in the process no longer drops SQLite's locks. Call it before the first database is opened.

## See also

- [DSN flags](../reference/dsn-flags.md) — every `_*` flag and what pragma it maps to (for legacy / migration).
- [Migrating](migrating.md) — keep your existing DSN strings while you transition.
