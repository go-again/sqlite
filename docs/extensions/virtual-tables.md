---
title: Virtual-table extensions
description: Data exposed via CREATE VIRTUAL TABLE — array, lines, csv, statement, closure, pivot, rtree, series — and the fs.FS-bound readers.
sidebar:
  order: 20
---

# Virtual tables

These expose data through `CREATE VIRTUAL TABLE name USING module(...)`; some accept Go data via `sqlite.Pointer(slice)`.

```go
import (
	sqlite "gosqlite.org"
	_ "gosqlite.org/ext/array/auto"
)

// Bind a Go slice as a SQL table:
db.Where(`id IN (SELECT value FROM array(?))`,
	sqlite.Pointer([]int64{1, 5, 17})).Find(&users)

// Or DDL-based vtabs:
db.Exec("CREATE VIRTUAL TABLE temp.log USING lines(data='INFO ok\nERROR …')") // a real newline: two rows
db.Exec(`CREATE VIRTUAL TABLE recent USING statement('SELECT name FROM users WHERE id >= ?')`)
```

## Catalog

| Package | What it exposes |
|---|---|
| [`array`](../../ext/array/) | a Go slice as a SQL table (transparent `sqlite.Pointer` path) |
| [`lines`](../../ext/lines/) | split a text blob/file into rows (typed `lines.Table`) |
| [`csv`](../../ext/csv/) | CSV files/strings as tables — delimiters, column affinity, `skip=N` (typed `csv.Table`) |
| [`statement`](../../ext/statement/) | parametrized views with `?N` / `:name` HIDDEN bind columns |
| [`closure`](../../ext/closure/) | `transitive_closure` graph walker with optional depth bounds (typed `closure.Graph`) |
| [`pivot`](../../ext/pivot/) | three-SELECT cross-tab — rows × columns × cell aggregate |
| [`rtree`](../../ext/rtree/) | R-Tree spatial index over the built-in `rtree`/`geopoly` vtabs + custom geometry/query callbacks + a `circle()` geometry (typed `rtree.Table`) |
| [`series`](../../ext/series/) | `generate_series(start, stop[, step])` integer sequence |

## Behavior worth knowing

- **array:** a `sqlite.Pointer` argument is bound for one execution and released when the query or exec finishes. An explicit `array.Bind` token resolves only on the connection it was bound on; on any other connection, or once released, it fails with `ErrUnknownToken`. A `[]byte` is a single row holding the whole BLOB, not one row per byte.
- **csv:** header cells become column names quoted as identifiers, so a header such as `order` is a valid column (quote it in queries). With `schema=`, each column gets the affinity SQLite would give its declared type (never its name), and a cell reads back the way SQLite would store it in such a column: `"007"` in a `TEXT` column keeps its leading zeros, and an empty cell in a numeric column is NULL.
- **closure:** `root` reads back as given, and a fractional depth bound works as in SQL: `depth < 2.5` admits depth 2.
- **series:** a NULL start, stop or step gives an empty series; other values convert as SQLite converts them to integers, so `'2'` is 2. Unlike SQLite's built-in, `stop` is required.
- **Joins:** `array`, `closure`, `statement` and `fsdir` can take their required constraint from another table in a join; the planner orders the join so the value is available.

Typed handles (`csv.Table`, `lines.Table`, `closure.Graph`, `rtree.Table`) hide the DDL + query SQL. Demos under [`examples/features/extensions/`](../../examples/features/extensions/); end-to-end against gorm: [`gorm/examples/ext-vtabs/`](../../gorm/examples/ext-vtabs/main.go).

## fs.FS-bound readers

`csv`, `lines`, `fileio` accept a sandbox `fs.FS` at registration time (which the `/auto` package can't carry). Install a connect-hook on the singleton driver before `gorm.Open` so every pooled conn picks it up:

```go
sqlite.DefaultDriver().RegisterConnectionHook(
	func(c sqlite.ExecQuerierContext, _ string) error {
		return csv.RegisterFS(c.(*sqlite.Conn), myFsys)
	})
```

A connection hook always receives the driver's own connection, never an observability wrapper, so the plain type assertion is safe here (elsewhere, reach the `*sqlite.Conn` with `sqlite.AsConn`).

The `/auto` packages for `csv`, `lines` and `fileio` register the OS-backed form, which reads (and, for `fileio`, writes) the local filesystem; use `RegisterFS` from a connection hook when SQL must stay inside a sandbox.

The same shape works for `lines.RegisterFS` and `fileio.RegisterFS`. Under `fileio.RegisterFS`, `readfile` and `fsdir` read through the `fs.FS` and `writefile` is not registered at all. `fsdir` names are relative to the root (a root of `.` keeps the leading dot of `.hidden`), a root that can't be read is an error, and the `data` column is read only when it is selected. `blobio` is not filesystem-bound: it registers with plain `blobio.Register(conn)` and provides incremental BLOB I/O over database columns, not an `fs.FS`.
