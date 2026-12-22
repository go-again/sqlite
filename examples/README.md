# Examples

Runnable, smoke-tested programs for `gosqlite.org`. They serve two kinds of reader, and the folders are organised around that:

- **Migrating** off another SQLite package (mattn, modernc, glebarez, gorm)? Start in [`migrating/`](migrating/) — your existing code works with a one-line import change.
- **Starting fresh** and want the recommended, modern surface? Start in [`getting-started/`](getting-started/), then dip into [`features/`](features/) for the capability you need.

Run any example by its leaf name or sub-path:

```sh
just example database-sql            # by leaf name
just example features/vfs/cksm       # by sub-path (use this when a leaf is ambiguous)
just examples-list                   # list every runnable example
just examples                        # build + run all of them (smoke test)
```

## Pick your path

| You are… | Go to | What you'll see |
|---|---|---|
| coming from `github.com/mattn/go-sqlite3` | [`migrating/from-mattn`](migrating/from-mattn/) | keep the `sqlite3` driver name; your `_`-prefixed DSN flags are translated; change only the import |
| coming from `modernc.org/sqlite` | [`migrating/from-modernc`](migrating/from-modernc/) | same `sqlite` driver name and DSN — you already work |
| coming from `glebarez/sqlite` or `gorm.io/driver/sqlite` | [`gorm/examples/from-glebarez`](../gorm/examples/from-glebarez/) | swap the dialector import to the `gosqlite.org/gorm` module; the `sqlite.Open(dsn)` signature is identical |
| new, using `database/sql` | [`getting-started/database-sql`](getting-started/database-sql/) then [`getting-started/config`](getting-started/config/) | the idiomatic foundation, then the typed `sqlite.Config` entry |
| new, want an ORM with native vector / FTS / hybrid search | [LiteORM's examples](https://github.com/go-again/liteorm/tree/main/examples) | an ORM with declarative `vec:` / `fts:` model indexes and typed ranked search, all on this driver |
| new, using gorm | [`gorm/examples/getting-started`](../gorm/examples/getting-started/) | the `gosqlite.org/gorm` dialector module, opened from a typed `sqlite.Config` |
| after a specific capability | [`features/`](features/) | vector / FTS5 search, custom VFS, the `ext/` catalog, hooks, sessions, … |

## The two dials: "compat" vs "modern" (and why raw SQL is neither)

"Modernizing" is not "stop writing SQL." Plain `database/sql` with hand-written queries is the idiomatic Go foundation and stays fully supported. The real choice is **two independent dials**:

**Dial 1 — how you connect:**

| | looks like | when |
|---|---|---|
| compat | `sql.Open("sqlite3", "file:app.db?_pragma=busy_timeout(5000)&_fk=1")` | dropping in for mattn — keep your DSN |
| modern, plain | `sql.Open("sqlite", "file:app.db")` | the standard library way; reach for it any time |
| modern, typed | `sqlite.Open(ctx, sqlite.Config{Path: "app.db", Pragmas: …})` | structured setup — pragmas, pool tuning in one Go value (encryption via `crypto.Open`) |

**Dial 2 — how you read/write data:**

| | looks like | when |
|---|---|---|
| raw | `rows, _ := db.Query(...); for rows.Next() { rows.Scan(...) }` | full control; the base every example builds on |
| high-level | `vec.Table` / `fts.Index` typed handles, or LiteORM / gorm models | vector / FTS5 search and ORM ergonomics without hand-written DDL |

An example can be modern on one dial and raw on the other — that's normal. A `hooks` or `session` example uses raw SQL because the *feature* is connection-level; that raw SQL is the right tool, not legacy. The only genuinely "legacy" markers are the `sqlite3` driver alias and the `_`-prefixed DSN flags, and those appear **only** under [`migrating/`](migrating/), where they're the point.

## Migration cheat-sheet

| from | driver name | change you make |
|---|---|---|
| mattn/go-sqlite3 | keep `"sqlite3"` | swap the blank import to `_ "gosqlite.org"`; `_auth*` userauth flags are rejected (dropped upstream) |
| modernc.org/sqlite | keep `"sqlite"` | swap the import; nothing else |
| glebarez/sqlite | n/a (gorm) | `gorm.Open(sqlite.Open(dsn), …)` with `sqlite "gosqlite.org/gorm"` |
| gorm.io/driver/sqlite | n/a (gorm) | same as glebarez — our dialector is a drop-in for both |

When you're ready to modernize, move connection setup from a DSN string to [`sqlite.Config`](../config.go) (see [`getting-started/config`](getting-started/config/)), and reach for the typed [`vec`](../vec/) / [`fts`](../fts/) handles or an ORM — [LiteORM](https://liteorm.org) (built on this driver) or the [gorm](../gorm/) dialector — where they save you hand-written SQL. You gain typed pragmas, pool knobs in one value, and typed search — without giving up `database/sql`.

## Folders

- **[`migrating/`](migrating/)** — drop-in compatibility, one example per source package.
- **[`getting-started/`](getting-started/)** — the recommended modern entry points (`database/sql`, typed `Config`, gorm).
- **[`features/`](features/)** — capability reference, sub-grouped:
  - [`search/`](features/search/) — sqlite-vec vector search, FTS5, hybrid rank fusion
  - [`vfs/`](features/vfs/) — custom + built-in virtual file systems (in-memory, checksummed, fs.FS-backed, custom)
  - [`extensions/`](features/extensions/) — the loadable `ext/` catalog (scalars, aggregates, vtabs, stores)
  - [`advanced/`](features/advanced/) — hooks, sessions/changesets, backup, page cache, window functions, and more
- **[`liteorm/`](liteorm/)** — points to the runnable examples of [LiteORM](https://liteorm.org), an ORM with native vector / full-text / hybrid search built on this driver. They live in the LiteORM repository, so this repository doesn't carry its dependencies.
- **[`encrypted-blobstore/`](encrypted-blobstore/)** — a `blobstore` whose database is encrypted at rest by opening it through `vfs/crypto` (a single raw key; confirms no plaintext on disk). *(Separate module — composes `blobstore` + `vfs/crypto`.)*
- **[`vault-blobstore/`](vault-blobstore/)** — a `blobstore` over a `vfs/vault` container encrypted to two recipients, compressed, and authenticated (tamper-evident): writes an object, confirms no plaintext on disk, reads it back as either recipient, and refuses a stranger. *(Separate module — composes `blobstore` + `vfs/vault` + `crypto/keyring`.)*
