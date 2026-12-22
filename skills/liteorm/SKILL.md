---
name: liteorm
description: Use when the task wants an ORM or declarative models on top of gosqlite — LiteORM adds first-class native vector / full-text / hybrid (RRF) search and encryption on the gosqlite SQLite driver. Also when porting gorm code to LiteORM, or when one app needs the same data layer across SQLite and Postgres/MySQL/SQL Server.
---

# LiteORM — declarative models on gosqlite

[LiteORM](https://liteorm.org) is a CGo-free Go data library: two front-ends (`query`, an explicit typed SQL builder, and `orm`, declarative tag-driven models) over one shared core, across four backends (SQLite, Postgres, MySQL, SQL Server). **gosqlite is its SQLite backend, and the integration is first-class:**

- LiteORM's SQLite **vector / full-text / hybrid search** is built directly on gosqlite's `vec` / `fts` / `fusion` packages, exposed as declarative model indexes with typed, ranked results.
- **Encryption at rest** rides on gosqlite's `vfs/crypto` and `vfs/vault`.
- LiteORM's SQLite backend opens from the **same `gosqlite.Config`** the bare driver uses and hands back the underlying `*gosqlite.DB`, so any gosqlite feature (sessions, backup, the `ext/` catalog, raw `vec.Table` / `fts.Index`) stays reachable.

If you want declarative models *and* gosqlite's advanced SQLite features together, LiteORM is the path. The gosqlite [`gorm`](../gorm/SKILL.md) dialector is the choice only when you specifically need `gorm.io/gorm`; it deliberately offers no vector/FTS integration.

## Getting started

```sh
go get liteorm.org liteorm.org/dialect/sqlite
```

LiteORM ships its own skills, docs and examples, which track its API; load those rather than writing LiteORM code from memory:

- **Skills:** [`skills/`](https://github.com/go-again/liteorm/tree/main/skills) in the LiteORM repository — start with `using-liteorm`, then `sqlite-search`, `orm-models`, `query-builder`, `migrations`, `encryption`, `porting-from-gorm` and `pitfalls` as the task needs.
- **Docs:** [liteorm.org](https://liteorm.org).
- **API reference:** [pkg.go.dev/liteorm.org](https://pkg.go.dev/liteorm.org) and [pkg.go.dev/liteorm.org/dialect/sqlite](https://pkg.go.dev/liteorm.org/dialect/sqlite).
- **Runnable examples:** [`examples/`](https://github.com/go-again/liteorm/tree/main/examples) in the LiteORM repository.
