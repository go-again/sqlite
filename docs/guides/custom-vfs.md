---
title: Custom VFS
description: Back a writable database with arbitrary Go storage — implement vfs.VFS / vfs.File, optional WAL via ShmFile, and Wrap instrumentation.
sidebar:
  order: 11
---

# Custom VFS

Implement a SQLite virtual file system in pure Go — an object-store backend, a fault injector, a tmpfs-on-a-budget — and register it under a name, without forking the driver. One generic dispatcher drives it through the same vetted C-ABI machinery the built-in VFSes use.

```go
import "gosqlite.org/vfs"

err := vfs.Register("myvfs", myImpl) // once at startup
db, _ := sql.Open("sqlite", "file:app.db?vfs=myvfs")
// ... use db ...
db.Close()
vfs.Unregister("myvfs")              // after every db against it is closed
```

Implement [`vfs.VFS`](https://pkg.go.dev/gosqlite.org/vfs#VFS) (`Open`/`Delete`/`Access`/`FullPathname`) and [`vfs.File`](https://pkg.go.dev/gosqlite.org/vfs#File) (`ReadAt`/`WriteAt`/`Truncate`/`Sync`/`Size`/locking/`Close`). Embed `vfs.NoLock` to satisfy the advisory-lock trio with accept-everything semantics — correct only when **one connection at a time** opens the database. Several connections, from one pool or several, need real locking in any journal mode: embed a [`vfs.AdvisoryLock`](https://pkg.go.dev/gosqlite.org/vfs#AdvisoryLock) (see [WAL](#wal--the-shmfile-capability) for how). Return a `vfs.VFSError` from any method to surface a specific `SQLITE_*` result code; a plain error becomes the failed operation's `SQLITE_IOERR_*` code. When `Open` fails, a `File` it returns along with the error is closed by the dispatcher, so `Open` must not close it too.

`ReadAt` returns `io.EOF`, unwrapped, only for a read past the end of the file; SQLite then sees zeros after the last byte. Any other error fails the statement with `SQLITE_IOERR_READ` (or the `VFSError`'s code) and SQLite never sees zeros in place of data. Keep the two apart: a backend that answers `io.EOF` when a fetch fails makes SQLite take the file for a fresh database, or a journal it should roll back for an empty one.

A complete ~80-line in-memory backend is at [`examples/features/vfs/custom/`](../../examples/features/vfs/custom/main.go).

## WAL — the ShmFile capability

A custom VFS runs in rollback-journal mode by default. To unlock WAL, have your `File` also implement `vfs.ShmFile` — a single `ShmGroup() string` method declaring which open files share a WAL index. The key is process-wide, across every registered VFS, so it must name the storage, not just the file name: files that reach the same storage (through one VFS, one registered under two names, or one wrapped by `vfs.Wrap`) return the same key, and files with storage of their own must not. For a database on disk the absolute path is the natural key; for storage that lives in a VFS value, qualify the name with something unique to that value, or two instances of an in-memory VFS that each hold an `app.db` would share one WAL index and corrupt each other's reads. The dispatcher owns the shared memory and the 8-slot WAL lock table, so you never touch unsafe memory or the shared-memory lock protocol. WAL coordination is in-process (it backs multiple `database/sql` connections to one Go-managed database within a process, not cross-process WAL over a real disk).

> **Multi-connection WAL needs real db-file locking — do not embed `vfs.NoLock`.** The dispatcher arbitrates the WAL *shared-memory* locks, but SQLite still gates destructive operations — notably the checkpoint it runs when a connection closes, which resets the `-wal` — on first acquiring an EXCLUSIVE *db-file* lock. `vfs.NoLock` grants that EXCLUSIVE even while other connections are active, so the close-checkpoint can reset the WAL under a concurrent writer and corrupt the database. Implement real `Lock` / `Unlock` / `CheckReservedLock` on the main db file: many connections may share `LockShared`; `LockExclusive` must fail while any other connection holds `LockShared`. The simplest way is to embed a [`vfs.AdvisoryLock`](https://pkg.go.dev/gosqlite.org/vfs#AdvisoryLock) in the object your File handles share and forward the three methods to it (`f.shared.lk.Lock(f, &f.lock, level)`, …); the reference `File` in the `vfs` package tests does exactly that.

## Instrumentation — Wrap

`vfs.Wrap(base, recorder)` decorates any `vfs.VFS` implementation so every Open/Read/Write/Sync reports its latency, byte count, and error to a `vfs.Recorder`. It observes without changing behavior: a wrapped `ShmFile` stays one, so a WAL-capable VFS stays WAL-capable. memdb, mvcc, cksm and crypto are not `vfs.VFS` values and can't be wrapped. `vfs.NewSlogRecorder` logs each op via `log/slog`; a nil recorder returns the base unchanged, so tracing toggles cleanly. The `vfs-custom` example prints I/O stats this way.

`vfs.Unregister` refuses to remove a VFS while it is in use — a database opened through it that still has files open, any connection this driver opened on it (even `:memory:` or an idle pooled one), or another VFS (cksm, crypto) wrapping it — with an error wrapping `vfs.ErrInUse`, leaving the VFS registered and usable; close the `*sql.DB` first. `vfs.Register` refuses a name SQLite already knows — a built-in such as `unix`, or one another package registered — so pick a name of your own. Coverage + the on-interface contract: [`dev/coverage/vfs.md`](../../dev/coverage/vfs.md) and `vfs/doc.go`.
