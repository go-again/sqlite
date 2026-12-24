---
title: Vector search
description: Typed sqlite-vec KNN — vec.Table, embeddings, distance metrics, encodings, quantization, and metadata filters.
sidebar:
  order: 5
---

# Vector search

The `vec/` sub-package is a typed `Table` API over [sqlite-vec](https://github.com/asg017/sqlite-vec) (bundled by `modernc.org/sqlite/vec`). Blank-importing `vec` auto-registers the extension on every connection.

```go
import (
	_ "gosqlite.org"
	"gosqlite.org/vec"
)

tbl, _ := vec.Create(ctx, db, "docs", 8, vec.Options{Metric: vec.Cosine})
tbl.BatchInsert(ctx, items)
for m, err := range tbl.KNN(ctx, query, 5) { // streaming iter.Seq2
	if err != nil { return err }
	fmt.Println(m.Rowid, m.Distance)
}
```

`KNNSlice` is the non-streaming form. Runnable: [`examples/features/search/vec-search/`](../../examples/features/search/vec-search/main.go).

## Capabilities

- **Metrics:** L2, Cosine, L1, Hamming.
- **Encodings:** JSON, binary, and quantized `int8` / `bit` for compact storage.
- **Columns:** metadata, partition-key, and auxiliary columns, plus `chunk_size` tuning.
- **Filtering:** `WithFilter(predicate, args...)` pushes a non-vector constraint into the KNN query. vec0 applies it while it searches, so the k results are the k nearest rows that pass it. It accepts comparisons on metadata and partition columns, `IN` on a text or integer metadata column, and `IN` with two or more values on `rowid` or on a keyed table's key, combined with `AND`. Any other predicate (a range on `rowid`, `LIKE`, `IS NULL`, anything on an auxiliary column) fails the query rather than being applied after the top-k. The `WithFilter` doc comment has the full list.
- **Keyed tables:** `KeyedTable[K]` keys the search on a string / UUID instead of an int rowid — see [`examples/features/search/vec-keyed/`](../../examples/features/search/vec-keyed/main.go).
- **Escape hatch:** `KNNSQL` returns the generated SQL if you need to compose it by hand. `WithSelect`, `WithJoin` and `WithOrderBy` work only there; `KNN` and `KNNSlice` refuse them with an error.

## Quirks worth knowing

- `INSERT OR REPLACE` is **not** honored by vec0 — use `(*Table).Update` for in-place replacement. `Update` also works on `Int8` and `Bit` tables, where it deletes and reinserts the row (keeping its other column values) in one `BEGIN IMMEDIATE` transaction.
- Metadata / partition columns reject `NULL` (only auxiliary columns allow it).
- Embeddings holding a NaN or an infinity are refused, since every distance against them would be NaN or infinite.
- `bit[N]` needs `N % 8 == 0`; `Options.ChunkSize` must be 0 (the sqlite-vec default) or a positive multiple of 8. `CreateKeyed` honors `ChunkSize` and refuses `Columns`, since a keyed table has no metadata, partition or auxiliary columns.
- On a string-keyed table, an `IN` list on the key matches nothing at all if any listed key isn't in the table, so list only stored keys.
- vec0 picks its k nearest rows before a `WithJoin` join, so a filter on the joined table narrows those k rows rather than the search and can return fewer than k rows, or none. Filter on vec0 metadata or partition columns to narrow the search itself. `WithOrderBy` reorders those same k rows.
- `L2` is plain Euclidean distance (the square root of the sum of squared differences), matching vec0's default.
- The `LIMIT`/`k` is inlined as a literal because sqlite-vec's planner needs it visible.

The full matrix of column options, metrics, encodings, and KNN forms is in [`dev/coverage/vec.md`](../../dev/coverage/vec.md). For combining vector + lexical results, see [Hybrid search](hybrid-search.md). For vector search inside an ORM, see [LiteORM](https://liteorm.org).
