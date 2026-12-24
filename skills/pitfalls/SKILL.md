---
name: pitfalls
description: Use when debugging surprising behavior with gosqlite, or as a pre-ship checklist — the gotchas around per-conn hooks, the connection pool, vec quirks, bind limits, and what is not supported.
---

# Pitfalls & gotchas

## Connection-pool surprises

- **`dc.(*sqlite.Conn)` fails behind a connection wrapper.** Observability wrappers (otelsql and the like, built on `sql.OpenDB`) hand `sc.Raw` their own type. Use `sqlite.AsConn(dc)`, which follows `Unwrap() driver.Conn`; get a Connector to wrap from `sqlite.NewConnector(dsn)` (or `Driver.OpenConnector` for a custom driver). The wrapper must expose `Unwrap` and forward `ExecerContext` / `QueryerContext` / `ConnBeginTx` / `ConnPrepareContext` / `NamedValueChecker`, or context cancellation stops ending lock waits and `sqlite.Pointer` arguments are rejected.
- **Per-conn state needs a pinned conn.** Hooks (update/authorizer/commit/trace/pre-update), custom functions registered via `Conn.Raw`, and `CREATE VIRTUAL TABLE` module registrations live on ONE connection. `db.Exec`/`db.Query` may pick any pooled conn, so "install once on `db`" is fragile. Fix: `db.SetMaxOpenConns(1)` + `db.Conn(ctx)` + `sc.Raw(...)`, then drive traffic through `sc`. For pool-wide function/vtab registration, use the `/auto` blank-import or `Driver.RegisterConnectionHook`.
- **`:memory:` is private per connection.** Each pooled conn gets its own empty database. For a shared in-memory DB use `sqlite.OpenShared(name)` or `db.SetMaxOpenConns(1)`. A shared one lives only while a connection to it is open, so a pool that closes all its idle connections loses the data.
- **A closed connection refuses its methods.** Every `*Conn` method after close returns an error wrapping `driver.ErrBadConn` (or does nothing); closing a conn also closes its `Blob`s and deletes its `Session`s.

## sqlite-vec

- **No `INSERT OR REPLACE`** on vec0 — use `(*Table).Update`.
- **Metadata/partition columns reject NULL** (only auxiliary columns allow it).
- **KNN inside a gorm or `sql.Tx` transaction doesn't see the transaction.** A `vec.Table` is bound to the `*sql.DB`, so its KNN runs on another pooled connection: it misses the transaction's uncommitted rows, and under `SetMaxOpenConns(1)` it waits forever for the one connection the transaction holds. Run KNN outside the transaction, or run `KNNSQL`'s SQL through the transaction yourself.
- **`WithFilter` takes only what vec0 can apply during the search** — comparisons on metadata/partition columns, `IN` on text/integer metadata, `IN` with two or more values on `rowid` or the key. Anything else (a `rowid` range, `LIKE`, `IS NULL`, an auxiliary column) fails the query. On a string-keyed table, an `IN` list with any key that isn't stored matches nothing.
- **NaN / Inf embeddings are refused**, and `ChunkSize` must be 0 or a positive multiple of 8.
- `bit[N]` needs `N%8==0`; int8 quantization needs values in [-1, 1].

## BLOBs

- **`col || zeroblob(delta)` silently truncates.** SQLite drops `zeroblob` operands under `||` (`x'0102' || zeroblob(10)` has length 2, not 12); `cast`/`substr` don't materialize it either. You cannot grow a value that way — you get a shorter blob and no error. To pre-size, `INSERT … VALUES (zeroblob(N))` or `UPDATE SET col = zeroblob(N)`, then write with `Conn.OpenBlob` / `writeblob`.
- **`Blob` (`OpenBlob`) is fixed-size.** `WriteAt` past `Size()` errors; growth means re-sizing the row. For an unbounded, growable, randomly-writable byte stream (files, uploads), use **`gosqlite.org/blobstore`** instead of hand-rolling chunk tables.

## Other

