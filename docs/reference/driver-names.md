---
title: Driver names
description: The "sqlite" and "sqlite3" driver names, and coexisting with mattn/go-sqlite3 in one binary.
sidebar:
  order: 22
---

# Driver names

The package registers the **same** `*Driver` singleton under two names:

```go
sql.Register("sqlite",  drv) // modernc-compatible
sql.Register("sqlite3", drv) // mattn-compatible
```

- Use **`"sqlite"`** for new code (modernc lineage).
- Use **`"sqlite3"`** when migrating mattn code, so `sql.Open("sqlite3", ...)` and the `_*` DSN flags keep working unchanged.

`RegisterFunction` / `Driver.RegisterConnectionHook` apply once and affect both names — there is no separate state.

## Use with ORMs

Both major Go ORMs use these driver names directly — no ORM-specific glue:

- **gorm** — the [`gosqlite.org/gorm`](../guides/gorm.md) dialector (a separate module; a drop-in for `glebarez/sqlite` and `gorm.io/driver/sqlite`).
- **xorm** — `xorm.io/xorm` maps `"sqlite3"`, `"sqlite"`, and `"libsql"` to its SQLite dialect, so `xorm.NewEngine("sqlite3", dsn)` (or `"sqlite"`) drives it with this CGo-free driver, with no xorm-specific code. Compatibility is CI-enforced; see [Migrating → With xorm](../guides/migrating.md#with-xorm).

## Coexistence with mattn

This package and `mattn/go-sqlite3` both register `"sqlite3"` in their `init`, so blank-importing both in one binary panics at init ("Register called twice for driver sqlite3"). Registering this driver under another name of your own does not help: its `init` has already claimed `"sqlite3"`. Rename mattn's registration instead. mattn reads its driver name from a variable you can set at link time:

```sh
go build -ldflags "-X 'github.com/mattn/go-sqlite3.driverName=sqlite3-cgo'"
```

```go
import (
	"database/sql"
	_ "github.com/mattn/go-sqlite3" // registers "sqlite3-cgo" with the flag above
	_ "gosqlite.org"                // registers "sqlite" and "sqlite3"
)

pure, _ := sql.Open("sqlite3", dsn)     // this driver
cgo, _ := sql.Open("sqlite3-cgo", dsn)  // mattn
```

The choice is per `*sql.DB`; the two drivers share no state. Every build of the binary needs the flag (`go build`, `go test`, `go run`), and mattn still needs CGo.
