---
title: Encryption at rest
description: Pure-Go page-level encryption VFS — Adiantum or AES-XTS-256, with a slog recorder and checksum stacking.
sidebar:
  order: 8
---

# Encryption at rest

`vfs/crypto` is a pure-Go, page-level encryption VFS — Adiantum (default, 32-byte key) or AES-XTS-256 (64-byte key). Every file SQLite opens through it is encrypted: the main DB file, the rollback journal, the super-journal of a transaction across attached databases, the WAL, the temp database and journals, and the transient databases a large query spills to disk (`DISTINCT`, `IN (subquery)`). Only the WAL `-shm` index stays plaintext (it's process-local coordination state, not row data).

```go
import "gosqlite.org/vfs/crypto"

key := make([]byte, 32) // derive from passphrase / keyring / HSM
name, fs, _ := crypto.New(crypto.Options{Key: key})
defer fs.Close() // runs after db.Close; refuses with vfs.ErrInUse while a connection is open

db, _ := sql.Open("sqlite", "file:secret.db?vfs="+name)
defer db.Close()
```

Or in one call via `crypto.Open`, which registers the VFS, routes a typed [`Config`](configuration.md) through it, and bundles VFS teardown into `db.Close()`:

```go
db, _ := crypto.Open(ctx,
	sqlite.Config{Path: "secret.db", Pragmas: sqlite.RecommendedPragmas()},
	crypto.Options{Key: key}, // 32-byte Adiantum key (default cipher)
)
defer db.Close()
```

## Several parties, integrity, or compression? → the vault container

`vfs/crypto` is confidentiality-only with a single raw key — a headerless, length-preserving page cipher with no extra files. When you need several people to open one database each with their own key and no shared secret, crash-safe key rotation, tamper-evident or rollback-resistant storage, or compression alongside encryption, reach for the [`vfs/vault`](vault.md) container. It reuses this same page cipher but carries a wrapped-key keyslot inside the database file, and compression and encryption are independent options there. The [vault guide](vault.md) is the home for recipients (no shared secret), masters and signing writers (so a non-writer recipient is read-only), authenticated mode (symmetric or ed25519-signed), the external rollback anchor, membership enumeration (`vault.Members`), and encrypted backups (`vault.Snapshot`).

## What to know

- **Confidentiality only** — no SQLCipher on-disk format compatibility, no MAC. SQLCipher's per-page HMAC integrity is not what we ship; for active-tamper threats pair with disk-level integrity (LUKS dm-integrity, ZFS).
- **Overhead** on a write-heavy microbenchmark is in the tens of percent; the exact factor depends on cipher and platform (Adiantum is faster than AES-XTS on most ARM, often the reverse on AES-NI x86). Measure from the `vfs/crypto` module: `cd vfs/crypto && go test -bench=BenchmarkInsert .`.
- **Keep `page_size` equal to `Options.PageSize`** (default 4096). `PageSize` is part of the format: reopening with a different one reads garbage ("file is not a database"). `crypto.Open` creates a new database with `page_size = Options.PageSize`, and refuses a `Config` that sets a different `page_size` or one that isn't a number; with `crypto.New`, put `_pragma=page_size(N)` in the DSN. A larger `page_size` works (each page spans several units). A smaller one works too, more slowly: the VFS reports the unit as the sector size, so SQLite treats every page of a unit as written whenever one is. In a rollback-journal mode it journals them all; in WAL mode it writes them all to the WAL, multiplying WAL writes by `PageSize`/`page_size`.
- **WAL needs shared memory below.** Over a VFS without it (memdb, mvcc, a `vfs.Register` VFS whose files aren't `ShmFile`s), `journal_mode=WAL` keeps the rollback journal, outside `locking_mode=EXCLUSIVE`.
- **WAL commits are padded.** A partial-unit write rewrites the whole cipher unit, so the VFS doesn't report powersafe overwrite or safe append, and reports a sector size of at least one unit. SQLite then pads each synced WAL commit to a sector boundary — up to one sector of extra WAL per commit made with `synchronous=FULL` or `EXTRA` — and starts a rollback-journal header at a sector boundary after each sync.
- **On-disk size** equals the plaintext's, up to one cipher unit more: a truncation rounds up to a whole unit, and a rollback journal whose length isn't a whole number of units is stored one unit longer, which is how it keeps the exact length crash recovery reads.

## Composing

Add `Options.Recorder = crypto.NewSlogRecorder(slog.Default())` (or any custom `crypto.Recorder`) for per-IO observability. For checksummed and encrypted storage, wrap this VFS with `vfs/cksm`: register crypto first, then cksm with `cksm.Options{WrapVFS: cryptoName}`, and open through the cksm name. cksm then checksums the plaintext page and crypto encrypts it, checksum included. The reverse, `crypto.Options{WrapVFS: cksmName}`, never checksums: cksm sees only ciphertext, which never carries the header it turns itself on by. See [Checksums](checksums.md).

Anything built on a `*sqlite.DB` inherits the encryption transparently — including [`blobstore`](blobstore.md): open the store's database through an encrypting VFS and every object, chunk, and block it writes is encrypted on disk. Single-key with `vfs/crypto` (runnable: [`examples/encrypted-blobstore`](../../examples/encrypted-blobstore/main.go)); to several recipients, with tamper-evidence, through the [`vfs/vault`](vault.md) container (runnable: [`examples/vault-blobstore`](../../examples/vault-blobstore/main.go)).

`vfs/crypto` is its own module (`gosqlite.org/vfs/crypto`) so its cipher dependencies stay out of the root graph. Runnable: [`vfs/crypto/example/`](../../vfs/crypto/example/main.go) (`crypto.Open` + a slog recorder). For an encrypted database with an ORM, use [LiteORM](https://liteorm.org), built on this driver — the gorm dialector has no encryption path. Package docs: [`vfs/crypto/doc.go`](../../vfs/crypto/doc.go). On-disk format + threat model: `vfs/crypto/doc.go`; coverage: [`dev/coverage/vfs.md`](../../dev/coverage/vfs.md).
