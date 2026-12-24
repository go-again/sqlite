# Coverage: gorm

Last reviewed against `gorm.io/gorm v1.31.1` on 2026-05-29.

The version is pinned in this module's `go.mod`. When you bump it, walk this file top to bottom; the public interfaces are stable but methods do get added across minor releases. Compile-time satisfaction is enforced by `gorm/interfaces_test.go`; if gorm grows a method we haven't implemented, that test fails to build with the method name in the error.

## Status legend

- **✓ typed** — implemented in this module's `gorm/` package and exercised by a test in `gorm/*_test.go`.
- **⚠ inherited** — implemented upstream in `gorm.io/gorm/migrator`, used unchanged by the embedded `migrator.Migrator` field in our `Migrator`. Works because the upstream code works. Not exercised by a test we own.
- **✗** — not implemented; calling it returns whatever the embedded upstream default returns (typically an error).

## gorm.Dialector

The primary contract. Every method below is implemented on our `Dialector` type in `gorm/sqlite.go`.

| Method | Status | Test | Notes |
|---|---|---|---|
| `Name() string` | ✓ typed | `TestDialector` | Returns `"sqlite"`. |
| `Initialize(*DB) error` | ✓ typed | `TestDialector`, `TestGorm_AutoMigrate_CreatesTable` | Registers default callbacks; gates `RETURNING`-aware clauses on the SQLite release that introduced the clause. |
| `Migrator(*DB) Migrator` | ✓ typed | `TestGorm_AutoMigrate_CreatesTable` | Returns our `Migrator{migrator.Migrator{...}}` wrapper. |
| `DataTypeOf(*schema.Field) string` | ✓ typed | `TestGorm_AutoMigrate_CreatesTable` | bool→numeric, int/uint→integer (auto-increment becomes `integer PRIMARY KEY AUTOINCREMENT`), float→real, string→text, time→datetime, bytes→blob. |
| `DefaultValueOf(*schema.Field) clause.Expression` | ✓ typed | covered transitively via AutoMigrate | `NULL` for auto-increment, `DEFAULT` otherwise. |
| `BindVarTo(clause.Writer, *Statement, any)` | ✓ typed | covered transitively | Always emits `?`. |
| `QuoteTo(clause.Writer, string)` | ✓ typed | covered transitively | Backtick-quoted identifiers with `.`-aware delimiting. |
| `Explain(string, ...any) string` | ✓ typed | covered transitively | Delegates to `logger.ExplainSQL` with `"` quote char. |

## gorm.Migrator

Returned by `Dialector.Migrator(db)`. We embed `gorm.io/gorm/migrator.Migrator` to inherit the long tail of methods and override the SQLite-specific ones. Tests live in `gorm/integration_test.go`.

### Schema

| Method | Status | Test |
|---|---|---|
| `AutoMigrate(dst ...any) error` | ⚠ inherited | `TestGorm_AutoMigrate_CreatesTable`, `TestGorm_NewWithConfig`, `TestGorm_SQLite3DriverName` |
| `CurrentDatabase() string` | ✓ typed | covered transitively | Overridden to use `PRAGMA database_list`. |
| `FullDataTypeOf(*schema.Field) clause.Expr` | ⚠ inherited | — |
| `GetTypeAliases(string) []string` | ⚠ inherited | — |

### Tables

| Method | Status | Test |
|---|---|---|
| `CreateTable(dst ...any) error` | ⚠ inherited | covered transitively via AutoMigrate |
| `DropTable(dst ...any) error` | ✓ typed | — | Overridden to drop in dependency order with foreign keys off, on one connection (`RunWithoutForeignKey`), so the PRAGMA and the DROPs cannot land on different pooled connections. |
| `HasTable(dst any) bool` | ✓ typed | `TestGorm_AutoMigrate_CreatesTable` | Reads `sqlite_master`. |
| `RenameTable(oldName, newName any) error` | ⚠ inherited | — |
| `GetTables() ([]string, error)` | ✓ typed | — | Reads `sqlite_master WHERE type='table'`. |
| `TableType(dst any) (TableType, error)` | ⚠ inherited | — |

### Columns

| Method | Status | Test |
|---|---|---|
| `AddColumn(dst any, field string) error` | ⚠ inherited | — |
| `DropColumn(dst any, field string) error` | ✓ typed | `TestRebuild_ForeignKeyCascadeKeepsChildren/DropColumn`, `TestRebuild_KeepsTriggersIndexesAndOptions/DropColumnKeepsUniqueIndex`, `TestRebuild_KeepsTriggersIndexesAndOptions/DropColumnDropsItsIndex`, `TestMigrator_TableNameArgument` | SQLite's own `ALTER TABLE DROP COLUMN`, after dropping the indexes the column is part of: rows, other indexes, triggers and table options stay, nothing cascades. Takes a table name as well as a model. |
| `AlterColumn(dst any, field string) error` | ✓ typed | `TestRebuild_*`, `TestMigrator_TableNameArgument`, `TestGorm_Migrator_RecreateRollbackOnCheckConstraint` | Table rebuild with the new column definition (see "Table rebuild" below). Needs a model; a bare table name is an error, not a panic. |
| `MigrateColumn(dst any, *schema.Field, ColumnType) error` | ⚠ inherited | — |
| `MigrateColumnUnique(dst any, *schema.Field, ColumnType) error` | ⚠ inherited | — |
| `HasColumn(dst any, field string) bool` | ✓ typed | `TestMigrator_HasColumnHasConstraintExact` | Exact, case-insensitive name match in `pragma_table_xinfo` (generated columns included); no substring or `LIKE`-wildcard matches. |
| `RenameColumn(dst any, oldName, field string) error` | ⚠ inherited | — |
| `ColumnTypes(dst any) ([]ColumnType, error)` | ✓ typed | `TestRebuild_TabIndentedDDL` | Parses DDL via `ddl.go`; a tab is whitespace, never a quote. |

