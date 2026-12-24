# Coverage — connection-level methods (WAL / snapshot / introspection / config)

Typed `(*Conn)` / `(*Stmt)` methods that bind SQLite C-API surface beyond the `database/sql` contract. These complement the SQL-feature matrix in [coverage-sql.md](sql.md) (which is scoped to SQL clauses / PRAGMAs) and the SESSION matrix in [coverage-session.md](session.md). All are thin binds over already-compiled symbols.

## Introspection & telemetry — [`introspect.go`](../../introspect.go), [`stmt.go`](../../stmt.go)

| Method | C symbol | What it returns | Test |
|---|---|---|---|
| `(*Conn).TableColumnMetadata` | `sqlite3_table_column_metadata` | decltype / collation / notnull / pk / autoinc, no SELECT needed | `TestTableColumnMetadata`, `TestTableColumnMetadata_SpecialModes` |
| `(*Conn).Status` | `sqlite3_db_status` | per-conn cache/lookaside counters (current + high-water) | `TestConnStatus`, `TestConnStatus_Reset` |
| `(*Conn).TxnState` | `sqlite3_txn_state` | none / read / write | `TestConnTxnState`, `TestConnTxnState_Read` |
| `(*Stmt).Readonly` | `sqlite3_stmt_readonly` | does the stmt write? (read/write routing) | `TestStmtReadonly` |
| `(*Stmt).Status` | `sqlite3_stmt_status` | per-stmt VM-step / sort / fullscan counters | `TestStmtStatus` |
| `(*Stmt).Explain` / `IsExplain` | `sqlite3_stmt_explain` / `_isexplain` | flip a prepared stmt to EXPLAIN / EXPLAIN QUERY PLAN at runtime (no re-prepare, params carry over) and read the current mode | `TestStmtExplain` |
| `(*Conn).Filename` | `sqlite3_db_filename` | on-disk path of a schema ("" for in-memory/temp) | `TestConn_FilenameAndAutoCommit` |
| `(*Conn).AutoCommit` | `sqlite3_get_autocommit` | true at rest, false inside a transaction | `TestConn_FilenameAndAutoCommit` |
| `errors.Is` on `*Error` with a sentinel exposing `ExtendedCode() int` | — | matches by extended code; how `vault.ErrTampered` matches a query's error | `TestErrorIsExtendedCodeSentinel` |
| Extended code of a failed `sqlite3_open_v2` | `sqlite3_extended_errcode` | a read error while opening keeps its extended code | `TestUserVFS_ReadFailure` (`vfs`), `TestDamagedPage` (`vfs/vault`) |
| `(*Conn).ErrorOffset` | `sqlite3_error_offset` | byte offset of the last parse error's token (-1 if none) | `TestConn_ErrorOffset` |
| `(*Conn).CacheFlush` | `sqlite3_db_cacheflush` | flush dirty pages mid-transaction (no PRAGMA equivalent) | `TestConn_CacheFlushAndFileControl` |
| `(*Conn).SetFileControlInt` / `ResetCache` | `sqlite3_file_control` (int ops / `RESET_CACHE`) | generic int file-control escape hatch; drop page cache | `TestConn_CacheFlushAndFileControl` |
| `FileControl*` with schema `""` | `sqlite3_file_control` | `""` means `main`, as the docs promise | `TestFileControl_EmptySchemaIsMain` |

### Package-level C-API helpers — [`runtime.go`](../../runtime.go)

Process-global, connection-independent (serialized through one mutex-guarded TLS).

| Function | C symbol | Notes | Test |
|---|---|---|---|
| `KeywordCount` / `KeywordName` / `IsKeyword` | `sqlite3_keyword_count` / `_name` / `_check` | the build's reserved-word set (authoritative for identifier quoting) | `TestRuntime_Keywords` |
| `CompileOptionUsed` / `CompileOptionGet` | `sqlite3_compileoption_used` / `_get` | probe the build's feature flags | `TestRuntime_CompileOptions` |
| `StrGlob` / `StrLike` / `Complete` | `sqlite3_strglob` / `_strlike` / `_complete` | exact GLOB/LIKE without a query; statement-boundary check | `TestRuntime_StringUtils` |

Not wrapped: `sqlite3_memory_used` / heap-limit / `status64` — modernc disables SQLite's memstat (they return 0); use Go's `runtime/metrics` instead.

### Process-wide durability & locking switches — [`durability.go`](../../durability.go)

