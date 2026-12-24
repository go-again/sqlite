---
title: Scalar, aggregate & collation extensions
description: SQL functions you call from any query — regexp, uuid, hash, ipaddr, zorder, stats, unicode, encode, text, fuzzy, decimal, money, time, eval.
sidebar:
  order: 19
---

# Scalars, aggregates & collations

These add SQL functions, operators, and collations. Blank-import the `/auto` package and they show up in any `Where` / `Order` / `Select`:

```go
import (
	_ "gosqlite.org/ext/hash/auto"
	_ "gosqlite.org/ext/regexp/auto"
	_ "gosqlite.org/ext/uuid/auto"
)

db.Where("email REGEXP ?", `^.*@example\.com$`).Find(&users)
db.Select(`hex(sha256(body)) AS digest`).Find(&logs)
db.Where("ipcontains(?, src_ip)", "10.0.0.0/8").Find(&events)
```

## Catalog

| Package | What it adds |
|---|---|
| [`regexp`](../../ext/regexp/) | RE2 `REGEXP` operator + `regexp_*` scalars |
| [`uuid`](../../ext/uuid/) | `uuid()` v1–v7 (incl. DCE v2) + `uuid_str` / `uuid_blob` + extractors |
| [`hash`](../../ext/hash/) | `md5` / `sha1` / `sha256` / `sha512` / `sha3` / `blake2b` / `blake3` / `xxh64` |
| [`ipaddr`](../../ext/ipaddr/) | `ipcontains` / `ipfamily` / `ipnetwork` over `net/netip` |
| [`zorder`](../../ext/zorder/) | Morton (Z-order) encoding for 2–24 dimensions |
| [`stats`](../../ext/stats/) | variance / percentile / regr_* / median / mode aggregates + sliding-window inverses |
| [`unicode`](../../ext/unicode/) | Unicode-aware `upper` / `lower` / `normalize` / `unaccent` + `NOCASE_UNICODE` collation + locale collators |
| [`encode`](../../ext/encode/) | `encode` / `decode` — base64 / base32 / base16 / ascii85 / url |
| [`text`](../../ext/text/) | rune-aware `text_reverse` / `text_repeat` / `text_lpad` / `text_rpad` / `text_split` |
| [`fuzzy`](../../ext/fuzzy/) | `levenshtein` / `damerau_levenshtein` / `hamming` / `jaro` / `jaro_winkler` / `soundex` / `caverphone` |
| [`decimal`](../../ext/decimal/) | exact base-10 `decimal_add`/`sub`/`mul`/`div`/`round`/… + `decimal_sum` aggregate (`math/big`) |
| [`money`](../../ext/money/) | fixed-2dp currency + `money_format` |
| [`time`](../../ext/time/) | `time_unix` / `add` / `diff` / `part` / `trunc` / `format` over Go `time` |
| [`eval`](../../ext/eval/) | `eval(sql[, sep])` runs dynamic SQL on the calling connection (trusted input only) |

## Behavior worth knowing

- **NULL in, NULL out.** The scalars in `regexp`, `hash`, `ipaddr`, `zorder`, `unicode`, `encode`, `text`, `fuzzy`, `decimal`, `money`, `time` and `eval`, the `stats` scalars (`cbrt`, `cot`), and `fileio`'s `readfile` / `lsmode` and `blobio`'s `readblob` / `writeblob` return NULL when any argument is NULL (`x REGEXP NULL` is NULL, not a match; the Unicode `LIKE` override follows the same three-valued logic). The `uuid` parsers and extractors are the exception: `uuid_str(NULL)` is an error.
- **decimal and money:** TEXT input must be a decimal number, optionally with an exponent (`'1.5e3'`); hex, underscores and fractions are errors. A REAL is read as the shortest decimal that round-trips it, so `decimal_add(0.1, 0.2)` is exactly `0.3`. `decimal_round` takes at most 1000 places. `decimal_sum` is an aggregate and a window function, and returns NULL over no values.
- **stats:** `every` and `some` judge truth the way SQLite's `WHERE` does, so TEXT counts by its leading number (`'1'` is true; `'true'` and `'false'` are both false). A percentile position outside the range, NaN included, is an error.
- **time:** `time_trunc` counts multiples of the duration from Go's zero time (0001-01-01 UTC), not the Unix epoch: a duration that divides 24h aligns to midnight UTC either way, and `168h` aligns to Monday.
- **fuzzy:** `levenshtein` and `damerau_levenshtein` take time proportional to the product of the two lengths, and `jaro` / `jaro_winkler` up to that much, with no length limit. Bound the input length before calling them on text an untrusted party controls.

Runnable demos under [`examples/features/extensions/`](../../examples/features/extensions/) (e.g. `hash`, `fuzzy`, `extras` for decimal/money/time/eval). End-to-end against a gorm model: [`gorm/examples/ext-scalars/`](../../gorm/examples/ext-scalars/main.go).
