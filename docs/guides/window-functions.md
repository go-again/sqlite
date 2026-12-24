---
title: Window functions & custom UDFs
description: Register scalar, aggregate, and window functions in Go — the mattn-compatible RegisterFunc family.
sidebar:
  order: 15
---

# Window functions & custom UDFs

Register your own SQL functions in Go, on a `*sqlite.Conn`:

- **Scalar** — `Conn.RegisterFunc(name, fn, pure)` (mattn-compatible; reflection maps Go param/return types). Also `sqlite.RegisterFunction` at the top level, applied to every connection opened after the call.
- **Aggregate** — `Conn.RegisterAggregator(name, factory, pure)`, where `factory` returns a type with `Step(...)` and `Done()` methods (or that and an `error`). `Step` returns nothing or an `error`, and a returned error fails the query.
- **Window** — `Conn.RegisterWindowFunction(name, nArg, ctor, pure)` — the typed window-function entry.
- **Collation** — `Conn.RegisterCollation(name, cmp)`.

```go
sc, _ := db.Conn(ctx)
sc.Raw(func(dc any) error {
	c, ok := sqlite.AsConn(dc)
	if !ok {
		return fmt.Errorf("not a gosqlite connection: %T", dc)
	}
	return c.RegisterFunc("clamp", func(x, lo, hi int64) int64 {
		return min(max(x, lo), hi)
	}, true /* deterministic */)
})
```

Mark a function `pure` (deterministic) so SQLite can cache and optimize it.

- **A `RegisterAggregator` aggregate in an OVER clause** works when the frame starts at `UNBOUNDED PRECEDING` (the default frame included) or has an `EXCLUDE` clause. A frame whose start moves (`ROWS BETWEEN 1 PRECEDING AND CURRENT ROW`) needs a row's contribution removed, which `Step` and `Done` can't express, so the query fails with an error naming `RegisterWindowFunction` — use that for sliding windows.
- **A `time.Time` result** is stored as an integer, as modernc.org/sqlite stores it: Unix seconds, or the connection's `_time_integer_format` unit if one is set. (A bound `time.Time` argument is text unless `_time_integer_format` is set, so read a stored result back with `_inttotime`.)
- **A panic** in a scalar, aggregate or window function fails the statement with the panic in its message, and the connection stays usable. A collation can't report an error, so a panicking one compares the two strings equal and the statement goes on; an index that uses the collation can then be out of order, which `PRAGMA integrity_check` reports and `REINDEX` repairs. Runnable window-function demo: [`examples/features/advanced/window-function/`](../../examples/features/advanced/window-function/main.go).

For ready-made SQL functions (regexp, hashes, UUIDs, stats, …) without writing Go, see the [Extensions catalog](../extensions/index.md).
