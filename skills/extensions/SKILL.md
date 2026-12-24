---
name: extensions
description: Use when the task needs a SQL function or virtual table from the gosqlite ext/ catalog — regexp, uuid, hash, ipaddr, zorder, stats, unicode, encode, text, fuzzy, decimal, money, time, eval, csv, lines, statement, closure, pivot, rtree, series, array, bloom, spellfix1, fileio, blobio.
---

# Loadable Go extensions (`ext/`)

Each extension is an independent sub-package. Two registration shapes:

```go
// Pool-wide: blank-import the /auto variant (every conn picks it up).
import _ "gosqlite.org/ext/regexp/auto"

// Per-conn: register explicitly.
import "gosqlite.org/ext/regexp"
regexp.Register(conn) // conn is *sqlite.Conn
```

After registration, just use the SQL:

```go
db.Where("email REGEXP ?", `^.*@example\.com$`)
db.Select(`hex(sha256(body)) AS digest`)
```

## Catalog

**Scalars / aggregates / collations** (blank-import `/auto`, use in any SQL): `regexp` (RE2 + `regexp_*`), `uuid` (v1–v7 + `uuid_str`/`uuid_blob`), `hash` (md5/sha*/blake2b/blake3/xxh64), `ipaddr` (`ipcontains`/`ipfamily`), `zorder` (Morton), `stats` (variance/percentile/regr_*/median/mode), `unicode` (`upper`/`lower`/`normalize`/`unaccent` + `NOCASE_UNICODE`), `encode` (base64/32/16/ascii85/url), `text` (`text_reverse`/`lpad`/`split`/…), `fuzzy` (`levenshtein`/`jaro_winkler`/`soundex`/`caverphone`), `decimal` (exact base-10 + `decimal_sum`), `money` (fixed-2dp + `money_format`), `time` (`time_now`/`time_unix`/`time_from_unix`/`time_add`/`time_diff`/`time_part`/`time_trunc`/`time_format`), `eval` (dynamic SQL — trusted input only).

**Virtual tables** (`CREATE VIRTUAL TABLE … USING module(…)`): `array` (Go slice via `sqlite.Pointer`), `csv`, `lines`, `statement`, `closure` (graph), `pivot`, `rtree` (spatial), `series` (`generate_series`).

**Stores / I/O:** `bloom` (persistent Bloom filter), `spellfix1` (fuzzy vocabulary), `blobio` (incremental BLOB I/O), `fileio` (sandboxed file functions).

## Notes

- Many vtab extensions also expose a **typed Go handle** (`csv.Table`, `lines.Table`, `closure.Graph`, `bloom.Filter`, `spellfix1.Vocab`, `rtree.Table`) that hides the DDL — prefer it for new code.
- `csv` / `lines` / `fileio`: the `/auto` packages register the OS-backed form (`Register`), which reads (and for `fileio`, writes) the local filesystem. To sandbox SQL inside an `fs.FS`, call `RegisterFS(conn, fsys)` from a `Driver.RegisterConnectionHook` instead; under `fileio.RegisterFS`, `writefile` is not registered. (`blobio` is not filesystem-bound: register it with plain `blobio.Register(conn)` — it does incremental BLOB I/O over columns.)
- **NULL handling:** most scalars (regexp, hash, ipaddr, zorder, unicode, encode, text, fuzzy, decimal, money, time, eval, the stats scalars, readfile/lsmode, readblob/writeblob) return NULL for a NULL argument; the `uuid` parsers and extractors error on NULL instead.
- **Costs and caps:** `levenshtein` / `damerau_levenshtein` / `jaro` are O(n·m) with no length cap, so bound untrusted input; `bloom` k is 1..1024; a raw `spellfix1` `MATCH` returns at most 20 rows unless it sets `top = N` (`Vocab.Correct` sets it).
- **array:** an explicit `array.Bind` token works only on the connection it was bound on; a `[]byte` is one BLOB row.
- To write your OWN SQL function in Go instead, use `Conn.RegisterFunc` / `RegisterAggregator` / `RegisterWindowFunction` (no ext package needed).
- To author your own **virtual table** in Go: `Conn.CreateModule` / `CreateEponymousModule` (implement `VTab` / `VTabCursor`, call `DeclareVTab` in the constructor). Registration is per connection, so install it pool-wide from a `Driver.ConnectHook`. A `BestIndex` handed a plan it can't serve (a required constraint marked not usable, as in the inner side of a join) returns `sqlite.ErrVTabConstraint` so the planner tries another plan. For an efficient module, the planner hooks are `VTabDistinct(info)` — from `BestIndex`, how far the query relaxes ordering/duplication so you can skip work — and `VTabFunctionFinder` (implement `FindFunction` on your `VTab`) to override a SQL function applied to your columns — declare the name with `Conn.OverloadFunction(name, nArg)` so it prepares (e.g. a `MATCH` operator). A table whose `Filter` and `Insert`/`Update` only read their TEXT/BLOB values during the call can implement `VTabVolatileArgs` (`VolatileArgs() bool`) to get them as zero-copy views of SQLite's buffers; copy anything it keeps. Worked examples: [`vtab-planning`](../../examples/features/advanced/vtab-planning/main.go) (`VTabDistinct`), [`vtab-overload`](../../examples/features/advanced/vtab-overload/main.go) (`FindFunction` + `OverloadFunction`).

Full catalog + status: [`docs/extensions/index.md`](../../docs/extensions/index.md), [`dev/coverage/ext.md`](../../dev/coverage/ext.md).
