# Coverage: fts (SQLite FTS5)

Last reviewed against SQLite FTS5 (via the modernc/sqlite pin in `go.mod`) on 2026-05-29.

Underlying FTS5 docs: https://www.sqlite.org/fts5.html

## Status legend

- **✓ typed** — exposed by this module's `fts/` package and exercised by a test in `fts/*_test.go`.
- **✓ raw** — works via raw SQL through this driver; a `raw_test.go` test exercises the documented pattern.
- **⚠ inherited** — present in the SQLite engine FTS5 ships with; reachable via raw SQL, untested in this repo.
- **✗** — not implemented or out of scope.

## Index creation

`CREATE VIRTUAL TABLE name USING fts5(col1, col2, ..., option=value, ...)`.

### Lifecycle

| Feature | Status | Test | Notes |
|---|---|---|---|
| `fts.New[K, V](ctx, db, name, opts)` | ✓ typed | `TestNew_DefaultOptions` | Errors with `ErrAlreadyExists` (wrapped) when the table already exists. |
| `fts.New(..., fts.WithIfNotExists())` idempotent | ✓ typed | `TestNew_WithIfNotExists_Succeeds` | Schema mismatch is NOT validated under WithIfNotExists. |
| `fts.ErrAlreadyExists` sentinel for `errors.Is` | ✓ typed | `TestNew_DefaultFailsOnSecondCall` |
| `fts.Open[K, V]` for an existing table | ✓ typed | `TestOpen_ExistingTable` | Caller asserts column list. |

### Column declaration

| Feature | Status | Test | Notes |
|---|---|---|---|
| Single visible column (default `value`) | ✓ typed | `TestNew_DefaultOptions` | `fts.New[K, V](ctx, db, name, fts.Options{})`. |
| Multiple visible columns via `Options.Columns` | ✓ typed | `TestIndex_MultiColumn`, `TestSearch_RankingWithColumnWeights` | `Match.Value` holds the first column; `Match.Extras[name]` holds the rest. |
| `UNINDEXED` columns via `Options.ColumnsRich []ColumnSpec` | ✓ typed | `TestColumnSpec_UnindexedAcceptedInCreate`, `TestColumnSpec_UnindexedFilterableViaWithFilter`, `TestColumnSpec_UnindexedNotMatchable`, `TestColumnSpec_BackwardCompat_StringList`, `TestColumnSpec_SyncTriggers_CopyUnindexed` | Per-column `Unindexed bool` flag. UNINDEXED columns are stored but not tokenized; reach them via `WithFilter` (matching skips them). |

### Index options

| Option | Status | Test | Notes |
|---|---|---|---|
| `tokenize='unicode61 ...'` | ✓ typed | `TestTokenizer_Unicode61_RemoveDiacritics`, `TestTokenizer_OptionsTakeEffect` | `Unicode61{RemoveDiacritics, KeepDiacritics, Categories, Tokenchars, Separators}`. |
| `remove_diacritics 0` (keep diacritics) | ✓ typed | `TestTokenizer_KeepDiacritics` | `Unicode61{KeepDiacritics: true}`; `RemoveDiacritics: 0` means FTS5's default (1), so it can't express this. `New` rejects a `RemoveDiacritics` outside 0-2 and one combined with `KeepDiacritics`. |
| `tokenize='ascii ...'` | ✓ typed | `TestTokenizer_Ascii`, `TestTokenizer_OptionsTakeEffect` | `Ascii{Tokenchars, Separators}`. |
| `tokenize='porter ...'` | ✓ typed | `TestTokenizer_Porter`, `TestTokenizer_OptionsTakeEffect` | `Porter{Base Tokenizer}` — wraps any base tokenizer. |
| `tokenize='trigram ...'` | ✓ typed | `TestTokenizer_Trigram` | `Trigram{CaseSensitive}`. |
| Custom Go tokenizer | ✓ raw | `TestRegisterFTS5Tokenizer` (root pkg) | `(*sqlite.Conn).RegisterFTS5Tokenizer(name, factory)` registers a Go `FTS5Tokenizer` via the `fts5_api` `xCreateTokenizer` handshake; reference it as `tokenize='name'`. Per-connection (pin the pool). No other pure-Go driver offers this. |
| `prefix='2 3 4'` | ✓ typed | covered transitively via `Options.Prefix` | Pre-computes prefix-match indexes for the listed lengths. |
| `content='source_table'` (external content) | ✓ typed | `TestExternal_ContentTable` | `Options.External{ContentTable, ContentRowid}`. |
| `content_rowid='col'` | ✓ typed | same | Maps the external rowid. |
| External-content sync triggers (`SyncInsert\|SyncUpdate\|SyncDelete`) | ✓ typed | `TestExternal_SyncTriggers_Insert`, `_Update`, `_Delete`, `_PartialMode`, `_Idempotent` | `Options.External.SyncTriggers` auto-installs `CREATE TRIGGER IF NOT EXISTS` on the source table for the requested ops. Deterministic naming: `<fts>_{ai\|au\|ad}`. |
| `content=''` (contentless) | ✓ typed | `TestContentless_RowidsOnly` | `Options.Contentless = true`. |
| `contentless_delete=1` | ✓ typed | `TestContentless_DeleteSupported` | `Options.ContentlessDelete = true`. |
| `detail=full` (default) | ✓ typed | — | `Options.Detail = fts.DetailFull` or zero. |
| `detail=column` | ✓ typed | — | `Options.Detail = fts.DetailColumn`. |
| `detail=none` | ✓ typed | — | `Options.Detail = fts.DetailNone`. |
| `Options.Detail` validation | ✓ typed | `TestNew_RejectsInvalidDetail` | `New` accepts only `""`, `full`, `column` and `none`; the value used to be spliced raw into the CREATE VIRTUAL TABLE, so a crafted one ran its own SQL. |
| `columnsize=0` | ✓ raw | `TestRaw_ColumnsizeZero` | Disables per-column-size tracking; tradeoff for ranking quality. Not in typed `Options`. |

