---
title: Sessions & changesets
description: Record database changes into changesets/patchsets, apply them to a replica, invert and concat — the offline-sync primitive.
sidebar:
  order: 13
---

# Sessions & changesets (SESSION extension)

The SESSION extension records the changes made on a database into a **changeset** (or **patchset**), which you can serialize, ship, and replay onto another database — the foundation for offline sync, audit logs, and lightweight replication. `SQLITE_ENABLE_SESSION` is compiled into the lib; no other pure-Go SQLite driver exposes this.

```go
sc, _ := db.Conn(ctx)
sc.Raw(func(dc any) error {
	c, ok := sqlite.AsConn(dc)
	if !ok {
		return fmt.Errorf("not a gosqlite connection: %T", dc)
	}
	sess, _ := c.CreateSession("main")
	defer sess.Close()
	sess.Attach("")            // track all tables (or a specific table name)

	// ... run INSERT/UPDATE/DELETE on c ...

	cs, _ := sess.Changeset()  // []byte; or sess.Patchset()
	// ship cs to a replica, then on the replica's conn:
	return replicaConn.ApplyChangeset(cs,
		sqlite.WithConflictHandler(myHandler),
		sqlite.WithTableFilter(myFilter))
})
```

API surface (on `*sqlite.Conn`): `CreateSession` → `*Session` (`Attach` / `Enable` / `Changeset` / `Patchset` / `Diff` / `Close`); `ApplyChangeset` (with `WithConflictHandler` / `WithTableFilter`), `InvertChangeset` (undo), `ConcatChangesets` (merge).

- **Close a session before its connection.** Closing a connection deletes the sessions still open on it, and their methods then return `sqlite.ErrSessionClosed`.
- **Sessions and `RegisterPreUpdateHook` work together** on one connection, in either order and with several sessions: SQLite drives both through one pre-update hook, and the driver chains them.
- **`ApplyChangeset` writes**, so inside a `TxOptions{ReadOnly: true}` transaction it fails with `SQLITE_READONLY`.
- **A conflict handler or table filter must not panic**: a panic there crashes the process.

Runnable: [`examples/features/advanced/session/`](../../examples/features/advanced/session/main.go) — record on a primary, replay onto a replica, then undo via `InvertChangeset`.
