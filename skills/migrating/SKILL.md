---
name: migrating
description: Use when switching an existing Go project to gosqlite from mattn/go-sqlite3, modernc.org/sqlite, glebarez/sqlite, gorm.io/driver/sqlite, or ncruces/go-sqlite3.
---

# Migrating to gosqlite

| From | Do this | Driver name |
|---|---|---|
| `mattn/go-sqlite3` | swap the blank import to `_ "gosqlite.org"` | keep `"sqlite3"` |
| `modernc.org/sqlite` | swap the blank import | keep `"sqlite"` |
| `glebarez/sqlite` / `gorm.io/driver/sqlite` | swap dialector import to `gosqlite.org/gorm` | n/a (gorm) |
| `ncruces/go-sqlite3` | partial — see below | `"sqlite3"` |

## mattn / modernc

One-line import swap. `sql.Open(...)`, the `_*` DSN flags, custom-driver registration (`&sqlite3.SQLiteDriver{...}` → `&sqlite.SQLiteDriver{...}`), `Conn.RegisterFunc`, and error sentinels all work unchanged. **`_auth*` userauth flags are rejected** (the feature was dropped upstream) — remove them. Every pragma value is validated before the open: a typo mattn ignored (`_synchronous=fast`) or anything after a `;` now fails the connection with an error wrapping `sqlite.ErrInvalidPragma`. `_mutex` is accepted and ignored (always `SQLITE_OPEN_NOMUTEX`).

Stricter than mattn and modernc:

- **SQLite URI params need `file:`.** `app.db?cache=shared` (or `mode=`, `immutable=`, `nolock=`, `psow=`) fails to open with an error naming `file:app.db?cache=shared`; mattn dropped them from a plain path silently. Driver flags and `vfs=` work on either form.
- **Setting a pragma twice is an error** (typed field + `Extra`, two spellings, `main.` prefix, `default_cache_size` beside `cache_size`).
- **An extra positional argument is an error** ("argument N has no parameter to bind to"). A script takes its arguments in order across its statements.
- **`TxOptions.ReadOnly` refuses writes** with `SQLITE_READONLY`, and `BeginTx` refuses isolation above `sql.LevelSerializable`.
- **`RegisterAggregator`** refuses a `Step` returning anything but nothing or an `error`, at registration.
- From modernc: pragma validation is always on; there is no `StrictPragmas` / `ErrMultiStatementPragma`.

## glebarez / go-gorm dialector

```go
import sqlite "gosqlite.org/gorm"
db, _ := gorm.Open(sqlite.Open("file:my.db?_pragma=foreign_keys(1)"), &gorm.Config{})
```

`TranslateError` behaves the same (`gorm.ErrDuplicatedKey`, etc.). See the `gorm` skill.

## ncruces/go-sqlite3 (partial)

`database/sql` + URI `_pragma=…` DSNs swap cleanly. **Needs rewriting:** any use of ncruces type names (`sqlite3.Conn`, `sqlite3.Context`, …) → move per-conn work to `db.Conn(ctx)` + `conn.Raw(func(dc any) error { c, ok := sqlite.AsConn(dc); … })`; UDF/hook callsites (`CreateFunction` → `Conn.RegisterFunc`, `UpdateHook` → `RegisterUpdateHook`, etc.); `vfs/readervfs` → `vfs.New`/`vfs.NewReader`; `vfs/adiantum`+`vfs/xts` → `vfs/crypto`.

## Coexisting with mattn in one binary

Both register `"sqlite3"` at init, so blank-importing both panics. Rename mattn's registration at link time:

```sh
go build -ldflags "-X 'github.com/mattn/go-sqlite3.driverName=sqlite3-cgo'"
```

Then `sql.Open("sqlite3-cgo", dsn)` reaches mattn, and `"sqlite"` (or `"sqlite3"`) reaches gosqlite. Every build of the binary, `go test` included, needs the flag.

Full per-package detail + the DSN-flag table: [`docs/guides/migrating.md`](../../docs/guides/migrating.md), [`docs/reference/dsn-flags.md`](../../docs/reference/dsn-flags.md). Runnable: `examples/migrating/`.