## Query operators

The MATCH right-hand side. Our query builder lives in `fts/query.go`; direct string assertions for each builder live in `fts/query_test.go`.

| Operator | Status | Test |
|---|---|---|
| Single token | ✓ typed | `TestBuild_Term`, `TestNew_DefaultOptions` |
| Phrase (adjacent tokens) | ✓ typed | `TestBuild_Phrase`, `TestQuery_Phrase` |
| Prefix (`"term"*`) | ✓ typed | `TestBuild_Prefix`, `TestQuery_Prefix` |
| `AND` | ✓ typed | `TestBuild_And`, `TestQuery_And` |
| `OR` | ✓ typed | `TestBuild_Or`, `TestQuery_Or` |
| `NOT` (binary) | ✓ typed | `TestBuild_Not_Single`, `TestBuild_Not_MultipleNegatives`, `TestQuery_Not` |
| `NEAR(t1 t2, N)` | ✓ typed | `TestBuild_Near` |
| Column-scoped (`"col": query`) | ✓ typed | `TestBuild_Column`, `TestIndex_MultiColumn`, `TestColumnNameIsQuoted` |
| Column-set (`{"col1" "col2"} : query`) | ✓ typed | `TestQuery_ColumnSetBuild`, `TestColumnNameIsQuoted` (`ColumnSet`) |
| Initial-token (`^token`) | ✓ typed | `TestQuery_InitialToken` (`InitialToken`) |
| Raw passthrough | ✓ typed | `TestBuild_Raw` |
| Adversarial-input quoting (embedded quotes, operator keywords, column filters) | ✓ typed | `TestBuild_Term`, `TestBuild_Phrase`, `TestBuild_Prefix`, `TestQuery_PrefixIsLiteral`, `TestColumnNameIsQuoted` |
| Input with no token characters (`""`, `"-"`) matches nothing, without an error; a NUL counts as a space | ✓ typed | `TestDegenerate_EmptyTermAndPhrase`, `TestQuery_PrefixIsLiteral` |
| `And()`, `Or()`, `Near(n)` with no terms and `ColumnSet(nil, q)` match nothing, without an error | ✓ typed | `TestBuild_EmptyCombinations`, `TestSearch_EmptyCombinations` |

## Search options

Applied via `Search(ctx, query, opts...)` and `SearchSlice(...)`.

| Option | Status | Test | Notes |
|---|---|---|---|
| `WithLimit(n)` | ✓ typed | `TestSearch_LimitOffset` |
| `WithOffset(n)` | ✓ typed | `TestSearch_LimitOffset`, `TestSearch_OffsetWithoutLimit` |
| `WithRanking()` (default BM25) | ✓ typed | `TestSearch_WithRanking` |
| `WithRanking(w1, w2, ...)` (per-column weights) | ✓ typed | `TestSearch_RankingWithColumnWeights` |
| `WithSnippet(col, before, after, ellipsis, tokens)` | ✓ typed | `TestSearch_SnippetAndHighlight` |
| `WithHighlight(col, before, after)` | ✓ typed | `TestSearch_SnippetAndHighlight` |
| Streaming iterator (`iter.Seq2`) with early-break | ✓ typed | `TestSearch_StreamingBreak` |
| `WithFilter(sql, args...)` AND'd onto MATCH | ✓ typed | `TestSearch_WithFilter`, `TestSearch_WithFilter_AndRanking`, `TestSearch_WithFilter_WrongColumn`, `TestSearch_WithFilter_BindArgs` |
| Custom projection / JOIN via `WithSelect` / `WithJoin` / `WithOrderBy` | ✓ typed | `TestSearchSQL_WithSelectJoinFilter`, `TestSearchSQL_WithOrderBy`, `TestSearch_RejectsWithSelect`, `TestSearch_RejectsWithJoin` | `Search` / `SearchSlice` reject these (row-shape mismatch); use `SearchSQL`. |
| `SearchSQL` returns `(sql, args, err)` for the caller to execute | ✓ typed | `TestSearchSQL_BasicShape` |
| Default `ORDER BY rank` qualified under a join | ✓ typed | `TestSearchSQL_JoinedRankColumnNotAmbiguous` | A joined table's own `rank` column no longer makes it ambiguous. |

