---
title: Hooks, backup & introspection
description: Per-connection hooks (update/authorizer/commit/trace), backup, serialize/deserialize, and runtime introspection.
sidebar:
  order: 14
---

# Hooks, backup & introspection

Lower-level driver capabilities. Most are connection-level — install them on a **pinned** connection, because `database/sql`'s pool fan-out makes "install once on `db`" fragile.

## Hooks

Per-connection update / authorizer / commit / rollback / pre-update / trace callbacks:

```go
db.SetMaxOpenConns(1)
sc, _ := db.Conn(ctx)
sc.Raw(func(dc any) error {
	c, ok := sqlite.AsConn(dc) // sees through Unwrap()-ing wrappers such as otelsql
	if !ok {
		return fmt.Errorf("not a gosqlite connection: %T", dc)
	}
	c.RegisterUpdateHook(func(op int, dbName, table string, rowid int64) { /* ... */ })
	c.RegisterAuthorizer(func(op int, a1, a2, dbName, trig string) int { return sqlite.SQLITE_OK })
	return c.SetTrace(&sqlite.TraceConfig{EventMask: sqlite.TraceStmt, Callback: /* ... */})
})
// Drive traffic through sc.ExecContext, NOT db.Exec.
```

Runnable: [`examples/features/advanced/hooks/`](../../examples/features/advanced/hooks/main.go) (full update / authorizer / commit / trace round-trip with the conn-pinning idiom).

What the hooks can and can't do:

- A trace callback can't stop a query: SQLite ignores its return value. To abort one, use `SetProgressHandler` or cancel the statement's context.
- A WAL hook runs after the transaction has committed. Returning an error makes the committing statement report `SQLITE_ERROR` (without the hook's message), but the commit stands, so a caller that retries on that error applies its change twice. Handle failures of the hook's own work out of band.
- A pre-update hook and the SESSION extension's sessions work together, in either order. `SQLitePreUpdateData.Old` / `New` scan into pointer destinations the way `Rows.Scan` does, and fill any other element with the value.
- A hook must not panic: a panic in a hook still crashes the process, unlike one in a SQL function or virtual table, which fails the statement.

## Backup, serialize, deserialize

- `(*Conn).Backup(destSchema, srcConn, srcSchema)` — the mattn-compat factory driving `sqlite3_backup_*` against an open destination connection (caller-owned).
- `sqlite.Serialize(ctx, db) ([]byte, error)` snapshots the main database into a byte buffer, as an ordinary SQLite file image; `sqlite.Deserialize(ctx, db, buf) error` restores one. Useful for ship-a-DB-as-state and state-machine tests.
- A backup error carries its own result code's message, not the source connection's last one.

Runnable: [`examples/features/advanced/backup/`](../../examples/features/advanced/backup/main.go).

## Introspection & telemetry

On `*sqlite.Conn`: `TableColumnMetadata` (decltype / collation / PK / autoinc without a SELECT), `Status` (SQLite cache/lookaside counters), `TxnState`, `StmtCacheStats` (prepared-statement LRU hit/miss/eviction), `CollationNeeded` / `AnyCollationNeeded` (define collations lazily). On `*sqlite.Stmt`: `Readonly`, `Status` (VM-step / sort / fullscan counters), and `Explain` / `IsExplain` — flip a prepared statement to EXPLAIN or EXPLAIN QUERY PLAN mode at runtime (no re-prepare; pass the query's arguments again when running it in the new mode — the driver unbinds text, blob and `Pointer` parameters after every run), so the same statement can be inspected as a plan and then run (see [`examples/features/advanced/stmt-explain/`](../../examples/features/advanced/stmt-explain/main.go)). The `*FunctionContext` passed to a UDF exposes result/argument subtypes and per-argument aux-data caching (`SetAuxData` / `GetAuxData`; aux data is shown in [`examples/features/advanced/udf-context/`](../../examples/features/advanced/udf-context/main.go)).

WAL control (`WALCheckpoint`, `WALAutoCheckpoint`, `RegisterWALHook`), snapshots (`GetSnapshot` / `OpenSnapshot` / `SnapshotRecover`), the progress handler, and `db_config` security flags round out the conn-level surface. A `Snapshot` doesn't depend on the connection that captured it: it can be opened on another connection (after `BEGIN`, before the transaction's first read), compared and freed after the first one has closed. `SetDBConfig` / `QueryDBConfig` take the boolean `SQLITE_DBCONFIG_*` options and refuse any other with an error. `FileControl*` with schema `""` means `main`. Full matrix: [`dev/coverage/conn.md`](../../dev/coverage/conn.md).
