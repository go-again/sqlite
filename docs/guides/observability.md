---
title: Observability
description: Wrap decorators for vec/fts/vfs with per-op recorders and slog, plus the low-level driver hooks.
sidebar:
  order: 17
---

# Observability

The typed sub-packages ship a `Wrap(...)` decorator that reports per-operation metrics to a `Recorder` you provide (bring your own metrics/tracing library). The `Recorder` interface differs per package because the recorded fields differ — vec records dimension and k; fts records the FTS5 MATCH expression; `vfs.Recorder` records the file name, byte offset, amount and Go error of each operation, and the `vfs/crypto` recorder the file kind (`main_db`, `main_journal`, `wal`, `transient_db`, …) and SQLite result code.

```go
idx := fts.Wrap(rawIndex,
	fts.WithLogger(slog.Default()),
	fts.WithRecorder(myMetricsAdapter))
```

- **vec / fts** — `vec.Wrap` / `fts.Wrap` with `WithLogger` + `WithRecorder`.
- **VFS** — `vfs.Wrap(base, recorder)` for any `vfs.VFS` implementation (per-op latency / bytes / errors); `vfs.NewSlogRecorder` is a ready-made `log/slog` recorder. memdb, mvcc, cksm and crypto register with SQLite directly rather than as `vfs.VFS` values, so `Wrap` can't decorate them. See [Custom VFS](custom-vfs.md).
- **vfs/crypto** — `Options.Recorder = crypto.NewSlogRecorder(slog.Default())` for per-IO encryption observability ([Encryption](encryption.md)).

## Wrapping the driver (otelsql and the like)

`database/sql` observability wrappers instrument a `driver.Connector`. Get one from `sqlite.NewConnector(dsn)` (or `Driver.OpenConnector` on a mattn-style `&sqlite.SQLiteDriver{…}`), wrap it, and open the pool with `sql.OpenDB`:

```go
c, err := sqlite.NewConnector("file:app.db?_pragma=foreign_keys(1)")
if err != nil {
	return err
}
db := sql.OpenDB(wrap(c)) // wrap: your observability wrapper's Connector decorator
```

Per-connection APIs reach the driver connection through `sqlite.AsConn`, which sees through a wrapper that has an `Unwrap() driver.Conn` method — use it in `(*sql.Conn).Raw` instead of a type assertion. A wrapper should also forward the context-aware optional interfaces (`ExecerContext`, `QueryerContext`, `ConnBeginTx`, `NamedValueChecker`, …); one that only embeds `driver.Conn` hides them, so lock waits stop ending when the context does and `Pointer` arguments are rejected. The full contract is on [`NewConnector`](https://pkg.go.dev/gosqlite.org#NewConnector).

## Driver hooks

The core driver exposes lower-level hooks for the same purpose: `(*Conn).SetTrace`, `RegisterUpdateHook`, `RegisterCommitHook`, `RegisterRollbackHook`, `RegisterPreUpdateHook`, `RegisterAuthorizer` ([Hooks](hooks.md)). Prepared-statement and runtime telemetry: `(*Conn).StmtCacheStats` / `Status` and `(*Stmt).Status`.