- **A string or BLOB caps at 1,000,000,000 bytes** (`SQLITE_LIMIT_LENGTH`): a bound value or a result over it fails with "string or blob too big".
- **Extra positional arguments are an error** ("argument N has no parameter to bind to"), not ignored. A multi-statement script takes its arguments in order across its statements.
- **SQLite URI params need the `file:` form.** A plain path such as `app.db?cache=shared` (or `mode=`, `immutable=`, `nolock=`, `psow=`) fails to open with an error naming `file:app.db?cache=shared`. Driver flags (`_pragma`, `_fk`, …) and `vfs=` work on either form.
- **A ReadOnly transaction really is read-only.** `BeginTx(ctx, &sql.TxOptions{ReadOnly: true})` refuses any write with `SQLITE_READONLY` (also a writable `OpenBlob`, `ApplyChangeset`, and `PRAGMA journal_mode` / `wal_checkpoint`); isolation above `LevelSerializable` is refused.
- **A panic in a hook still crashes the process.** A panic in a UDF, vtab method, R-Tree callback or FTS5 tokenizer fails the statement; a panicking collation compares equal and can leave an index out of order (`PRAGMA integrity_check` reports it, `REINDEX` repairs it). Hooks (update, commit, rollback, pre-update, trace, authorizer, WAL, busy, progress, collation-needed) and `ApplyChangeset` filter/conflict callbacks are not recovered.
- **A write that times out inside a transaction rolls the whole transaction back.** SQLite's documented behavior for an interrupted INSERT/UPDATE/DELETE in an explicit transaction: a per-statement `context.WithTimeout` that fires leaves no transaction to commit (`Commit` then fails with "no transaction is active"). Give per-row writes in a long transaction a deadline only if losing the whole batch is acceptable; read-only statements are not affected.
- **A canceled context's error means the write did not finish; nil means it did.** A write whose context ends just as it commits reports success, not `context.Canceled`, because the change is saved. That holds for `ExecContext`, and for `QueryContext` of an `INSERT … RETURNING`, which returns the rows. A multi-statement `ExecContext` cut short reports the cancel, but the statements before the cut have already committed, so make a script that must apply all-or-nothing a transaction.
- **Check `sql.Open`'s error.** A DSN whose query string does not parse, or that names conflicting `vfs=` values, fails at `sql.Open` itself, which returns a nil `*sql.DB` — `db, _ := sql.Open(...)` then panics on first use. Everything else about a DSN is still reported by the first query or `Ping`.
- **`_auth*` DSN flags are rejected** — userauth was removed upstream. Remove them when migrating from mattn.
- **PRAGMA settings are validated before anything is applied** — every `_pragma` value, mattn shorthand (`_journal_mode`, `_synchronous`, …) and typed `Config.Pragmas` field must be exactly one PRAGMA with a value SQLite accepts, or the open fails with `sqlite.ErrInvalidPragma` and the database file is left untouched. A typo such as `_synchronous=fast` or `_busy_timeout=5s` is an error, not a silent default; anything after a `;` is rejected, so a DSN built from config or user input cannot run extra SQL. Setting one pragma twice (a typed field and `Extra`, two spellings, a `main.` prefix, or `default_cache_size` beside `cache_size`) is also an error.
- **`vfs/memdb` locks like a rollback-journal file.** Concurrent connections to one memdb database need `_pragma=busy_timeout(N)`, or a writer gets `SQLITE_BUSY` at once.
- **`vfs/vault` is one process at a time.** A second process opening the same container gets `vault.ErrBusy`. An authenticated vault in WAL mode needs `synchronous=FULL` or `EXTRA`.
- **Another `os.Open` + `Close` of the database file silently drops SQLite's locks** (POSIX record locks belong to the process, not the descriptor). On Linux, call `sqlite.OFDLocking(true)` before the first open to use OFD locks, which survive such closes. Separately, `sqlite.Fdatasync(true)` makes commits use fdatasync(2) — same durability, often faster on ext4; both are opt-in and process-wide.
- **libc version pin:** your downstream `go.mod` must use the `modernc.org/libc` version this module pins, or the C ABI drifts; `go mod tidy` against this module maintains it.
- **Tokenizer transforms are symmetric** — a reversible FTS5 tokenizer transform is invisible to MATCH (applied to both doc and query). Inspect indexed terms via fts5vocab.
- **Coexisting with mattn** in one binary: both register `"sqlite3"` at init, so blank-importing both panics. Rename mattn's at link time: `go build -ldflags "-X 'github.com/mattn/go-sqlite3.driverName=sqlite3-cgo'"`, then `sql.Open("sqlite3-cgo", …)` for mattn and `"sqlite"` for gosqlite.
- **A query is unexpectedly slow?** Inspect its plan without re-preparing: `(*Stmt).Explain(sqlite.ExplainQueryPlan)` flips a prepared statement to EXPLAIN QUERY PLAN mode (pass the query's arguments again when running it); `ExplainOff` flips it back to run normally.

## Not supported

Userauth; SQLCipher on-disk format / MAC (encryption is confidentiality-only); cross-process WAL on a custom (non-platform) VFS; beating mattn on hot per-row UDF throughput.

When something behaves unexpectedly, check this list first, then the relevant feature skill, then [`docs/`](../../docs/).
