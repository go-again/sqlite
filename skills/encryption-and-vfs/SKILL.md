---
name: encryption-and-vfs
description: Use when the task needs encryption at rest, storing a database compressed at rest, page-checksum corruption detection, an in-memory database with isolation, or serving a database from an embed.FS / byte buffer in a Go app with gosqlite.
---

# Encryption, checksums & in-memory VFSes

All of these are VFSes registered under a name, referenced from the DSN via `?vfs=<name>`. Keep the returned `*FS` handle alive, `defer fs.Close()` right after creating it, and `defer db.Close()` right after each `sql.Open` (and `defer sc.Close()` after `db.Conn`) — defers run last-first, so the connections close before the VFS: `fs.Close()` refuses with `vfs.ErrInUse` while a connection opened on the VFS is still open (in-memory ones included) or another VFS wraps it, leaving the VFS registered and usable — so close stacked VFSes top layer first.

## Encryption at rest

```go
import "gosqlite.org/vfs/crypto"

key := make([]byte, 32) // Adiantum: 32 bytes; AES-XTS-256: 64 bytes. Derive from passphrase/keyring.
name, fs, _ := crypto.New(crypto.Options{Key: key})
defer fs.Close()
db, _ := sql.Open("sqlite", "file:secret.db?vfs="+name)
defer db.Close()
```

Or in one call via `crypto.Open` (registers the VFS, routes the Config through it, and bundles teardown into `db.Close()`): `crypto.Open(ctx, sqlite.Config{Path: "secret.db"}, crypto.Options{Key: key})`. Close any held `*sql.Conn`, `Rows` or `Tx` first: `sql.DB.Close` does not wait for them, so `db.Close()` otherwise returns an error wrapping `vfs.ErrInUse` and keeps the VFS (same for `vault.Open`). Confidentiality only — no SQLCipher format compatibility, no MAC. Cipher: `crypto.Options{Cipher: crypto.AESXTS}` (default Adiantum). `vfs/crypto` is its own module (`gosqlite.org/vfs/crypto`).

Every file SQLite opens through it is encrypted (main DB, journals, WAL, temp files) except `-shm`. Keep `page_size` equal to `Options.PageSize` (default 4096; part of the format): `crypto.Open` sets it for a new database and refuses a `Config` whose `page_size` contradicts it; with `crypto.New`, put `_pragma=page_size(N)` in the DSN. A smaller `page_size` works, more slowly. WAL needs a wrapped VFS with shared memory (not memdb/mvcc), and each synced WAL commit is padded by up to one sector, since the VFS reports neither powersafe overwrite nor safe append.

`vfs/crypto` is confidentiality-only with a single raw `Options.Key`. For **multiple recipients** (a wrapped data key, no shared secret), crash-safe key rotation, tamper-evident storage, rollback resistance, or space reclaim, use `gosqlite.org/vfs/vault` — the block-structured container detailed in **Container at rest** below.

## Checksums (corruption detection)

```go
import "gosqlite.org/vfs/cksm"
name, fs, _ := cksm.New(cksm.Options{}); defer fs.Close()
db, _ := sql.Open("sqlite", "file:db.db?vfs="+name); defer db.Close()
sc, _ := db.Conn(ctx); defer sc.Close()
sc.Raw(func(d any) error {
	c, ok := sqlite.AsConn(d)
	if !ok {
		return fmt.Errorf("not a gosqlite connection: %T", d)
	}
	return c.EnableChecksums("main")
})
```

A flipped bit then surfaces as `SQLITE_IOERR_DATA` on read. To combine with encryption, put cksm on top: `cksm.Options{WrapVFS: cryptoName}` (cksm checksums the plaintext page, crypto encrypts it). The reverse order never checksums, since cksm then sees only ciphertext. cksm offers WAL only over a VFS with shared memory. A checksum is not a MAC.

## In-memory

```go
import "gosqlite.org/vfs/mvcc"  // snapshot isolation
import "gosqlite.org/vfs/memdb" // direct, no MVCC
name, fs, _ := mvcc.New(mvcc.Options{}); defer fs.Close()
db, _  := sql.Open("sqlite", "file:/shared.db?vfs="+name); defer db.Close()   // SHARED (leading slash)
db2, _ := sql.Open("sqlite", "file:scratch.db?vfs="+name); defer db2.Close() // PRIVATE (no slash)
```

memdb locks each database the way SQLite locks a rollback-journal file, so give a pool `_pragma=busy_timeout(5000)` or a second writer gets `SQLITE_BUSY` at once. A shared (leading-slash) database lives until `fs.Close`; a private one belongs to its connection. For a simple shared in-memory test without a VFS, `sqlite.OpenShared(name)` is the one-liner; it lives while a connection to it is open.

## embed.FS / byte buffer (read-only)

```go
import "gosqlite.org/vfs"
//go:embed seed.db
var seed embed.FS
name, fs, _ := vfs.New(seed); defer fs.Close()
db, _ := sql.Open("sqlite", "file:seed.db?vfs="+name+"&mode=ro"); defer db.Close()
// or from a []byte: vfs.NewReader(bytes.NewReader(bs), int64(len(bs))) — file is named "db"
```

## Container at rest — compression + encryption (`vfs/vault`)

```go
import "gosqlite.org/vfs/vault"
db, _ := vault.Open(ctx, sqlite.Config{Path: "app.db"}, vault.Options{Level: vault.CompressionDefault, Key: key}) // both optional
defer db.Close()
```

