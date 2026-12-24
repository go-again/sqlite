---
title: sqlitex helpers
description: Ergonomic database/sql helpers — savepoints, transaction wrappers, row-callback Execute, scalar reads, and embed.FS migrations.
sidebar:
  order: 16
---

# sqlitex helpers

`sqlitex` is a pure-Go quality-of-life layer over `database/sql` (no lib coupling), named after the zombiezen/crawshaw `sqlitex` lineage.

- **`Save`** — deferred savepoints: `release, _ := sqlitex.Save(ctx, conn); defer release(&err)` commits on nil error, rolls back otherwise.
- **`Transaction` / `ImmediateTransaction`** — run a closure in a transaction that commits on success, rolls back on error.
- **`ExecScript`** — execute a multi-statement SQL script.
- **`Execute`** — a row-callback query with named params and an `ExecOptions{Named, ResultFunc}` struct, plus `ResultStrings` / `ResultInts` collectors — no `rows.Next/Scan/Err/Close` boilerplate.
- **`ResultInt` / `ResultText` / `ResultFloat` / `ResultBool`** — single-scalar reads.
- **`Migrate`** — an `embed.FS` migration runner tracked via `PRAGMA user_version`: applies `NNNN_*.sql` files in order, idempotently. Versions start at 1; a `0000_` file is an error, since a fresh database's `user_version` is already 0.

`Save`, `ImmediateTransaction` and `Migrate` always end their savepoint or transaction, even when the context is canceled: the cleanup runs without the context, so work it was meant to undo can't stay open for the connection's next `COMMIT` to save. A cancel that lands after the work function returns nil rolls `Transaction`, `ImmediateTransaction` and a migration back, and their error is the context's. A failed cleanup is joined to the returned error.

```go
import "gosqlite.org/sqlitex"

//go:embed migrations/*.sql
var migrations embed.FS

n, _ := sqlitex.Migrate(ctx, db, migrations)         // apply pending migrations
_ = sqlitex.Transaction(ctx, db, func(tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO accounts(name) VALUES ('alice')`)
	return e
})
bal, _ := sqlitex.ResultInt(ctx, db, `SELECT balance FROM accounts WHERE name='alice'`)
```

Runnable: [`examples/features/advanced/sqlitex/`](../../examples/features/advanced/sqlitex/main.go).
