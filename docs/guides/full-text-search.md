---
title: Full-text search
description: Typed FTS5 Index[K, V] — tokenizers (incl. custom Go tokenizers), query builder, BM25 ranking, snippet/highlight, vocab.
sidebar:
  order: 6
---

# Full-text search

The `fts/` sub-package is a typed `Index[K, V]` over FTS5.

```go
import (
	_ "gosqlite.org"
	"gosqlite.org/fts"
)

idx, _ := fts.New[int64, string](ctx, db, "docs", fts.Options{
	Tokenizer: fts.Porter{Base: fts.Unicode61{RemoveDiacritics: 2}},
})
idx.Insert(ctx, fts.Attr[int64, string]{Key: 1, Value: "the quick brown fox"})

matches, _ := idx.SearchSlice(ctx, fts.Term("fox"),
	fts.WithRanking(),
	fts.WithSnippet("value", "[", "]", "…", 8))
```

Runnable: [`examples/features/search/fts-search/`](../../examples/features/search/fts-search/main.go).

## Capabilities

- **Tokenizers:** Porter, Unicode61, Ascii, Trigram through `fts.Options.Tokenizer`. Unicode61 removes diacritics by default (`RemoveDiacritics` 1 or 2 picks how); set `KeepDiacritics` to keep them, so `café` and `cafe` are different tokens. **Custom Go tokenizers** via `(*Conn).RegisterFTS5Tokenizer` can do things the built-ins can't (e.g. split `getUserName` into `user`/`name` — see [`examples/features/search/fts-tokenizer/`](../../examples/features/search/fts-tokenizer/main.go)). `fts.Options.Tokenizer` takes only the built-ins, and a Go tokenizer is registered per connection, so create the table with raw SQL (`USING fts5(body, tokenize='name')`) on a connection that registered it, register it on every connection that will use the table (a `Driver.RegisterConnectionHook` does that pool-wide), then wrap the table with `fts.Open`.
- **Query builder:** compose MATCH expressions in Go (`fts.Term`, AND/OR/NOT, phrase, NEAR, column filters, prefix). An empty combination — `And()`, `Or()`, `Near` with no terms, `ColumnSet(nil, q)` — matches nothing rather than failing.
- **Ranking:** BM25 via `WithRanking`.
- **Snippet / highlight:** `WithSnippet` / `WithHighlight`.
- **Paging:** `WithLimit` / `WithOffset`, each usable alone.
- **Content modes:** in-table (the default: the index keeps its own copy of the text), external-content (`Options.External`, indexing a table you own), or contentless (`Options.Contentless`). `Options.Detail` takes only `DetailFull`, `DetailColumn` or `DetailNone` (or empty, for FTS5's default); `New` refuses any other value.
- **Keys:** any integer key type round-trips exactly, `int64` and `uint64` above 2^53 included, as do named key types; a rowid that doesn't fit `K` is an error from the search, not a rounded key.
- **Vocab:** `fts.Vocab` exposes term and document counts from the FTS5 vocabulary tables (`Terms`, `TopTerms`, `Instances`); filter `Terms` for prefix autocomplete — see [`examples/features/search/fts-vocab/`](../../examples/features/search/fts-vocab/main.go). On a `DetailColumn` or `DetailNone` index, what the index doesn't record reads as -1 (counts, offsets) or `""` (columns).

## Keeping an index in step

On an ordinary index, and a contentless one with `ContentlessDelete`, `Insert` of a key already indexed replaces it and `Delete(keys...)` removes it. The other indexes can't look an entry's tokens up for themselves:

- **External-content.** FTS5 finds the tokens to remove by reading the row from your content table, so `Delete` must run while that row still holds the values it was indexed with — before you change or delete it. Afterwards, remove the entry with `DeleteValues`, passing the values it was indexed with; the `SyncUpdate` / `SyncDelete` triggers do exactly that. An `Insert` over a key whose source row changed leaves the old entry too, so re-index with `DeleteValues` then `Insert`. An entry left behind makes a later matching search fail with `SQLITE_CORRUPT_VTAB`; `IntegrityCheck` compares the index with the content table and reports it, and `Rebuild` repairs it.
- **Contentless** (without `ContentlessDelete`). The index keeps no copy of the text, so `Delete` is refused; use `DeleteValues` with the exact indexed values. Wrong values corrupt the index, and with no content to compare, `IntegrityCheck` can't tell.

The full matrix of index options, query operators, search options, auxiliary functions, maintenance commands, and tokenizers is in [`dev/coverage/fts.md`](../../dev/coverage/fts.md). For combining lexical + vector results, see [Hybrid search](hybrid-search.md); for full-text search inside an ORM, see [LiteORM](https://liteorm.org).