Switches in the transpiled library's unix VFS (`modernc_fdatasync` / `modernc_ofd_locking`, not part of the SQLite C API); stubs report "unavailable" on non-unix targets.

| Function | Lib symbol | Notes | Test |
|---|---|---|---|
| `Fdatasync` / `FdatasyncEnabled` | `modernc_fdatasync` | commit with fdatasync(2) instead of fsync(2) — same durability, often about half the commit time on journaling file systems; opt-in; `ErrFdatasyncUnavailable` on macOS/Windows | `TestFdatasync` |
| `OFDLocking` / `OFDLockingEnabled` | `modernc_ofd_locking` | Linux Open File Description locks, which survive any `close(2)` of another descriptor of the file (POSIX locks do not); opt-in, set before the first open; `ErrOFDLockingTooLate` / `ErrOFDLockingUnavailable` | `TestOFDLocking` |

`SQLITE_LIMIT_SCHEMA` / `SQLITE_LIMIT_TRIGGER_STEPS` join the other `SQLITE_LIMIT_*` identifiers for `Conn.GetLimit` / `SetLimit` (`TestNewLimits`).

## Virtual-table authoring helpers — [`module.go`](../../module.go), [`vtab.go`](../../vtab.go)

Beyond `CreateModule` / `CreateEponymousModule` / `CreateModuleSplit` / `DeclareVTab`, the advanced hooks a Go-implemented module can use:

