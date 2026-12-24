---
title: In-memory & embedded databases
description: MVCC and direct in-memory VFSes, embed.FS-backed read-only databases, and io.ReaderAt buffers.
sidebar:
  order: 10
---

# In-memory & embedded databases

Several VFSes back a database with memory or a read-only buffer instead of the OS filesystem. Pick by the isolation contract you want.

## In-memory: MVCC vs direct

```go
// Snapshot-isolation reads + atomic-publish writes.
import "gosqlite.org/vfs/mvcc"
name, fs, _ := mvcc.New(mvcc.Options{})
defer fs.Close() // runs last: after both databases close
db, _ := sql.Open("sqlite", "file:/shared.db?vfs="+name)   // SHARED
defer db.Close()
db2, _ := sql.Open("sqlite", "file:scratch.db?vfs="+name)  // PRIVATE
defer db2.Close()
```

```go
// Direct per-page store, no MVCC — locks like a rollback-journal file.
import "gosqlite.org/vfs/memdb"
name, fs, _ := memdb.New(memdb.Options{})
defer fs.Close()
db, _ := sql.Open("sqlite", "file:/cache.db?vfs="+name+"&_pragma=busy_timeout(5000)")
defer db.Close()
```

`vfs/mvcc` gives reader snapshots at lock-acquire time and publishes a transaction atomically when it commits, whatever the `synchronous` level (`OFF` included), so a writer never waits for readers; pair it with a busy timeout for concurrent writers. `vfs/memdb` is the smaller-surface alternative, with no snapshot copy on commit: it locks the way SQLite locks a file in rollback-journal mode, so it allows many readers or one committing writer at a time. A commit waits for the readers in progress, and a connection that finds the database locked gets `SQLITE_BUSY` — give a pooled memdb database a busy timeout, as above. Both use the leading-`/` convention (`file:/name`) for shared stores vs no-leading-slash (`file:name`) for per-handle private stores. A shared store lives until `fs.Close`, even with no connection open on it, and each distinct name holds its memory until then. A private store is freed when its connection closes, so each connection of a pool gets its own: a pool with more than one connection needs a shared name. Runnable: [`examples/features/vfs/mvcc/`](../../examples/features/vfs/mvcc/main.go), [`examples/features/vfs/memdb/`](../../examples/features/vfs/memdb/main.go).

Close a VFS after the databases on it: `fs.Close` returns an error wrapping `vfs.ErrInUse` while any connection on the VFS is still open (even an idle pooled one) and leaves the VFS and its data intact. Deferring `fs.Close` before the `sql.Open`, as above, makes it run last.

For simple shared in-memory tests without a VFS, `sqlite.OpenShared(name)` is the one-liner ([Configuration](configuration.md)).

## embed.FS-backed read-only databases

```go
import "gosqlite.org/vfs"

//go:embed seed.db
var seed embed.FS

name, fs, _ := vfs.New(seed)
defer fs.Close()
db, _ := sql.Open("sqlite", "file:seed.db?vfs="+name+"&mode=ro")
defer db.Close()
```

`vfs.New(fs.FS)` exposes any read-only `io/fs.FS` (embed.FS, fstest.MapFS, an `archive/zip` reader) as a VFS. A file that is neither an `io.ReaderAt` nor an `io.Seeker`, such as a compressed zip entry, is read into memory in full on its first read, once per open file. Runnable: [`examples/features/vfs/embed/`](../../examples/features/vfs/embed/main.go).

## io.ReaderAt-backed databases

When you already have a `[]byte` or `io.ReaderAt`, use the lighter `vfs.NewReader`:

```go
bs, _ := os.ReadFile("seed.db")
name, fs, _ := vfs.NewReader(bytes.NewReader(bs), int64(len(bs)))
defer fs.Close()

db, _ := sql.Open("sqlite", "file:db?vfs="+name+"&mode=ro")
defer db.Close()
```

The file name inside the VFS is always `db`. Useful for shipping a sealed read-only DB as a Go variable, or mmap-backed buffers that don't want to round-trip through `fs.FS`.

To back a **writable** database with your own Go storage, see [Custom VFS](custom-vfs.md).
