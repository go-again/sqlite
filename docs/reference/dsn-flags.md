---
title: DSN flags
description: Every mattn _* DSN flag and the PRAGMA it translates to, plus the URI-level flags and _strict mode.
sidebar:
  order: 23
---

# DSN flag compatibility

Every `_*` DSN flag mattn supported is translated transparently — usually into the equivalent `PRAGMA`. `_strict=1` turns any unknown flag into an error (helpful during migration to flush typos out). The modern alternative to DSN strings is the typed [`sqlite.Config`](../guides/configuration.md).

Every PRAGMA a connection setting supplies — a `_pragma` value, a `_*` shorthand below, a typed `Config.Pragmas` field or a `Pragmas.Extra` entry — is validated before any of them runs: it must be exactly one PRAGMA (nothing after a `;`), with a plain name, a well-formed value, and, for the pragmas whose bad spellings SQLite would silently ignore (`journal_mode`, `synchronous`, `locking_mode`, `auto_vacuum`, `temp_store`, the boolean pragmas, `busy_timeout`, `cache_size`), a value SQLite accepts. A schema qualifier other than `main` or `temp` is rejected. A failure makes the open return an error wrapping `sqlite.ErrInvalidPragma` and leaves the database file as it was — so a typo such as `_synchronous=fast` fails the open instead of quietly keeping the default.

| Flag (aliases) | Underlying action |
|---|---|
| `_pragma=foo(1)` | `PRAGMA foo=1` (multi-value) |
| `_foreign_keys` / `_fk` | `PRAGMA foreign_keys=` |
| `_busy_timeout` / `_timeout` | `PRAGMA busy_timeout=` |
| `_journal_mode` / `_journal` | `PRAGMA journal_mode=` |
| `_synchronous` / `_sync` | `PRAGMA synchronous=` |
| `_locking_mode` / `_locking` | `PRAGMA locking_mode=` |
| `_secure_delete` | `PRAGMA secure_delete=` |
| `_recursive_triggers` / `_rt` | `PRAGMA recursive_triggers=` |
| `_cache_size` | `PRAGMA cache_size=` |
| `_auto_vacuum` / `_vacuum` | `PRAGMA auto_vacuum=` |
| `_defer_foreign_keys` / `_defer_fk` | `PRAGMA defer_foreign_keys=` |
| `_ignore_check_constraints` | `PRAGMA ignore_check_constraints=` |
| `_case_sensitive_like` / `_cslike` | `PRAGMA case_sensitive_like=` |
| `_query_only` | `PRAGMA query_only=` |
| `_writable_schema` | `PRAGMA writable_schema=` |
| `_loc` | aliased to `_timezone` (auto → Local); ignored in a DSN that also has `_timezone` |
| `_time_format`, `_time_integer_format`, `_inttotime`, `_texttotime`, `_timezone` | inherited from modernc |
| `_txlock` | sets transaction begin mode |
| `_mutex` | accepted and ignored — connections always open with `SQLITE_OPEN_NOMUTEX`; one connection is never used by two goroutines at once anyway. A value other than `full`/`no` or a boolean is an error |
| `cache`, `mode`, `immutable`, `vfs` | URI-level, passed through |
| `_auth*` | **rejected** — userauth was removed upstream |
| `_strict=1` | unknown flags become hard errors |

## Typed equivalents (`sqlite.Config`)

For new code, prefer the typed [`sqlite.Config`](../guides/configuration.md) over a DSN string — it's compile-checked and self-documenting. The common flags map to fields on `Config.Pragmas` (with typed enum values); anything without a dedicated field goes through `Pragmas.Extra`, which fires `PRAGMA <key> = <value>` exactly like `_pragma=`.

| DSN flag | Typed field | Values |
|---|---|---|
| `_journal` / `_journal_mode` | `Pragmas.JournalMode` | `JournalWAL` · `JournalDelete` · `JournalTruncate` · `JournalPersist` · `JournalMemory` · `JournalOff` |
| `_sync` / `_synchronous` | `Pragmas.Synchronous` | `SynchronousNormal` · `SynchronousOff` · `SynchronousFull` · `SynchronousExtra` |
| `_busy_timeout` / `_timeout` | `Pragmas.BusyTimeout` | a `time.Duration` (mapped to ms) |
| `_fk` / `_foreign_keys` | `Pragmas.ForeignKeys` | `true` / `false` |
| `_cache_size` | `Pragmas.CacheSize` | pages (positive) or KiB (negative) |
| `mode` (URI) | `Config.Mode` | `ModeReadWriteCreate` · `ModeReadWrite` · `ModeReadOnly` · `ModeMemory` |
| `cache` (URI) | `Config.Cache` | `CacheShared` · `CachePrivate` |
| `vfs` (URI) | `Config.VFS` | a registered VFS name |
| *any other* `_pragma=foo(v)` | `Pragmas.Extra` | `map[string]string` → `PRAGMA foo = v` |

Typed-only (no legacy DSN flag): `Pragmas.TempStore` (`TempStoreMemory` · `TempStoreFile` · `TempStoreDefault`) and `Pragmas.AutoVacuum` (`AutoVacuumNone` · `AutoVacuumFull` · `AutoVacuumIncremental`). Transparent at-rest encryption is opened via [`crypto.Open`](../guides/encryption.md) (the separate `vfs/crypto` module), not a DSN flag. `Config.Pragmas` is validated before the database is opened, then applied as each connection opens — `busy_timeout` first, the rest in name order; [`RecommendedPragmas()`](../guides/configuration.md) is the production preset (WAL + `busy_timeout=5s` + `foreign_keys=on`). Full field semantics live in the [Configuration guide](../guides/configuration.md) and [pkg.go.dev/gosqlite.org](https://pkg.go.dev/gosqlite.org#Config).
