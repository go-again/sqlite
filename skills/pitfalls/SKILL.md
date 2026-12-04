---
name: pitfalls
description: Use when debugging surprising behaviour with gosqlite, or as a pre-ship checklist — the gotchas around per-conn hooks, the connection pool, vec quirks, bind limits, and what is not supported.
---

# Pitfalls & gotchas

## Connection-pool surprises

- **`dc.(*sqlite.Conn)` fails behind a connection wrapper.** Observability wrappers (otelsql and the like, built on `sql.OpenDB`) hand `sc.Raw` their own type. Use `sqlite.AsConn(dc)`, which follows `Unwrap() driver.Conn`; get a Connector to wrap from `sqlite.NewConnector(dsn)` (or `Driver.OpenConnector` for a custom driver). The wrapper must expose `Unwrap` and forward `ExecerContext` / `QueryerContext` / `ConnBeginTx` / `ConnPrepareContext` / `NamedValueChecker`, or context cancellation stops ending lock waits and `sqlite.Pointer` arguments are rejected.
- **Per-conn state needs a pinned conn.** Hooks (update/authorizer/commit/trace/pre-update), custom functions registered via `Conn.Raw`, and `CREATE VIRTUAL TABLE` module registrations live on ONE connection. `db.Exec`/`db.Query` may pick any pooled conn, so "install once on `db`" is fragile. Fix: `db.SetMaxOpenConns(1)` + `db.Conn(ctx)` + `sc.Raw(...)`, then drive traffic through `sc`. For pool-wide function/vtab registration, use the `/auto` blank-import or `Driver.RegisterConnectionHook`.
- **`:memory:` is private per connection.** Each pooled conn gets its own empty database. For a shared in-memory DB use `sqlite.OpenShared(name)` or `db.SetMaxOpenConns(1)`.

## sqlite-vec

- **No `INSERT OR REPLACE`** on vec0 — use `(*Table).Update`.
- **Metadata/partition columns reject NULL** (only auxiliary columns allow it).
- **`KNN inside a gorm.Transaction` is not supported** — run it outside the transaction.
- `bit[N]` needs `N%8==0`; int8 quantization needs values in [-1, 1].

## BLOBs

- **`col || zeroblob(delta)` silently truncates.** SQLite drops `zeroblob` operands under `||` (`x'0102' || zeroblob(10)` has length 2, not 12); `cast`/`substr` don't materialize it either. You cannot grow a value that way — you get a shorter blob and no error. To pre-size, `INSERT … VALUES (zeroblob(N))` or `UPDATE SET col = zeroblob(N)`, then write with `Conn.OpenBlob` / `writeblob`.
- **`Blob` (`OpenBlob`) is fixed-size.** `WriteAt` past `Size()` errors; growth means re-sizing the row. For an unbounded, growable, randomly-writable byte stream (files, uploads), use **`gosqlite.org/blobstore`** instead of hand-rolling chunk tables.

## Other

- **Bind values cap at ~2 GiB** (one BLOB/TEXT parameter < INT_MAX bytes) — surfaced as an error.
- **A write that times out inside a transaction rolls the whole transaction back.** SQLite's documented behaviour for an interrupted INSERT/UPDATE/DELETE in an explicit transaction: a per-statement `context.WithTimeout` that fires leaves no transaction to commit (`Commit` then fails with "no transaction is active"). Give per-row writes in a long transaction a deadline only if losing the whole batch is acceptable; read-only statements are not affected.
- **A canceled context's error means the write did not finish; nil means it did.** A write whose context ends just as it commits reports success, not `context.Canceled`, because the change is saved. That holds for `ExecContext`, and for `QueryContext` of an `INSERT … RETURNING`, which returns the rows. A multi-statement `ExecContext` cut short reports the cancel, but the statements before the cut have already committed, so make a script that must apply all-or-nothing a transaction.
- **Check `sql.Open`'s error.** A DSN whose query string does not parse, or that names conflicting `vfs=` values, fails at `sql.Open` itself, which returns a nil `*sql.DB` — `db, _ := sql.Open(...)` then panics on first use. Everything else about a DSN is still reported by the first query or `Ping`.
- **`_auth*` DSN flags are rejected** — userauth was removed upstream. Remove them when migrating from mattn.
- **PRAGMA settings are validated before anything is applied** — every `_pragma` value, mattn shorthand (`_journal_mode`, `_synchronous`, …) and typed `Config.Pragmas` field must be exactly one PRAGMA with a value SQLite accepts, or the open fails with `sqlite.ErrInvalidPragma` and the database file is left untouched. A typo such as `_synchronous=fast` or `_busy_timeout=5s` is an error, not a silent default; anything after a `;` is rejected, so a DSN built from config or user input cannot run extra SQL.
- **Another `os.Open` + `Close` of the database file silently drops SQLite's locks** (POSIX record locks belong to the process, not the descriptor). On Linux, call `sqlite.OFDLocking(true)` before the first open to use OFD locks, which survive such closes. Separately, `sqlite.Fdatasync(true)` makes commits use fdatasync(2) — same durability, often faster on ext4; both are opt-in and process-wide.
- **libc version pin:** your downstream `go.mod` must use the `modernc.org/libc` version this module pins, or the C ABI drifts; `go mod tidy` against this module maintains it.
- **Tokenizer transforms are symmetric** — a reversible FTS5 tokenizer transform is invisible to MATCH (applied to both doc and query). Inspect indexed terms via fts5vocab.
- **Coexisting with mattn** in one binary requires registering one driver under a custom name (both claim `"sqlite3"`); blank-importing both panics at init.
- **A query is unexpectedly slow?** Inspect its plan without re-preparing: `(*Stmt).Explain(sqlite.ExplainQueryPlan)` flips a prepared statement to EXPLAIN QUERY PLAN mode (pass the query's arguments again when running it); `ExplainOff` flips it back to run normally.

## Not supported

Userauth; SQLCipher on-disk format / MAC (encryption is confidentiality-only); cross-process WAL on a custom (non-platform) VFS; beating mattn on hot per-row UDF throughput.

When something behaves unexpectedly, check this list first, then the relevant feature skill, then [`docs/`](../../docs/).
