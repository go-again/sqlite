---
title: Store extensions
description: Persistent specialized stores — a Bloom filter and the spellfix1 fuzzy vocabulary — that survive db.Close.
sidebar:
  order: 21
---

# Stores

Persistent specialized stores. Both are virtual tables whose data survives `db.Close` (they keep a shadow table) and both expose a typed Go handle.

## Bloom filter — `ext/bloom`

A probabilistic set-membership store. Add many items cheaply, then test membership with a tunable false-positive rate; the filter persists across reopens.

```go
import "gosqlite.org/ext/bloom"
// typed bloom.Filter handle — see pkg.go.dev/gosqlite.org/ext/bloom
```

The number of hash functions `k` must be 1 to 1024. A filter whose shadow table is missing or corrupt still connects, so `DROP TABLE` can remove it, but queries and inserts on it fail with an error naming the problem.

## Fuzzy vocabulary — `ext/spellfix1`

A Go-native re-implementation of SQLite's `spellfix1`: Soundex prefilter + Damerau-Levenshtein edit-distance ranking, with a persistent vocabulary shadow table. Same SQL surface as upstream (`CREATE VIRTUAL TABLE x USING spellfix1`, `INSERT INTO x(word[, rank])`, `SELECT word, distance FROM x WHERE word MATCH ?`), plus a typed `spellfix1.Vocab` handle (see [pkg.go.dev](https://pkg.go.dev/gosqlite.org/ext/spellfix1)).

```go
db.Exec(`CREATE VIRTUAL TABLE dict USING spellfix1`)
db.Exec(`INSERT INTO dict(word) VALUES ('kitten'), ('sitting')`)
// SELECT word, distance FROM dict WHERE word MATCH 'kittin'
```

As in upstream `spellfix1`, a raw `MATCH` query returns at most 20 rows, best-scored first, unless it sets the hidden `top` column (`WHERE word MATCH ? AND top = 100`); a SQL `LIMIT` can only cut the result further, never raise the cap. `Vocab.Correct` sets `top` itself, so it returns every match within the distance bound unless you pass `WithLimit`. The hidden `srchcnt` column reports how many candidate words were scored.

The stateless cousin (edit distances and phonetic codes as plain scalar functions, no vocabulary) is [`ext/fuzzy`](scalars.md). Demos: [`examples/features/extensions/bloom/`](../../examples/features/extensions/bloom/main.go), [`examples/features/extensions/spellfix1/`](../../examples/features/extensions/spellfix1/main.go).