## Auxiliary SQL functions

FTS5 exposes scalar/table-valued functions callable in SELECTs against an FTS5 table. We surface several via search options; others remain reachable through raw SQL.

| Function | Status | Test |
|---|---|---|
| `bm25(fts, w1, w2, ...)` | ✓ typed | exposed as `WithRanking(weights...)`; tested in `TestSearch_RankingWithColumnWeights` |
| `snippet(fts, col, before, after, ellipsis, tokens)` | ✓ typed | exposed as `WithSnippet`; tested |
| `highlight(fts, col, before, after)` | ✓ typed | exposed as `WithHighlight`; tested |
| `matchinfo(fts[, flags])` | ✗ | — | FTS3/FTS4 only — not exported by FTS5. Probe confirmed `no such function: matchinfo`. Use `bm25()` or a custom rank function instead. |
| `rank` column on the FTS5 table | ✓ raw | `TestRaw_RankColumn` | Equivalent to `bm25()` with default weights; asserted monotonic in ORDER BY rank. |

## Maintenance commands

Idiomatic FTS5 invocation: `INSERT INTO fts(fts) VALUES('command')`.

| Command | Status | Test | Notes |
|---|---|---|---|
| `'rebuild'` | ✓ typed | `TestExternal_ContentTable`, `TestContentless_*` (rebuild populates external/contentless indexes) |
| `'optimize'` | ✓ typed | `TestIndex_OptimizeAndMerge` |
| `'merge'`, with `rank` set to page count | ✓ typed | `TestIndex_OptimizeAndMerge` |
| `'delete-all'` | ✓ typed | `TestIndex_MaintenanceExtras` (`DeleteAll`; errors on non-contentless) | Clears a contentless / external-content index. |
| `'integrity-check'`, with `rank = 1` | ✓ typed | `TestIndex_MaintenanceExtras`, `TestExternal_DeleteAfterSourceGone`, `TestExternal_ReindexChangedRow`, `TestExternal_IntegrityCheckUnindexedRow` (`IntegrityCheck`); raw form in `TestRaw_IntegrityCheck` | `rank = 1` also checks an external-content index against its content table: entries a late `Delete` or a replacing `Insert` left behind, and content rows never indexed. A contentless index has no content to compare with. |
| `'delete'` (remove an entry by its indexed values) | ✓ typed | `TestExternal_DeleteAfterSourceGone`, `TestExternal_ReindexChangedRow`, `TestContentless_ReindexWithDeleteValues`, `TestDeleteValues_RefusedOnOrdinaryIndex` | `DeleteValues(ctx, old...)`. For external-content indexes whose source row changed or went, and plain contentless ones. FTS5 refuses it on ordinary and `contentless_delete=1` indexes. |
| `'rank'` (set default rank function) | ✓ typed | `TestIndex_MaintenanceExtras` (`SetRank`) | e.g. `SetRank(ctx, "bm25(10.0, 5.0)")`. |
| `'pgsz'`, `'crisismerge'`, `'automerge'` (tuning knobs) | ✓ raw | `TestRaw_PgszTuning`, `TestRaw_AutomergeAndCrisismerge` | Performance tuning. Raw SQL only. `usermerge` is accepted but not exercised here. |

## Vocabulary tables (fts5vocab)

Typed `fts.Vocab` over `CREATE VIRTUAL TABLE … USING fts5vocab(index, kind)` — a read-only view of the index's term dictionary for term-frequency analytics and autocomplete. Mirrors `spellfix1.Vocab`.

