// Package memdb implements a plain in-memory SQLite VFS — pages live
// in a Go-side map per database name, reads and writes hit it
// directly, and there is no journal, no WAL, and no on-disk
// representation.
//
// memdb is the smaller-surface cousin of
// [gosqlite.org/vfs/mvcc]:
//
//   - **memdb** stores one canonical copy of each page and locks it the
//     way SQLite locks a file in rollback-journal mode: many readers or
//     one committing writer at a time. A commit waits for the readers in
//     progress to finish, and a new reader waits for a commit in
//     progress. Each reader sees every transaction committed before it
//     began.
//   - **mvcc** maintains snapshots taken at SHARED-lock acquire and
//     buffers writes until commit, so a writer never waits for readers
//     and readers never wait for a commit, at the cost of a per-commit
//     map copy.
//
// Use memdb for tests, scratch databases, and the build-the-DB-in-RAM
// pattern; use mvcc when readers and a writer must run side by side
// without waiting for each other.
//
// # Concurrency
//
// Several connections may open one shared database at once, from one
// pool or several. A connection that finds the database locked gets
// SQLITE_BUSY, as with a file on disk, so give a pool a busy timeout
// (`_pragma=busy_timeout(5000)` in the DSN, or the BusyTimeout of
// sqlite.Pragmas) and its connections queue for the lock instead of
// failing.
//
// # Composition
//
// memdb is a **terminal** VFS — it owns the page store directly and
// does not expose `Options.WrapVFS`, so there is no inner VFS to chain
// to. Wrappers can stack on top of it: [gosqlite.org/vfs/cksm] and
// [gosqlite.org/vfs/crypto] run over memdb in a rollback journal mode
// (memdb has no shared memory, so not in WAL mode).
//
// # Naming convention
//
// Database file names follow the same shared/private split as mvcc:
//
//   - Names beginning with `/` (or the URI form `file:/name`) are
//     **shared** — every `sql.Open` of the same name within a single
//     [FS] sees the same page store, so two handles can talk to each
//     other. A shared database lives until [FS.Close]: closing its last
//     connection, or a pool dropping its idle connections, keeps the
//     data. Each distinct name holds its memory until then, so use a
//     private name (or an FS of its own) for a throwaway database.
//
//   - Names without a leading slash are **private** — each `sql.Open`
//     gets its own independent storage, freed when the connection
//     closes. Useful for table-test isolation when many sub-tests share
//     one registered FS. Each connection of a pool gets its own private
//     database, so a pool with more than one connection needs a shared
//     name.
//
// For example:
//
//	name, fs, _ := memdb.New(memdb.Options{})
//	defer fs.Close() // runs last: Close refuses while a connection is open
//	db, _ := sql.Open("sqlite", "file:/shared.db?vfs="+name)
//	defer db.Close()
//
// # When NOT to use memdb
//
//   - You only need a single-conn in-memory DB → use SQLite's native
//     `:memory:` instead, no extra VFS needed.
//   - You need durability across process restarts → use a file-backed
//     VFS (the default).
//   - You need readers that never wait for a writer, and a writer that
//     never waits for readers → use [gosqlite.org/vfs/mvcc] instead.
package memdb