| Symbol | C symbol | What it does | Test |
|---|---|---|---|
| `(*Conn).OverloadFunction` | `sqlite3_overload_function` | declare a stub function so a module's xFindFunction can give a name (e.g. `MATCH`) a table-specific meaning; the name is then accepted at prepare time | `TestOverloadFunction` |
| `VTabFunctionFinder` (optional `VTab` interface) | `xFindFunction` | a module overrides a SQL function applied to its columns — return a Go scalar impl + an op (0 = plain override; ≥150 = an indexable-constraint operator like `MATCH`). Registered ids are cached per (name, nArg) and freed on disconnect | `TestVTabFindFunction`, `examples/features/advanced/vtab-overload` |
| `VTabVolatileArgs` (optional `VTab` interface) | — | a table returning true from `VolatileArgs()` gets its `Filter` constraint values and `Insert`/`Update` columns as zero-copy views of SQLite's buffers, valid only during the call (same contract as `FunctionImpl.VolatileArgs`) | `TestVolatileArgsVTab`, `TestVTabVolatileFilter`, `TestVTabVolatileUpdate` |
| `VTabDistinct` / `VTabDistinctMode` | `sqlite3_vtab_distinct` | called from `BestIndex`, reports how much the query relaxes row ordering/duplication so the module can skip work (grouped / distinct / unordered) | `TestVTabDistinct` |
| `ErrVTabConstraint` | `xBestIndex` → `SQLITE_CONSTRAINT` | a `BestIndex` that returns it (wrapped or not) refuses only the proposed plan; the planner tries another, e.g. one that feeds a required constraint from an outer loop of a join. The six constraint-driven ext vtabs (statement, transitive_closure, bloom, fsdir, array, spellfix1) use it, also for an optional constraint whose absence would give wrong rows (transitive_closure's create-time tablename overridden from a join, fsdir depth, spellfix1 scope / top) | `TestVTab_ErrVTabConstraintRejectsPlan`, `ext/*/join_constraint_test.go` |
| per-connection module registration | `sqlite3_create_module_v2` (pAux + xDestroy) | each `CreateModule` / `CreateEponymousModule` / `CreateModuleSplit` call mints its own id; another connection registering the same name keeps its own ctor, and SQLite releases the registration when the connection closes or re-registers the name | `TestVTabModule_RegistrationIsPerConnection`, `TestVTabModule_ReleasedOnClose` |
| cursor and table errors reach the caller | `zErrMsg` | `Open` / `Filter` / `Next` / `Column` / `Rowid` errors carry their message; a failing `Destroy` fails `DROP TABLE` (SQLite reports the code only) and keeps the table | `TestVTab_CursorErrorsReachTheCaller`, `TestVTab_DestroyErrorFailsDropTable` |
| a panicking module method fails the statement, not the process | — | every vtab trampoline recovers; `Eof` (no error result) reports a row and the next `Column` / `Rowid` / `Next` returns the panic (⚠ a query that makes none of those calls for the row, such as `LIMIT 1` without a column or `EXISTS`, sees one extra row and no error); rtree geometry/query callbacks and FTS5 tokenizers recover too | `TestVTab_PanicBecomesError`, `TestVTab_ConstructorPanicBecomesError`, `TestCallbackPanics_RTreeAndFTS5` |

`⚠ vtab_rhs_value` (constraint RHS at plan time) is ready to add on the same `bestIndexRawCtx` plumbing; the `vtab_in` batch-`IN` family and `vtab_nochange` need a vtab-API extension (raw values inside Filter/Column) — tracked in `.plans/plan-gosqlite-feature-backlog.md`.

## WAL control — [`wal.go`](../../wal.go)

| Method | C symbol | Notes | Test |
|---|---|---|---|
| `(*Conn).WALCheckpoint` | `sqlite3_wal_checkpoint_v2` | mode (PASSIVE/FULL/RESTART/TRUNCATE) + returned log/checkpointed frame counts | `TestWALCheckpoint` |
| `(*Conn).WALAutoCheckpoint` | `sqlite3_wal_autocheckpoint` | auto-checkpoint frame threshold | `TestWALCheckpoint` |
| `(*Conn).RegisterWALHook` | `sqlite3_wal_hook` | post-commit callback; a non-nil error fails the statement but the commit stands (see the next row); replaces auto-checkpoint | `TestWALHook`, `TestWALHook_Error` |
| `RegisterWALHook` error after the commit | `sqlite3_wal_hook` | the hook runs after the commit: its error fails the statement with SQLITE_ERROR (without the hook's message) but the change stays, so a retry duplicates it | `TestWALHook_ErrorAfterDurableCommit` |

## Snapshot (WAL point-in-time) — [`snapshot.go`](../../snapshot.go)

| Method | C symbol | Test |
|---|---|---|
| `(*Conn).GetSnapshot` | `sqlite3_snapshot_get` | `TestSnapshot`, `TestSnapshot_CmpAndGuards` |
| `(*Conn).OpenSnapshot` | `sqlite3_snapshot_open` | `TestSnapshot_OpenAndRecover`, `TestSnapshot_CmpAndGuards` (closed/nil guards) |
| `(*Conn).SnapshotRecover` | `sqlite3_snapshot_recover` | `TestSnapshot_OpenAndRecover` |
| `(*Snapshot).Cmp` / `Close` | `sqlite3_snapshot_cmp` / `_free` | `TestSnapshot_CmpAndGuards` |
| outlives the connection that captured it: `Cmp` / `Close` use a TLS of their own | `sqlite3_snapshot_cmp` / `_free` | `TestSnapshot_OutlivesItsConnection` |

## Progress & config — [`control.go`](../../control.go)

| Method | C symbol | Notes | Test |
|---|---|---|---|
| `(*Conn).SetProgressHandler` | `sqlite3_progress_handler` | periodic VM-instruction callback; return true to interrupt. Shares the connection's single slot with the driver's context-cancellation check (see "Context cancellation" below) | `TestProgressHandler`, `TestUserProgressHandlerSharesSlot` |
| `(*Conn).RegisterBusyHandler` | `sqlite3_busy_handler` | programmable lock-contention retry (adaptive/jittered back-off); the callback alternative to a fixed busy_timeout. A user handler replaces the driver's context-aware busy callback, so its waits do not end with the context | `TestRegisterBusyHandler` |
| `(*Conn).SetDBConfig` / `QueryDBConfig` | `sqlite3_db_config` | boolean flags incl. security-only DEFENSIVE / TRUSTED_SCHEMA / WRITABLE_SCHEMA (no PRAGMA equivalent), via `libc.VaList` | `TestDBConfig`, `TestDBConfig_Effect` |
| `SetDBConfig` / `QueryDBConfig` with a non-boolean op | `sqlite3_db_config` | refused before the call: every boolean `SQLITE_DBCONFIG_*` op is passed through (exported constant or not); MAINDBNAME / LOOKASIDE (SQLite would read the on/off int as a pointer and crash), FP_DIGITS and unknown ops are refused | `TestDBConfig_RejectsNonBooleanOps` |

## Context cancellation — [`ctxwait.go`](../../ctxwait.go), [`tx.go`](../../tx.go), [`rows.go`](../../rows.go)

A call's context ends not just a running statement (via `sqlite3_interrupt`) but every wait the call can block in. Only the waits watch the context; a context with no deadline or cancellation changes nothing.

| Wait / case | Mechanism | Test |
|---|---|---|
| Lock wait under `busy_timeout` (any `ExecContext` / `QueryContext` / `PrepareContext`) | `ctxBusyCallback` replaces SQLite's default busy callback with the same retry schedule plus a context check (`sqlite3_busy_handler`); a user `RegisterBusyHandler` is left alone | `TestBusyWaitEndsWithContext` |
| `Tx.Commit` waiting for a reader's lock | `tx` keeps the `BeginTx` context; COMMIT runs under it (Rollback deliberately does not). BEGIN/COMMIT/ROLLBACK watch the context only while waiting and are never interrupted, since SQLite checks for an interrupt after the COMMIT has taken effect | `TestCommitWaitEndsWithBeginTxContext`, `TestCommitAfterCanceledStatementCommits` |
| `Rows.Next` / `Rows.Close` finishing an autocommit write (`INSERT … RETURNING`) | rows keep the query's context for their steps and reset/finalize | `TestRowsWaitEndsWithContext` |
| `PrepareContext` / `BeginTx` with an already-done context | fail at once with the context's error | `TestDoneContextFailsFast` |
| `Open(ctx, cfg)` with an already-done context | returns before anything is created; closes a caller's `Config.VFSCloser`; error matches `ctx.Err()` | `TestOpenDoneContext` |
| `Open(ctx, cfg)`'s first connection | ctx is checked before the connection is made and bounds its ping; an error from either matches `ctx.Err()` | `TestOpenFirstConnectionUnderContext` |
| `Open(ctx, cfg)` after it returns | ctx is not retained: canceling it leaves the handle and connections opened later unaffected | `TestOpenContextNotRetained` |
| `crypto.Open(ctx, cfg, opts)` with an already-done context, and after it returns | no VFS registered, no file, caller's `VFSCloser` closed; ctx not retained | `vfs/crypto`: `TestOpenDoneContext`, `TestOpenContextNotRetained`, `TestOpenOwnsCallerVFSCloser` |
| `QueryContext`'s own prepare waiting for a shared-cache schema lock | prepares through `newStmtContext`, as `ExecContext` does | `TestQueryPrepareWaitEndsWithContext` |
| Cancel landing before the statement's VM starts (e.g. while binding) — SQLite discards that interrupt | progress handler checks a canceled flag every 1000 VM steps during a cancelable call, sharing the slot with `SetProgressHandler`; the flag counts only during a cancelable call and is cleared when it ends, so it cannot interrupt a later call | `TestCanceledStopsStatementViaProgress`, `TestUserProgressHandlerSharesSlot`, `TestCancelDoesNotLeakIntoNextCall` |
| Shared-cache table lock (`SQLITE_LOCKED_SHAREDCACHE`), where `busy_timeout` does not apply | `retry`'s unlock-notify wait is also woken by `context.AfterFunc`; BEGIN/COMMIT/ROLLBACK go through the statement path, so BEGIN waits instead of failing with 262 | `TestSharedCacheWaitEndsWithContext` |

## `Config` validation — [`open_config.go`](../../open_config.go)

| Rule | Test |
|---|---|
| `Config.URIParams` refuses a key with a field of its own, before anything is created | `TestOpenURIParamsRejectsFieldKeys` |
| `Config.URIParams` refuses a pragma `Config.Pragmas` also sets, or one set twice in any spelling | `TestOpenURIParamsRejectsPragmaOverlap`, `TestConfigValidateURIParams` |
| `Config.URIParams` refuses any other key with more than one value, and `_loc` together with `_timezone` | `TestConfigValidateURIParams` |
| `Pragmas.Validate` refuses a setting made twice: by a typed field and an `Extra` key, or by two `Extra` keys (case, `main.`, `default_cache_size`, a schema prefix on a connection-wide pragma) | `TestPragmasValidateRejectsTwice` |
| `OpenShared`'s store lives only while a connection to it is open | `TestOpenSharedLivesWithItsConnections` |
| A plain-path DSN carrying SQLite's own parameters (`mode`, `cache`, `immutable`, …), which SQLite reads only in a `file:` URI, is an error instead of opening without them; the driver's `_…` flags and `vfs` still work there | `TestPlainPathRejectsURIParams` |
| `crypto.Open` checks `Config` before it registers its VFS, and refuses `vfs` and `mode=memory` URI parameters in its own terms | `vfs/crypto`: `TestOpenValidatesBeforeSetup` |

## Statement lifecycle & row scanning — [`conn.go`](../../conn.go), [`stmt.go`](../../stmt.go), [`rows.go`](../../rows.go), [`rows_go127.go`](../../rows_go127.go)

| Behavior | Mechanism | Test |
|---|---|---|
| Closing a connection with a statement or rows still open (driver used directly) | the conn records every statement it prepares until `finalize`; `Close` finalizes the cached and still-open ones right after `sqlite3_close_v2`, so the connection does not live on as a zombie holding its lock, file descriptors and VFS; a stmt or rows closed afterwards does nothing, one used afterwards returns `driver.ErrBadConn` | `TestCloseFinalizesOpenStatements` |
| Statements `Prepare` returns, and those the statement cache keeps | prepared with `SQLITE_PREPARE_PERSISTENT`, so kept statements take no lookaside memory; one-shot `Query` statements and script statements are not | `TestPreparedStatementsKeepLookaside` |
| A connection-bound statement (`tx.Prepare`, `(*sql.Conn).PrepareContext`) run again, or closed, while its `Rows` are open | the open rows own the statement's handle until they close (`stmt.rows`); another run prepares a statement of its own, and `Close` hands the handle to the rows, which finalize it | `TestStmtTwoOpenRows`, `TestStmtExecWhileRowsOpen`, `TestStmtCloseWhileRowsOpen` |
| Arguments of a multi-statement `Exec` / `Query` | positional arguments are taken in order across the statements, `?NNN` / `$NNN` counting from the statement's first; a named argument is found by name in each (`scriptArgs`) | `TestScriptArgsConsumedInOrder` |
| A positional argument no parameter takes | an error before the statement (or a script's last statement) runs; an unused named argument is allowed | `TestExtraArgsRejected` |
| `_inttotime` with `_time_integer_format` | an INTEGER in a DATE / DATETIME / TIMESTAMP column is read in the unit the format names (`unix`, `unix_milli`, `unix_micro`, `unix_nano`); mattn's seconds-or-milliseconds guess applies only with no format set | `TestIntToTimeHonorsIntegerFormat` |
| `ColumnTypeScanType` of a date-typed column | `time.Time` exactly when `Next` delivers one: for an INTEGER only under `_inttotime`, for TEXT under `_texttotime`, and only for DATE / DATETIME / TIMESTAMP (`timeDeclType`, the set `Next` converts) | `TestScanTypeMatchesValue` |
| `Rows.Scan` on Go 1.27 | `driver.RowsColumnScanner`: `ScanColumn` stores INTEGER, FLOAT, TEXT and NULL columns into the common destinations (`*int64`, `*int`, `*int32`, `*float64`, `**float64`, `*bool`, `*string`, `sql.Null*`) without boxing, and falls back to `Next`'s value and `sql.ConvertAssign` wherever the result could differ | `TestScanColumnMatchesNext` |

## Lazy collation registration — [`collation_needed.go`](../../collation_needed.go)

| Method | C symbol | Notes | Test |
|---|---|---|---|
| `(*Conn).CollationNeeded` | `sqlite3_collation_needed` | fires when a statement references an undefined collation; handler defines it on demand (typically via `RegisterCollation`) | `TestCollationNeeded_Custom` |
| `(*Conn).AnyCollationNeeded` | (built on the above) | defines every unknown collation as byte-wise/BINARY so foreign schemas open/ATTACH/restore without "no such collation sequence" | `TestCollationNeeded_AnyFakesBinary`, `TestCollationNeeded_DrainOnClose` |

## Closed connections and extensions — [`conn.go`](../../conn.go), [`limits.go`](../../limits.go), [`busy.go`](../../busy.go), [`driver.go`](../../driver.go)

| Behavior | Mechanism | Test |
|---|---|---|
| A `*Conn` method called after the connection closed (`GetLimit`, `SetLimit`, `IsReadOnly`, `Serialize`, `Deserialize`, `NewBackup`, `NewRestore`, `ColumnInfo`, `RegisterBusyHandler`, `RegisterFunc`, `RegisterAggregator`, `RegisterCollation`, `RegisterWindowFunction`) | returns an error wrapping `driver.ErrBadConn` (the limits return -1, `RegisterBusyHandler` does nothing) instead of handing SQLite a NULL `sqlite3*`, which this build does not check | `TestClosedConnMethods` |
| `Driver.Extensions` | loaded with only the C API enabled (`SQLITE_DBCONFIG_ENABLE_LOAD_EXTENSION`); the SQL function `load_extension()` stays disabled | `TestDriverExtensionsKeepSQLFunctionOff` |

## Reflective UDF registration — [`compat_register.go`](../../compat_register.go), [`windows.go`](../../windows.go)

| Behavior | Mechanism | Test |
|---|---|---|
| An error a `RegisterAggregator` `Step` returns | fails the query; a Step returning anything but nothing or an error is refused at registration | `TestRegisterAggregator_StepError`, `TestRegisterAggregator_StepSignature` |
| `RegisterAggregator` constructor returning an interface, or `(State, error)` | methods are called bound to the instance, so an interface's receiver-less method types work; the constructor's error fails the query, a nil state is an error | `TestRegisterAggregator_InterfaceAndErrorConstructors` |
| `RegisterAggregator` aggregate over a window | frames starting at UNBOUNDED PRECEDING, and frames of an OVER clause with EXCLUDE (which SQLite steps afresh), work; any other sliding frame fails with an error naming `RegisterWindowFunction` (SQLite refuses an aggregate without an inverse in any OVER clause, and never recomputes a frame for an inverse that fails) | `TestRegisterAggregator_SlidingWindow`, `TestRegisterAggregator_WindowUnboundedStart` |
| The C copy of a function or collation name | freed once SQLite has copied it (`withCName`), not kept per registration per connection | `TestReflectiveRegistrationFreesName` |
| A `time.Time` a function returns (`RegisterFunc`, `RegisterFunction`, a vtab column) | an integer, as modernc stores it: Unix seconds, or the `_time_integer_format` unit when one is set | `TestFunctionTimeResult`, modernc's `TestRegisteredFunctions/dates` |

## UDF function-context substrate — [`function_context.go`](../../function_context.go)

Methods on `*FunctionContext` (the value passed to scalar / aggregate / window callbacks).

| Method | C symbol | What it does | Test |
|---|---|---|---|
| `FunctionImpl.VolatileArgs` | — | TEXT and BLOB arguments of a scalar function and of an aggregate's `Step` / `WindowInverse` are zero-copy views of SQLite's buffers, valid only during the call; copy to keep them | `TestVolatileArgsScalarAndAggregate`, `TestVolatileArgsScalar`, `TestVolatileArgsAggregate` |
| `(*FunctionContext).ResultSubtype` | `sqlite3_result_subtype` | tag the result value's subtype (applied after the result is set) | `TestFunctionContext_Subtype` |
| `(*FunctionContext).ValueSubtype` | `sqlite3_value_subtype` | read an argument's subtype | `TestFunctionContext_Subtype` |
| `(*FunctionContext).SetAuxData` / `GetAuxData` | `sqlite3_set_auxdata` / `sqlite3_get_auxdata` | cache a Go value against a constant argument and reuse it across rows; auto-released (destructor drains the registry) on finalize | `TestFunctionContext_AuxData` |

## Custom FTS5 tokenizer — [`fts5_tokenizer.go`](../../fts5_tokenizer.go)

| Method | C symbol | Notes | Test |
|---|---|---|---|
| `(*Conn).RegisterFTS5Tokenizer` | `fts5_api.xCreateTokenizer` | registers a Go `FTS5Tokenizer` (the `SELECT fts5(?1)` / `bind_pointer` handshake gets the api); reference it as `tokenize='name'`. Per-connection. No other pure-Go driver exposes this. | `TestRegisterFTS5Tokenizer`, `TestRegisterFTS5Tokenizer_DrainOnClose` |

All per-connection callbacks (WAL hook, progress handler, busy handler, rtree geometry/query, collation-needed, FTS5 tokenizer factory) are stored in process-global registries keyed by `c.db` / a minted id and drained in `(*conn).dropHookHandlers` on Close — see [`hooks.go`](../../hooks.go).

## Connectors & connection wrappers — [`connector.go`](../../connector.go)

| Symbol | What it does | Test |
|---|---|---|
| `NewConnector(dsn)` | `driver.Connector` over the registered driver, for `sql.OpenDB` — the hook observability wrappers (otelsql, …) build on; equivalent to `sql.Open("sqlite", dsn)` for opening | `TestNewConnectorOpenDB` |
| `(*Driver).OpenConnector(dsn)` | `driver.DriverContext` — a caller-constructed (mattn-style) Driver gets a Connector, `ConnectHook` / `Extensions` included. `sql.Open` goes through it, so a malformed DSN query string or conflicting `vfs` parameters fail at `sql.Open` (nil `*sql.DB`) rather than at first use | `TestDriverOpenConnector` |
| `AsConn(driverConn)` | the `*Conn` behind `(*sql.Conn).Raw`'s value, following `Unwrap() driver.Conn` (bounded depth); every in-module per-conn helper (`Limit`, `Serialize`, `Deserialize`, `PinConn`, blobstore) uses it, so they work behind a wrapper | `TestAsConnThroughWrapper`, `TestAsConnRejects` |
| `RegisterRemoteScheme(scheme, opener)` — [`remote.go`](../../remote.go) | hands DSNs that start with `scheme://` to a network driver; every other DSN is local, including a path with `://` further in. Panics on a scheme no DSN can dispatch to | `TestDSNScheme`, `TestLocalPathContainingSchemeSeparator`, `TestRegisterRemoteSchemeDispatch`, `TestRegisterRemoteSchemePanics` |

## Incremental BLOB I/O and the preupdate hook — [`blob.go`](../../blob.go), [`pre_update_hook.go`](../../pre_update_hook.go)

| Behavior | C symbol | Notes | Test |
|---|---|---|---|
| `(*Blob).ReadAt` / `WriteAt` into a buffer on the caller's stack | `sqlite3_blob_read` / `_write` | the bytes go through a C buffer, so a stack move inside the transpiled C can no longer leave the copy in freed memory (and `-race` pointer checks pass, which a pinned Go buffer does not) | `TestBlob_StackBufferSurvivesStackGrowth` |
| a `Blob` open when its connection closes | `sqlite3_blob_close` | the connection's Close closes it, finishing the zombie close (file and locks released); the Blob's later Close is a no-op and its I/O reports a closed handle | `TestConnClose_ReleasesOpenHandles` |
| `SQLitePreUpdateData.Old` / `New` | `sqlite3_preupdate_old` / `_new` | a pointer element is scanned into like `Rows.Scan`; any other element (the mattn `make([]any, n)` idiom) is replaced by the value | `TestPreUpdate_OldNewScanIntoPointers` |

## `sqlitex` helpers — [`sqlitex/`](../../sqlitex/)

| Behavior | Notes | Test |
|---|---|---|
| `Save` / `ImmediateTransaction` / `Migrate` clean up after a cancel | ROLLBACK TO / RELEASE / ROLLBACK / COMMIT run under `context.WithoutCancel`, so a canceled operation never leaves its savepoint or transaction (and its aborted work) open on the connection; a cancel that lands after the work still rolls back (as `Transaction` does); a failed COMMIT is rolled back; cleanup failures are joined to the returned error, which is otherwise returned unchanged; a RELEASE that finds the savepoint gone when the work was to be kept is reported | `TestSave_RollsBackAfterCancel`, `TestImmediateTransaction_RollsBackAfterCancel`, `TestImmediateTransaction_RollsBackAfterLateCancel`, `TestMigrate_RollsBackAfterCancel`, `TestSaveAndImmediateTransaction_ReturnErrorUnchanged`, `TestSave_ReportsLostWork` |
| `LoadMigrations` / `Migrate` reject version 0 | a fresh database's `user_version` is 0, so a `0000_` file would be skipped silently; versions start at 1 | `TestLoadMigrations_RejectsVersionZero` |

## Online backup and callback ids — [`backup.go`](../../backup.go), [`callback_table.go`](../../callback_table.go)

| Behavior | C symbol | Notes | Test |
|---|---|---|---|
| `(*Backup).Step` / `Finish` / `Commit` / `Close` error text | `sqlite3_backup_step` / `_finish` | the error is built from the result code alone; SQLite sets no message for a step, so reading the source connection's last message gave a stale or "not an error" text | `TestBackup_StepErrorHasNoStaleMessage` |
| callback ids are not reused right after a drop | — | ids come from a counter that skips 0 and live ids, so a stale `drop` of a released id cannot remove a newer registration that got the same id | `TestCallbackTable_StaleDropKeepsLiveEntry` |

Last reviewed against the transpiled SQLite conn-method surface on 2026-11-29.
