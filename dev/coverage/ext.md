# Coverage — ext/ loadable extensions

Tracks every loadable extension under [`ext/`](../../ext/) — Go-native ports of selected ncruces/go-sqlite3 extensions and our own additions. Each row records the upstream reference, ported entry, registration shape, and the test pin.

Status legend:

- ✓ landed — code + tests + docs shipped
- ⚠ partial — code shipped but coverage incomplete, or one feature gated
- ✗ deferred — analyzed and chosen for a later round; reference only
- ✗ skipped — analyzed and intentionally dropped (overlap with existing surface, or upstream-only assumption that does not apply here)

## Vtab-based

| ext | LoC (est) | Upstream | Status | Entry | Test pin |
|---|---|---|---|---|---|
| array | ~250 | [ncruces/ext/array](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/array) | ✓ landed | `ext/array` + `ext/array/auto` | `ext/array/array_test.go` |
| blobio | ~250 | [ncruces/ext/blobio](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/blobio) | ✓ landed | `ext/blobio` + `ext/blobio/auto` | `ext/blobio/blobio_test.go` |
| bloom | ~560 | [ncruces/ext/bloom](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/bloom) | ✓ landed (+ typed `Filter` API) | `ext/bloom` + `ext/bloom/auto` | `ext/bloom/bloom_test.go`, `filter_test.go` |
| closure | ~480 | [ncruces/ext/closure](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/closure) | ✓ landed (+ typed `Graph` API) | `ext/closure` + `ext/closure/auto` | `ext/closure/closure_test.go`, `graph_test.go` |
| csv | ~620 | [ncruces/ext/csv](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/csv) | ✓ landed (+ typed `Table` API; `comma=` / `schema=` affinity / `skip=` subsume the "vsv" variant) | `ext/csv` + `ext/csv/auto` | `ext/csv/csv_test.go`, `table_test.go`, `skip_test.go` |
| fileio | ~330 | [ncruces/ext/fileio](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/fileio) | ✓ landed | `ext/fileio` + `ext/fileio/auto` | `ext/fileio/fileio_test.go` |
| lines | ~370 | [ncruces/ext/lines](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/lines) | ✓ landed (+ typed `Table` API) | `ext/lines` + `ext/lines/auto` | `ext/lines/lines_test.go`, `table_test.go` |
| pivot | ~340 | [ncruces/ext/pivot](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/pivot) | ✓ landed | `ext/pivot` + `ext/pivot/auto` | `ext/pivot/pivot_test.go` |
| rtree | ~280 | [SQLite R-Tree](https://sqlite.org/rtree.html) | ✓ landed (+ typed `Table` API) | `ext/rtree` + `ext/rtree/auto` (+ root `(*Conn).RegisterRTreeGeometry` / `RegisterRTreeQuery`) | `ext/rtree/rtree_test.go`, `table_test.go`, root `rtree_test.go` |
| series | ~150 | [SQLite series.c](https://sqlite.org/series.html) | ✓ landed | `ext/series` + `ext/series/auto` | `ext/series/series_test.go` |
| statement | ~240 | [ncruces/ext/statement](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/statement) | ✓ landed | `ext/statement` + `ext/statement/auto` | `ext/statement/statement_test.go` |

### Vtab edge cases

| ext | Behavior | Test pin |
|---|---|---|
| bloom | on reconnect, a shadow row with an empty or NULL bit array (which divided by zero), no hash functions (every word looked present) or no row at all makes queries and inserts fail with an error, while `DROP TABLE` still works; `k`, given or default, is bounded to 1..1024 | `TestBloom_CorruptStorageRefused`, `TestBloom_HashCountBounded`, `TestBloom_DefaultHashCountBounded` |
| csv | a header cell that is an SQL keyword (`order`, `group`, `check`, …) makes a valid quoted column (the DDL failed) | `TestCSV_KeywordHeaders` |
| csv | `schema=` affinity comes from the declared type alone, never the column name; no type is BLOB affinity (text kept); only SQLite's numeric syntax converts, so `nan`, `Infinity`, `0x1p3` stay text; checked cell by cell against a real table with the same declaration | `TestCSV_AffinityMatchesSQLite` |
| array | a `[]byte` (bound, `Pointer`-wrapped, or a BLOB literal) is one row holding the BLOB, not a row per byte | `TestArray_ByteSliceIsOneBlob` |
| array | `Bind` tokens are random and resolve only on the connection passed to `Bind`; elsewhere they fail with `ErrUnknownToken` (they were sequential and readable from any connection) | `TestArray_BindTokenScopedToConn` |
| closure | a REAL depth bound keeps every whole depth it admits (`depth < 2.5` reaches depth 2); the HIDDEN `root` column reads back the root (it was NULL) | `TestClosure_FractionalDepthAndRootColumn` |
| fileio | `fsdir` names are relative to the root without eating a leading `.` (`.hidden` under root `.`), in both modes | `TestFsdir_RelativeNames` |
| fileio | `fsdir` reads a file's contents only when `data` is selected (every file was loaded into memory during the walk) | `TestFsdir_DataReadLazily` |
| fileio | `fsdir` on a root that can't be read is an error, not one row naming the root | `TestFsdir_MissingRootErrors` |
| spellfix1 | `Vocab.Correct` returns every match within the distance bound, or `WithLimit` of them, by binding `top` (the vtab capped it at 20); raw SQL keeps the default of 20 unless `top` is set; `srchcnt` counts the candidates scored | `TestVocab_CorrectNotCappedAt20` |
| series | a NULL start, stop or step gives an empty series, as SQLite's does (NULL counted as 0); TEXT and BLOB bounds convert like `sqlite3_value_int64` ('2' was 0) | `TestSeries_NullAndTextBounds` |
| bloom, spellfix1 | dropping the virtual table succeeds when its `<name>_storage` shadow table is already gone, on a fresh connection too (`Destroy` uses `DROP TABLE IF EXISTS`; bloom's reconnect no longer fails) | `TestDestroyWithoutStorage` (both packages), `TestBloom_DropWithoutStorage` |

`array` supports two binding styles: transparent via `sqlite.Pointer(slice)` (preferred — the binding lasts one execution and is released when it ends, no caller cleanup needed) and explicit `array.Bind(c, slice) → token, release()` for long-lived bindings or int64-sentinel use cases.

`bloom` persists the bit array to a `<vtab>_storage` shadow table via the incremental BLOB API ([`(*Conn).OpenBlob`](../../blob.go)). Filter state survives `db.Close()` / reconnect. Hashes use Kirsch–Mitzenmacher double-hashing over FNV-1a streams seeded with stable salts so bit positions match across process restarts.

`closure`, `pivot`, and `statement` are vtab modules that run nested SQL from inside `xCreate`/`xFilter` against the host `*Conn`. The reentrancy is pinned by `vtab_nested_prepare_test.go` at the root.

### xCreate / xConnect split

`bloom` and `spellfix1` use the [`(*Conn).CreateModuleSplit`](../../module.go) two-callback form so they can run distinct logic for the first `CREATE VIRTUAL TABLE` (build the `<vtab>_storage` shadow table, seed the metadata row / index) and every subsequent `xConnect` reopen (declare the schema, fetch persisted params). Modules whose create and connect paths are identical should stick with the simpler `(*Conn).CreateModule`.

`fileio` exposes `readfile` / `writefile` / `lsmode` scalars plus the `fsdir` recursive-walk vtab. Use `fileio.Register(c)` for the os-backed mode (read+write of the local filesystem) or `fileio.RegisterFS(c, fs.FS)` for a sandboxed variant; the latter intentionally omits `writefile` since `fs.FS` is read-only.

`blobio` ships `readblob` / `writeblob` scalars over our incremental BLOB API. The openblob() callback form from upstream isn't ported; callers who want long-lived handles can use `(*Conn).OpenBlob` directly from Go.

`csv` adds a typed `csv.Table` handle (`Create` / `Open` / `Columns` / `Rows` / `Name` / `Drop`, with `WithFilename` / `WithData` / `WithHeader` / `WithComma` / `WithComment` / `WithColumns` / `WithIfNotExists`) that hides the `USING csv(…)` argument string and its single-quote escaping the way `sqlite.Open` hides a DSN. Rows are still queried as SQL — joining and filtering a CSV is the vtab's whole point — so the handle covers create/introspect/drop, not a query DSL. It requires the module pool-wide (blank-import `ext/csv/auto`, or `RegisterFS` from a `ConnectHook` for sandboxed file access).

`lines` mirrors the same typed `lines.Table` (`Create` / `Open` / `Columns` / `Rows` / `Name` / `Drop`, with `WithFilename` / `WithData` / `WithIfNotExists`) over the one-row-per-line vtab — `Create` hides the `USING lines(…)` argument string and its quoting, `Rows` returns `lineno, line` in order. Same pool-wide requirement (`ext/lines/auto`, or `RegisterFS` for a sandbox).

`rtree` is structured differently from the other extensions because the `rtree` and `geopoly` virtual tables are compiled into the underlying library — `CREATE VIRTUAL TABLE … USING rtree(…)` works with no registration. What needed adding is **custom geometry/query callbacks** for the R-Tree MATCH operator, which wrap `sqlite3_rtree_geometry_callback` / `sqlite3_rtree_query_callback`. Those need the connection's unexported `tls`/`db` handles, so the primitive lives in the root package as `(*Conn).RegisterRTreeGeometry` (single bounding-box overlap test) and `(*Conn).RegisterRTreeQuery` (the richer second-generation form that classifies each node as not/partly/fully within and assigns a visit-order score) — dispatched through static trampolines + an id registry, the same shape as the scalar-UDF machinery in `sqlite.go`. The `ext/rtree` package is then a convenience layer over that primitive. `Register(c)` installs a ready-made `circle(cx, cy, r)` geometry (`WHERE id MATCH circle(…)`), and `ext/rtree/auto` wires it pool-wide. A typed `rtree.Table` handle (`Create` / `Open` / `Insert` / `InsertPoint` / `Delete` / `Search` bounding-box / `SearchCircle` / `Name` / `Dimensions` / `Drop`, with `WithDimensions` / `WithInt32Coords` / `WithIfNotExists`) hides the `CREATE VIRTUAL TABLE … USING rtree(…)` column list and the overlap-predicate SQL, mirroring `vec.Table` / `csv.Table`. Because the rtree module is built in, the Table needs no pool-wide registration to create, insert, or run a bounding-box `Search` — only `SearchCircle` (the geometry) does. Unlike the ncruces `ext/rtree` (which loads a precompiled WASM module and so has nothing to port to a transpiled-C build), this is a native binding to the built-in C R-Tree.

## Scalar UDFs (pure Go)

| ext | LoC (est) | Upstream | Status | Entry | Test pin |
|---|---|---|---|---|---|
| regexp | ~310 | [ncruces/ext/regexp](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/regexp) | ✓ landed | `ext/regexp` + `ext/regexp/auto` | `ext/regexp/regexp_test.go` |
| encode | ~120 | [sqlean crypto](https://github.com/nalgeon/sqlean) (codec half) | ✓ landed | `ext/encode` + `ext/encode/auto` | `ext/encode/encode_test.go` |
| text | ~110 | [sqlean text](https://github.com/nalgeon/sqlean) | ✓ landed | `ext/text` + `ext/text/auto` | `ext/text/text_test.go` |
| fuzzy | ~310 | [sqlean fuzzy](https://github.com/nalgeon/sqlean) | ✓ landed (leven / damerau / hamming / jaro / jaro_winkler / soundex / caverphone; phonetic-hash deferred — ambiguous algorithm) | `ext/fuzzy` + `ext/fuzzy/auto` | `ext/fuzzy/fuzzy_test.go`, `caverphone_test.go` |
| decimal | ~200 | [sqlean decimal](https://github.com/nalgeon/sqlean) | ✓ landed (add/sub/mul/div/cmp/neg/abs/round/floor/ceil + decimal_sum aggregate, exact via math/big) | `ext/decimal` + `ext/decimal/auto` | `ext/decimal/decimal_test.go` |
| money | ~120 | [sqlean (currency)](https://github.com/nalgeon/sqlean) | ✓ landed (fixed 2-dp add/sub/mul + thousands-separator format, shared bigdec backend) | `ext/money` + `ext/money/auto` | `ext/money/money_test.go` |
| time | ~170 | [sqlean time](https://github.com/nalgeon/sqlean) | ✓ landed (now/unix/from_unix/add/diff/part/trunc/format over Go time; package `timeext`) | `ext/time` + `ext/time/auto` | `ext/time/time_test.go` |
| eval | ~110 | [sqlean define](https://github.com/nalgeon/sqlean) (eval half) | ✓ landed (dynamic SQL on the calling conn; persistent `define()` UDF-creation deferred — conflicts with SQLite's active-statement rule) | `ext/eval` + `ext/eval/auto` | `ext/eval/eval_test.go` |
| uuid | ~420 | [ncruces/ext/uuid](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/uuid) | ✓ landed | `ext/uuid` + `ext/uuid/auto` | `ext/uuid/uuid_test.go`, `v2_test.go` |
| hash | ~190 | [ncruces/ext/hash](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/hash) | ✓ landed | `ext/hash` + `ext/hash/auto` | `ext/hash/hash_test.go` |
| ipaddr | ~150 | [ncruces/ext/ipaddr](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/ipaddr) | ✓ landed | `ext/ipaddr` + `ext/ipaddr/auto` | `ext/ipaddr/ipaddr_test.go` |
| zorder | ~120 | [ncruces/ext/zorder](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/zorder) | ✓ landed | `ext/zorder` + `ext/zorder/auto` | `ext/zorder/zorder_test.go` |

### Scalar edge cases

| ext | Behavior | Test pin |
|---|---|---|
| regexp | an optional group that took no part in the match is no match (`regexp_instr` 0, `regexp_substr` ''); a negative subexpr is an error, a subexpr past the group count no match (both panicked) | `TestRegexp_UnmatchedGroupAndNegativeSubexpr` |
| encode | `decode(…, 'ascii85')` expands each `z` to four zero bytes in full (it truncated) | `TestDecode_Ascii85ZeroGroups` |
| hash, text, fuzzy, encode, regexp, ipaddr, zorder, fileio, blobio, eval, unicode | a NULL in any argument returns NULL (`md5(NULL)` hashed '', `levenshtein(NULL, 'abc')` was 3, `x REGEXP NULL` matched, `ipfamily(NULL)` failed to parse, `upper('a', NULL)` rejected the locale); `uuid_*` still reject NULL by design; shared `ext/internal/strict` wrapper | `TestHash_NullInNullOut`, `TestText_NullInNullOut`, `TestFuzzy_NullInNullOut`, `TestEncode_NullInNullOut`, `TestRegexp_NullInNullOut`, `TestIPAddr_NullInNullOut`, `TestZOrder_NullInNullOut`, `TestFileio_NullInNullOut`, `TestBlobio_NullInNullOut`, `TestEval_NullReturnsNull`, `TestUnicode_NullOptionalArgs`, `ext/internal/strict` `TestFunc` |
| decimal, money, time | a NULL in any argument returns NULL, not only in the value (`decimal_round('1.25', NULL)` was '1', `time_add(t, NULL)` an error) | `TestNullArgumentsReturnNull` (each package) |
| decimal, money | TEXT input must be a decimal number: `0x10`, `1/3`, `1_000` are errors (they parsed as 16, a fraction, 1000); a result that rounds to zero has no sign (`money('-0.001')` was '-0.00', `decimal_div('-1', '3e40')` '-0'); `decimal_round` takes at most 1000 places | `TestDecimal_StrictInputAndRounding`, `TestMoney_NoNegativeZero` |
| time | `time_trunc` counts from Go's zero time, so weeks align to Monday (the doc named the Unix epoch) | `TestTime_TruncAlignsToZeroTime` |
| unicode | the opt-in LIKE override returns NULL for a NULL operand or ESCAPE (it returned 0 or 1) | `TestUnicode_LikeNull` |
| fuzzy | `damerau_levenshtein` keeps three rows, not the full matrix (memory linear in the shorter string) | `TestDamerauMatchesFullMatrix`, `TestDamerauMemoryIsLinear` |

`uuid` covers every RFC 4122 / DCE version: v1, v2 (DCE Security, via `uuid(2, domain, id)` with `uuid_extract_domain` / `uuid_extract_id`), v3, v4, v5, v6, v7, plus parsing, formatting, and version/timestamp extraction. The v2 id is supplied explicitly rather than read from the process (`os.Getuid`/`Getgid`), keeping generation portable and deterministic.

## Aggregates / windows (pure Go)

| ext | LoC (est) | Upstream | Status | Entry | Test pin |
|---|---|---|---|---|---|
| stats | ~960 | [ncruces/ext/stats](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/stats) | ✓ landed | `ext/stats` + `ext/stats/auto` | `ext/stats/stats_test.go` |
| unicode | ~280 | [ncruces/ext/unicode](https://pkg.go.dev/github.com/ncruces/go-sqlite3/ext/unicode) | ⚠ partial | `ext/unicode` + `ext/unicode/auto` | `ext/unicode/unicode_test.go` |

### Aggregate edge cases

| ext | Behavior | Test pin |
|---|---|---|
| stats | a NaN or infinite position in `percentile` / `percentile_cont` / `percentile_disc` is an out-of-range error (NaN indexed with `int(NaN)`) | `TestStats_PercentileNonFinitePosition` |
| stats | `every` / `some` judge TEXT and BLOB by their leading number, as SQLite's WHERE does ('false' counted as true); checked against `CASE WHEN v` | `TestStats_EveryTextTruthiness` |
| stats | `cbrt(NULL)` and `cot(NULL)` are NULL (`cbrt` gave 0) | `TestStats_ScalarNull` |
| decimal | `decimal_sum` is a window function with an exact inverse, so sliding frames work (they failed with "aggregate does not support window inverse"); over no values, or only NULLs, it is NULL, like `sum()` (it was '0') | `TestDecimal_SumSlidingWindow`, `TestDecimal_SumOfNothingIsNull` |

`unicode` is ⚠ partial because the REGEXP override is intentionally not registered (would conflict with `ext/regexp`'s richer surface) and the `icu_load_collation` SQL-side helper isn't exposed (collations register through Go-side [unicode.RegisterLocaleCollation] instead). Auto-registration intentionally leaves SQLite's LIKE built-in alone to preserve the LIKE optimization; opt in via [unicode.RegisterLike] = true or [unicode.RegisterLikeOnly].

## Fuzzy text matching

| ext | LoC (est) | Upstream | Status | Entry | Test pin |
|---|---|---|---|---|---|
| spellfix1 | ~780 | [SQLite spellfix1](https://sqlite.org/spellfix1.html) | ✓ landed (Go-native re-implementation, + typed `Vocab` API) | `ext/spellfix1` + `ext/spellfix1/auto` | `ext/spellfix1/spellfix1_test.go`, `vocab_test.go` |

`spellfix1` is a Go-native re-implementation rather than a transpilation of the C `spellfix1.c` — same SQL surface (`CREATE VIRTUAL TABLE x USING spellfix1`, `INSERT INTO x(word [, rank])`, `SELECT word, distance FROM x WHERE word MATCH ?`), simpler internals. Uses Soundex for phonetic grouping and Damerau-Levenshtein with early-exit for distance ranking. Persists vocabulary in a `<vtab>_storage` shadow table (survives `db.Close()` / reconnect), now `UNIQUE` on `word` so inserts dedupe (`INSERT OR IGNORE`). A typed `spellfix1.Vocab` handle (`Create` / `Open` / `Add` / `AddMany` / `Size` / `Correct` / `CorrectSQL` / `Drop`, with `WithIfNotExists` / `WithMaxDistance` / `WithLimit`) mirrors `vec.Table` and `fts.Index` so callers can avoid hand-written SQL; it requires the module pool-wide (blank-import `ext/spellfix1/auto`). What's NOT ported: non-Latin transliteration (Cyrillic / Greek), the `editdist3` custom cost-matrix API, the Russian-language phonetic encoder. Users who need full upstream parity should wait for modernc to transpile spellfix1.c or open an issue.

## Skipped (overlap with existing surface)

| ext | Reason |
|---|---|
| serdes | Root package already exposes `(*Conn).Serialize` / `Deserialize`. |
| vec1 | Sub-package `vec/` over `sqlite-vec` provides a richer typed surface. |
| vsv | `ext/csv` already covers it: `comma=` (any delimiter), `schema=` (per-column affinity so numeric fields read back typed), and `skip=N` (drop leading banner rows). A separate package would be ~90% duplication. |

## Registration shape

Two entry styles per extension; consumers pick whichever fits their wiring:

```go
// Explicit — register on a specific conn (the per-conn idiom for hooks).
import "gosqlite.org/ext/regexp"
regexp.Register(c)

// Implicit — blank-import auto-wires via ConnectHook on every open.
import _ "gosqlite.org/ext/regexp/auto"
```

The explicit form is the canonical entry; the blank-import `auto` sub-package is a thin shim that calls `Register` from a `ConnectHook` so registration survives connection pool churn.

## Adding a new extension

1. Pick the upstream ncruces module from [`ncruces/go-sqlite3/ext/<name>`](https://github.com/ncruces/go-sqlite3/tree/main/ext).
2. Translate to our `(*Conn).RegisterFunc` / `RegisterAggregator` / `RegisterWindowFunction` / vtab helper APIs. Don't copy upstream verbatim; the runtime is different.
3. Ship `ext/<name>/<name>.go` + `<name>_test.go` + `doc.go` + `ext/<name>/auto/auto.go`.
4. Add a row to the relevant table above; flip status to ✓ landed once tests and lint pass.
5. Add/update the matching [`skills/`](../../skills/) entry and the relevant [`docs/`](../../docs/) page so consumer agents and humans find it.
6. Optional: drop a runnable example under `examples/ext-<name>/`.

Last reviewed against ncruces/go-sqlite3 main on 2026-06-14.