| Kind | Rows | Typed API | Test |
|---|---|---|---|
| `row` | term, document count, total occurrences | `NewVocab(…, VocabRow)` → `Terms` / `TopTerms` → `[]VocabTerm` | `TestVocab_RowAndTop` |
| `col` | per-term per-column counts | `VocabCol` → `Terms` (fills `Column`) | `TestVocab_ColAndInstance` |
| `instance` | one row per token occurrence (term, doc, col, offset) | `VocabInstance` → `Instances` → `[]Occurrence` | `TestVocab_ColAndInstance` |
| Over a `detail=column` / `detail=none` index | what the index doesn't record is NULL | `Occurrences` / `Offset` -1, `Column` empty under `none`; `Terms` orders by count, then documents | `TestVocab_LowDetailIndexes` |
| Idempotent create + Drop | — | `WithVocabIfNotExists`, `ErrVocabAlreadyExists`, `Drop` | `TestVocab_IdempotentAndDrop` |

## Insert / delete

| Operation | Status | Test | Notes |
|---|---|---|---|
| `INSERT INTO fts (rowid, col, ...) VALUES (...)` (single tx) | ✓ typed | `TestNew_DefaultOptions` |
| Batch insert in a single transaction | ✓ typed | covered transitively (Insert wraps in `BeginTx`) |
| `DELETE FROM fts WHERE rowid = ?` | ✓ typed | `TestIndex_Delete`, `TestContentless_DeleteSupported` | On an external-content index it must run while the source row still holds the indexed values; afterwards use `DeleteValues`. |
| `INSERT OR REPLACE` replaces an indexed key | ✓ typed | `TestInsert_ReplaceByIndexKind`, `TestExternal_ReindexChangedRow`, `TestContentless_ReindexWithDeleteValues` | Only on ordinary and `contentless_delete=1` indexes. External-content and plain contentless indexes keep the old tokens; remove them with `DeleteValues` first. |
| `UPDATE fts SET col = ? WHERE rowid = ?` | ✓ raw | `TestRaw_UpdateRow` | Works via raw SQL; no typed `Update`. |

## Observability

| Feature | Status | Test |
|---|---|---|
| `Wrap(idx, WithLogger(slog.Logger))` | ✓ typed | `TestObservable_RecorderAndLogger` |
| `Wrap(idx, WithRecorder(Recorder))` | ✓ typed | `TestObservable_RecorderAndLogger`, `TestObservable_SearchErrorRecorded` |
| No-op wrapping | ✓ typed | `TestObservable_NoOpWithoutOptions` |
| Recorder receives error on failed op | ✓ typed | `TestObservable_SearchErrorRecorded` |

## Known gaps worth flagging

- **Custom Go tokenizers** are exposed via the root-package `(*sqlite.Conn).RegisterFTS5Tokenizer` (the `fts5_api` `xCreateTokenizer` binding) — not through this typed `fts/` package, since registration needs the raw connection. The four built-in tokenizers (Unicode61, Ascii, Porter, Trigram) remain typed here.
- **`matchinfo()` is not an FTS5 function.** It existed in FTS3/FTS4 and is intentionally not carried over; `bm25()` (or a custom rank function) replaces it. Confirmed via probe: SQLite returns `no such function: matchinfo`.
- **No typed Update.** FTS5 supports `UPDATE` on rowid (`TestRaw_UpdateRow`); we don't surface it. Delete+Insert in a transaction is the supported typed pattern today.

## SQLType constraint

`Index[K, V]` is generic over the key and value types. Both must satisfy `fts.SQLType`:

```go
type SQLType interface {
    ~string | ~[]byte | ~int | ~int32 | ~int64 | ~uint | ~uint32 | ~uint64 | ~float32 | ~float64
}
```

Pure compile-time constraint; no test needed (the type system enforces it). If you try `fts.New[struct{}, ...]`, the code doesn't compile. Named types over these work too.

| Conversion | Status | Test |
|---|---|---|
| Integer keys of every width round-trip exactly (no float64 detour), named types included | ✓ typed | `TestSearchPreservesInt64RowidAbove2_53`, `TestKeysAbove2_53ForEveryIntegerType` |
| A rowid that doesn't fit `K` is an error from Search, never wrapped or saturated | ✓ typed | `TestKeyOverflowIsAnError` |

## Verification recipe

```sh
just test ./fts/...
just example fts-search
```

When SQLite bumps inside modernc, FTS5 features can grow. The `MAJOR.MINOR` of the SQLite version that shipped a given feature is the trigger to revisit this matrix; check the [FTS5 changelog section](https://www.sqlite.org/fts5.html#changes) on each modernc bump.

## See also

- [`../examples/features/search/fts-search/`](../../examples/features/search/fts-search/) — raw `fts.Index`.
- ORM-level FTS5 (declarative tags + `AutoMigrate` + typed search) lives in the **liteorm** project; the old `fts/gorm` sidecar plugin was removed.

---

Last reviewed against SQLite FTS5 (bundled in modernc.org/sqlite) on 2026-05-29.
