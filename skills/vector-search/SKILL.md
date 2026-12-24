---
name: vector-search
description: Use when adding semantic, similarity, embedding, or KNN vector search to a Go app with gosqlite — the typed vec.Table API over sqlite-vec, distance metrics, encodings, quantization, and metadata filters.
---

# Vector search (sqlite-vec)

Blank-importing `vec` auto-registers the sqlite-vec extension on every connection.

```go
import (
	_ "gosqlite.org"
	"gosqlite.org/vec"
)

tbl, _ := vec.Create(ctx, db, "docs", 8, vec.Options{Metric: vec.Cosine})
tbl.BatchInsert(ctx, []vec.Row{{Rowid: 1, Embedding: []float32{...}}})

for m, err := range tbl.KNN(ctx, query, 5) { // streaming iter.Seq2
	if err != nil { return err }
	fmt.Println(m.Rowid, m.Distance)
}
hits, _ := tbl.KNNSlice(ctx, query, 5) // non-streaming
```

- **Metrics:** `vec.L2` (plain Euclidean, the default), `vec.Cosine`, `vec.L1`, `vec.Hamming`.
- **Encodings:** `vec.Options{Encoding: vec.Binary}` or `vec.Int8` / `vec.Bit` for compact storage. int8 needs values in [-1, 1]; `bit[N]` needs `N%8==0`.
- **Metadata filter:** `tbl.KNNSlice(ctx, q, k, vec.WithFilter("lang = ?", "en"))`. vec0 applies it during the search, so the k results are the k nearest that pass. Accepted: comparisons on metadata/partition columns, `IN` on text/integer metadata, `IN` with two or more values on `rowid` or a keyed table's key, joined with `AND`. Anything else (`rowid` range, `LIKE`, `IS NULL`, an auxiliary column) fails the query.
- **String/UUID keys:** `vec.CreateKeyed[string](...)` → `KeyedTable[string]`. It honors `ChunkSize` and refuses `Columns`. On a string key, an `IN` list with any key that isn't stored matches nothing.
- **Joins:** `WithSelect` / `WithJoin` / `WithOrderBy` work only through `tbl.KNNSQL`. vec0 picks its k rows before the join, so a filter on the joined table can return fewer than k rows.
- **Columns:** declare extra columns via `vec.Options{Columns: []vec.Column{{Name: "lang", Type: "text", Kind: vec.Metadata}}}`, then insert with `tbl.InsertRow(ctx, vec.Row{..., Values: map[string]any{"lang": "en"}})`.

## Critical quirks

- **No `INSERT OR REPLACE`** — vec0 rejects it. Use `tbl.Update(...)` to replace a row; on `Int8` / `Bit` tables it deletes and reinserts the row in one `BEGIN IMMEDIATE` transaction.
- **NaN / Inf embeddings are refused.** `ChunkSize` must be 0 or a positive multiple of 8.
- **Metadata/partition columns reject NULL** (only auxiliary columns allow NULL). Plain `tbl.Insert` only works on tables with no extra columns or aux-only.
- **KNN doesn't see an open transaction.** A `vec.Table` is bound to the `*sql.DB`, so KNN runs on another pooled connection: it misses a gorm or `sql.Tx` transaction's uncommitted rows, and under `SetMaxOpenConns(1)` it blocks forever on the connection the transaction holds. Run KNN outside the transaction, or run `KNNSQL`'s SQL through the transaction.

With gorm, build the table over the `*sql.DB` from `gormDB.DB()` — see [`gorm/examples/vec`](../../gorm/examples/vec/main.go). To combine with keyword search, see `hybrid-search`. Full reference: [`docs/guides/vector-search.md`](../../docs/guides/vector-search.md).