### Views

| Method | Status | Test |
|---|---|---|
| `CreateView(name string, ViewOption) error` | ⚠ inherited | — |
| `DropView(name string) error` | ⚠ inherited | — |

### Constraints

| Method | Status | Test |
|---|---|---|
| `CreateConstraint(dst any, name string) error` | ✓ typed | `TestRebuild_ForeignKeyCascadeKeepsChildren/AutoMigrateAddsConstraint`, `TestRebuild_ForeignKeyCheckRollsBack` | Table rebuild. A foreign key the existing rows violate fails `foreign_key_check` and rolls back. |
| `DropConstraint(dst any, name string) error` | ✓ typed | covered by the rebuild tests | Table rebuild. |
| `HasConstraint(dst any, name string) bool` | ✓ typed | `TestMigrator_HasColumnHasConstraintExact` | Looks the name up among the parsed DDL's `CONSTRAINT` fields; text in a string literal or a `LIKE`-wildcard match does not count. |

### Indexes

| Method | Status | Test |
|---|---|---|
| `CreateIndex(dst any, name string) error` | ✓ typed | `TestGorm_AutoMigrate_CreatesTable` (via uniqueIndex tag) |
| `DropIndex(dst any, name string) error` | ✓ typed | — |
| `HasIndex(dst any, name string) bool` | ✓ typed | `TestGorm_AutoMigrate_CreatesTable` |
| `RenameIndex(dst any, oldName, newName string) error` | ✓ typed | — | DROP + recreate with renamed-in-source SQL. |
| `GetIndexes(dst any) ([]Index, error)` | ✓ typed | `TestMigrator_GetIndexesDoesNotForceLogging` | Uses `PRAGMA index_list` + `PRAGMA index_info`; logs at the caller's logger level (no forced `Debug()`). |

### Table rebuild

`AlterColumn`, `CreateConstraint` and `DropConstraint` (and `AutoMigrate` through them) rebuild the table by SQLite's documented procedure, in one transaction on one connection.

| Behavior | Test |
|---|---|
| Foreign keys are off for the rebuild on that connection and restored after it, so the DROP of the old copy cannot cascade into referencing rows; `foreign_key_check` over the table and its referencing tables runs before commit | `TestRebuild_ForeignKeyCascadeKeepsChildren`, `TestRebuild_ForeignKeysRestored`, `TestRebuild_ForeignKeyCheckRollsBack` |
| Inside a transaction with foreign keys on (where SQLite ignores the PRAGMA), a rebuild of a referenced table fails with `ErrRebuildInTransaction`; an unreferenced table rebuilds | `TestRebuild_ForeignKeyCascadeKeepsChildren/AlterColumnInTransaction*` |
| The copy list is every ordinary column the old and new tables share (`pragma_table_xinfo`), quoted, so a non-ASCII column keeps its data; generated columns and constraints are never copied | `TestRebuild_NonASCIIColumnKeepsData`, `TestSharedColumns` |
| A tab in the stored DDL is whitespace, not a quote | `TestRebuild_TabIndentedDDL`, `TestParseDDL_TabsAndOptions` |
| Indexes, triggers and table options (`STRICT`, `WITHOUT ROWID`) are kept; views reading the table survive the rename (`legacy_alter_table` on for the rebuild only) | `TestRebuild_KeepsTriggersIndexesAndOptions` |
| `foreign_keys` and `legacy_alter_table` are put back on the connection after a failed statement, a failed rebuild or a canceled context (`RunWithoutForeignKey` too); a pooled connection whose restore fails is discarded | `TestRunWithoutForeignKey_RestoresSettings` |

## gorm.ErrorTranslator

Optional interface. Activated by `gorm.Config{TranslateError: true}`.

| Method | Status | Test |
|---|---|---|
| `Translate(err error) error` | ✓ typed | `TestErrorTranslator`, `TestGorm_UniqueViolation_TranslatedToErrDuplicatedKey`, `TestErrorTranslatorUnwraps` | Looks through wrapping (`errors.As`), so a `%w`-wrapped driver error from a tracing `ConnPool` translates. |

Translation table:

| `*Error.ExtendedCode()` | maps to |
|---|---|
| `SQLITE_CONSTRAINT_UNIQUE` (2067) | `gorm.ErrDuplicatedKey` |
| `SQLITE_CONSTRAINT_PRIMARYKEY` (1555) | `gorm.ErrDuplicatedKey` |
| `SQLITE_CONSTRAINT_FOREIGNKEY` (787) | `gorm.ErrForeignKeyViolated` |
| Everything else | passes through unchanged |

Other `SQLITE_CONSTRAINT_*` codes (CHECK, NOTNULL, TRIGGER, ROWID) intentionally do not map because gorm has no equivalent sentinel. Surface as the original `*sqlite.Error`.

## gorm.SavePointerDialectorInterface

Optional interface. Activated when gorm needs nested transactions.

| Method | Status | Test |
|---|---|---|
| `SavePoint(*DB, name string) error` | ✓ typed | covered transitively via `db.Transaction` | Returns the statement's error. |
| `RollbackTo(*DB, name string) error` | ✓ typed | `TestDialector_SavePointErrors` | Returns the statement's error, so a failed `ROLLBACK TO` is not reported as success. |

## Optional interfaces we don't currently implement

- `gorm.ParamsFilter` — for filtering query parameters; rare, not needed.
- `gorm.MigratorIndexInterface` — doesn't exist in gorm as a separate interface; index methods are part of `gorm.Migrator`.

## Known behavior differences from glebarez

- `gorm.ErrorTranslator.Translate` prefers `interface{ ExtendedCode() int }` (this module) over `interface{ Code() int }` (glebarez). Both produce `gorm.ErrDuplicatedKey` for unique violations; glebarez does it via the full extended code, we do it via the same code. End-state is identical.
- Receiver name typo fix: `SavePoint` and `RollbackTo` had a `dialectopr` receiver in glebarez; we corrected to `dialector` per `ST1016`.

## `OpenConfig` handle lifecycle

| Behavior | Test |
|---|---|
| A query after `(*DB).Close` returns `database/sql`'s closed error; `Close` is idempotent | `TestUseAfterClose` |
| `Close` is safe for concurrent use, also through copies of the struct | `TestCloseConcurrent` |
| A `Config` that `sqlite.Open` refuses is refused with `Config.Validate`'s error as is, matching `sqlite.ErrInvalidPragma` for a bad pragma | `TestOpenConfig_URIParamsChecked`, `TestOpenConfig_InvalidPragmaMatchable` |
| `Config.VFSCloser` is owned from the call: closed by `Close` after the pool (once), and on every error return | `TestOpenConfig_VFSCloser` |
| `OpenInMemory` is one in-memory database shared by the whole pool (a unique shared-cache name per call), so a second connection sees the first one's tables | `TestGorm_OpenInMemorySharedAcrossPool` |

## Verification recipe

```sh
# Compile-time interface drift catcher.
go test -c -o /dev/null ./gorm/

# Local-tests pass.
just test
```

If gorm bumps and the first command fails, the error message names the method that was added; decide whether to implement, stub, or document the gap.

## Upstream suite

Beyond the per-method matrix above, the full `gorm.io/gorm/tests` integration suite runs against this dialector via a thin shim, pinned to the same gorm version go.mod depends on. The setup, reproduction recipe, and reasoning for each shim flag live in [gorm-upstream.md](../upstream/gorm.md). The same recipe is enforced by the `gorm-upstream` CI job.

## Virtual-table extensions through gorm

The `ext/` vtab modules (`csv`, `lines`, `closure`, `bloom`, `spellfix1`, `array`, `statement`) are usable from this dialector with no bridge package — once a module is registered on the pool, its vtab is an ordinary SQL table gorm can drive. The pattern: register the module pool-wide before `Open` (blank-import the module's `auto` sub-package, or install a `Driver.ConnectHook` when the module needs state at registration time, e.g. `csv.RegisterFS` with a sandboxed `fs.FS`), pin the pool with `sqlDB.SetMaxOpenConns(1)` (a `CREATE VIRTUAL TABLE` lives on the conn that issued it), then use plain gorm calls — `db.Exec` for the DDL, `db.Raw` / `db.Table(...).Scan` / `Where` for reads.

`AutoMigrate` does not understand `CREATE VIRTUAL TABLE … USING …`, so the vtab is created out-of-band: raw `db.Exec`, or the typed `csv.Create` / `lines.Create` / `closure.Create` over `db.DB()`. There is intentionally no `csv/gorm` or `lines/gorm` sidecar plugin — those vtabs *are* the table, not a companion index.

## ORM-level vector / full-text search

The tag-driven `vec/gorm` and `fts/gorm` sidecar plugins were **removed** — that capability now lives, first-class, in the **liteorm** project (`liteorm.org`): declarative `vec:` / `fts:` tags, `AutoMigrate`-provisioned sidecars, and typed `search.For[T]` helpers. On plain `gorm.io/gorm`, drive the gorm-free `vec` / `fts` primitives via raw SQL.

For the coverage of the old tag-driven sidecar plugins, see the liteorm project — they were removed here (see above).

---

Last reviewed against gorm.io/gorm on 2026-05-29.