`vfs/vault` is a block-structured container where **compression and encryption are independent options** — plain, compressed, encrypted, or both. Live `vault.Open` keeps the database in container form on disk and queries it in place — durable **per-transaction**, multiple pooled connections in **one process** (a second process gets `vault.ErrBusy`), rollback journal by default (WAL opt-in). `synchronous=OFF` still commits durably. Set `Options.Level` to compress; set `Options.Key` to encrypt each block + the directory + `-journal`/`-wal` (compress THEN encrypt), reusing `vfs/crypto`'s cipher (Adiantum or AES-XTS; derive a key with `crypto.DeriveKey`). Wrong key → `vault.ErrWrongKey`, missing key → `vault.ErrEncrypted`; by default confidentiality at rest only.

Under `vault.Open`, set the journal, auto-vacuum and busy timeout through their `Config.Pragmas` fields and header pragmas (`application_id`, `user_version`, …) through `Pragmas.Extra`. `Pragmas.Extra` refuses `page_size` (use `Options.PageSize`), `mmap_size`, `journal_mode`, `auto_vacuum` and `busy_timeout`, and `Config.URIParams` refuses all of these and the header pragmas.

For **several people to open one database** without sharing a secret, pass `Options.Recipients` instead of `Options.Key` — a random data key wrapped per recipient (an age post-quantum key — `keyring.PostQuantumRecipient` / `GeneratePostQuantum` — or a classic SSH key or passphrase via `gosqlite.org/crypto/keyring`; `keyring.ParseAuthorizedKeys` parses a whole `authorized_keys` file) into a keyslot; one keyslot cannot mix post-quantum and classic keys, masters included (`keyring.ErrMixedPostQuantum`); reopen with `Options.Identities` (none matching → `vault.ErrNoIdentity`). Change the set on a closed database with `vault.Rewrap(...)` or `vault.Rekey(...)` (re-encrypt under a fresh key, true revocation). Pin **masters** (an ed25519 signing key; `keyring.PostQuantumMasterRecipient` pairs it with a post-quantum key) with `Options.Masters` + `Options.SignWith` so only a master may `Rewrap`/`Rekey` (`vault.ErrNotMaster` otherwise) and readers reject a membership not signed by a trusted master (`vault.ErrUnauthorized`). An admin lists the full current membership with `vault.Members(path, by)` — master-only (the member list is sealed to the masters inside the keyslot).

**Tamper-evidence:** set `Options.Authenticate` for a symmetric MAC'd root (keyed by the data key — integrity vs an attacker WITHOUT the key), or for **read-only recipients** pin `Options.Writers` + `WriteAs` (ed25519, requires `Masters`) so a non-writer can read/verify but not write (`vault.ErrReadOnlyRecipient`); a tampered or partially-rolled-back container fails with `vault.ErrTampered`, at open or, for a page beyond the first, at the query that reads it (`errors.Is(err, vault.ErrTampered)` matches both). Without authentication a corrupt page fails with `SQLITE_IOERR_DATA`. Set `Authenticate` at create; a reopen with just the key still verifies, and an encrypted container's mode can't be changed without the key (`vault.ErrTampered`). On reopen `Authenticate` only means "refuse an unauthenticated file" (`vault.ErrNotAuthenticated`, which is not a tamper error). In writer-signed mode a last commit not signed by an authorized writer is `vault.ErrUnauthorized`; `errors.Is(err, vault.ErrReadOnlyRecipient)` matches a read-only recipient's refused write through `database/sql` too. In authenticated mode the `-wal` is sealed too, so WAL needs `synchronous=FULL` or `EXTRA` (NORMAL is refused). `vault.Open` refuses a file in another container format version, so export before upgrading across a format change. For full **rollback resistance**, add `Options.Anchor` — an external monotonic counter kept off the file (a TPM/keystore, or `vault.FileAnchor` on separate storage); a rolled-back image is rejected with `vault.ErrRolledBack`.

`Compact`, `Rekey` and `Rewrap` first fold in a leftover `-wal` or hot `-journal` from a session that didn't close cleanly; `vault.Snapshot` refuses a source with a leftover `-wal` (open and close it first). `vault.Compact(cfg, opts)` reclaims space on a closed, churned database (rewrites it densely, returning freed blocks to the OS, continuing the generation so an anchor stays valid); `vault.Trim(path, maxBytes)` is the online counterpart — it returns trailing free blocks to the OS while the database stays open (tail-only, a cheap truncate; `Compact` stays the densest reclaim). `vault.Snapshot(dst, src, readOpts, writeOpts)` writes a consistent encrypted+compressed copy to a NEW path, optionally re-sealed to a different recipient set, with no plaintext on disk. `vault.OpenSnapshot` inflates the file into a temp working copy for the session and repacks on `Close` — durability **per-session**, working copy **plaintext** (use live `Open` for an encrypted database); `vault.Pack`/`vault.Unpack` do the same transform on a `.db` without a session. Own module (`gosqlite.org/vfs/vault`).

To back a WRITABLE database with your own Go storage, see the `custom-vfs` skill. Full reference: [`docs/guides/vault.md`](../../docs/guides/vault.md) (the container), [`docs/guides/encryption.md`](../../docs/guides/encryption.md) (`vfs/crypto`), and siblings.
