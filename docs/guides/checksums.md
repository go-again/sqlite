---
title: Corruption detection
description: Pure-Go page-checksum VFS — Fletcher-style trailer per page; surfaces silent bit-rot as SQLITE_IOERR_DATA.
sidebar:
  order: 9
---

# Corruption detection at rest

`vfs/cksm` is a pure-Go, page-level Fletcher-style checksum VFS — an 8-byte trailer per page, on-disk compatible with SQLite's `cksumvfs` extension.

```go
import (
	"gosqlite.org/vfs/cksm"
	sqlite "gosqlite.org"
)

name, fs, _ := cksm.New(cksm.Options{})
defer fs.Close()

db, _ := sql.Open("sqlite", "file:journal.db?vfs="+name)
defer db.Close()
sc, _ := db.Conn(ctx)
defer sc.Close()
sc.Raw(func(d any) error {
	c, ok := sqlite.AsConn(d)
	if !ok {
		return fmt.Errorf("not a gosqlite connection: %T", d)
	}
	return c.EnableChecksums("main")
})
```

`(*sqlite.Conn).EnableChecksums("main")` sets `reserved_bytes=8` on the schema and `VACUUM`s so every existing page is rewritten with the trailer.

## What to know

- On reopen the VFS detects byte 20 == 8 in the SQLite header and auto-activates verification; a flipped bit surfaces as `SQLITE_IOERR_DATA` on read instead of silent corruption.
- On-disk compatible with stock SQLite + `cksumvfs` — a database written here is readable by that combination.

## Composing

To checksum an encrypted database, wrap `vfs/crypto` with cksm: register crypto first, then cksm on top of it, and open through the cksm name.

```go
cryptoName, cfs, _ := crypto.New(crypto.Options{Key: key})
defer cfs.Close() // runs last: the top layer closes first
name, fs, _ := cksm.New(cksm.Options{WrapVFS: cryptoName})
defer fs.Close()
db, _ := sql.Open("sqlite", "file:secret.db?vfs="+name)
// then EnableChecksums("main") on a pinned connection, as above
```

cksm checksums the plaintext page and crypto encrypts it, trailer included; a flipped byte on disk then fails with `SQLITE_IOERR_DATA`. The other order, `crypto.Options{WrapVFS: cksmName}`, never checksums: cksm sees only ciphertext, which never carries the SQLite header it turns itself on by. A checksum is not a MAC: it catches bit-rot, not an attacker who can write the file.

cksm offers WAL only when the VFS it wraps has shared memory. Over memdb or mvcc, `journal_mode=WAL` leaves the rollback journal in place (outside `locking_mode=EXCLUSIVE`).

Runnable: [`examples/features/vfs/cksm/`](../../examples/features/vfs/cksm/main.go) (corrupt-a-byte demo). Trailer format: `vfs/cksm/doc.go`; coverage: [`dev/coverage/vfs.md`](../../dev/coverage/vfs.md).
