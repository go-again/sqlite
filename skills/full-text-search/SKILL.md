---
name: full-text-search
description: Use when adding keyword, full-text, or FTS5/BM25 search to a Go app with gosqlite — the typed fts.Index[K, V] API, tokenizers (incl. custom Go tokenizers), query builder, ranking, snippet/highlight.
---

# Full-text search (FTS5)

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
	fts.WithRanking(),                              // BM25
	fts.WithSnippet("value", "[", "]", "…", 8))
```

- **Index type params:** `fts.New[K, V]` — `K` is the row key type, `V` the stored value type.
- **Tokenizers:** `fts.Porter`, `fts.Unicode61{RemoveDiacritics: 2, Tokenchars: "-_"}`, `fts.Ascii`, `fts.Trigram`. Unicode61 removes diacritics by default; set `KeepDiacritics: true` to keep them. For CJK / stemming / synonyms, register a **custom Go tokenizer** via `(*Conn).RegisterFTS5Tokenizer`: `fts.Options.Tokenizer` takes only the built-ins, so create the table with raw SQL (`USING fts5(body, tokenize='name')`), register the tokenizer on every connection that uses it (a `Driver.RegisterConnectionHook`), and wrap the table with `fts.Open`.
- **Query builder:** `fts.Term`, `fts.And/Or/Not`, phrase, NEAR, prefix, column filters — compose in Go, no raw MATCH strings. `fts.Term`, `fts.Phrase`, `fts.Prefix` and the column names of `fts.Column`/`fts.ColumnSet` are quoted, so user input can go in as is; `fts.Raw` is not. Several words in one `Term` or `Prefix` form a phrase (adjacent, and only on a `DetailFull` index); for words anywhere in the row, combine them: `fts.And(fts.Term("quick"), fts.Prefix("fo"))`. An empty combination (`fts.And()`, `fts.Or()`) matches nothing.
- **Options:** `fts.WithRanking()`, `fts.WithSnippet(...)`, `fts.WithHighlight(...)`, `fts.WithLimit(n)` / `WithOffset(n)` (each works alone), `fts.WithFilter(sql, args...)`.
- **Content modes:** in-table (the default), external-content (`Options.External`), or contentless (`Options.Contentless`). `Options.Detail` takes only `DetailFull`, `DetailColumn` or `DetailNone` (or empty); `New` refuses anything else. Keys match exactly.
- **Keeping in step:** on an external-content index, `Delete` must run while the source row still holds its indexed values; afterwards use `DeleteValues` with an `Attr` holding the key and the values it was indexed with (the `SyncUpdate` / `SyncDelete` triggers do). A contentless index without `ContentlessDelete` refuses `Delete`; use `DeleteValues` with the exact indexed values. `IntegrityCheck` also compares an external index with its content table.
- **Vocab / autocomplete:** `fts.NewVocab(...)` exposes term and document counts (`Terms`, `TopTerms`, `Instances`); filter `Terms` by prefix for autocomplete. On a `DetailColumn` / `DetailNone` index, what the index doesn't record reads as -1 or `""`.

Tokenizers are applied symmetrically to both the indexed document and the query, so a reversible transform is invisible to MATCH — inspect indexed terms via fts5vocab if a custom tokenizer behaves unexpectedly. Each emitted token carries the `[start, end)` byte offsets of its source span, which snippet and highlight use.

With gorm, build the index over the `*sql.DB` from `gormDB.DB()` — see [`gorm/examples/fts`](../../gorm/examples/fts/main.go). To combine with vector search, see `hybrid-search`. Full reference: [`docs/guides/full-text-search.md`](../../docs/guides/full-text-search.md).
