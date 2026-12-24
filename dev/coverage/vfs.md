# Coverage — vfs/ wrappers

Tracks each sub-package under [`vfs/`](../../vfs/). The root `vfs/` package offers two surfaces: `vfs.New`/`NewReader` turn any `fs.FS` or `io.ReaderAt` into a read-only SQLite VFS (an adapter registered through `vfs.Register`), and it exposes a public user-implementable `VFS` / `File` interface (`vfs.Register`) so downstream code can back a *writable* database with arbitrary Go storage through one generic dispatcher. Everything else wraps a base VFS to add a specific capability (encryption, checksum) by intercepting xRead / xWrite.

Status legend:

- ✓ landed — code + tests + docs shipped
- ⚠ partial — code shipped but coverage incomplete, or a feature gated
- ✗ deferred — analyzed and chosen for a later round
- ✗ skipped — analyzed and intentionally dropped (overlap with existing surface)

## Sub-packages

| sub-package | Upstream | Status | Entry | Test pin |
|---|---|---|---|---|
| `vfs/` (root, fs.FS adapter) | [ncruces vfs/readervfs](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs/readervfs) | ✓ landed | `vfs.New(fs.FS)` | `vfs/vfs_test.go` |
| `vfs/` (root, user-implementable VFS) | [ncruces vfs core](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs) | ✓ landed (rollback-journal + WAL via `ShmFile`; in-process shm) | `vfs.Register(name, VFS)` + `vfs.VFS` / `vfs.File` / `vfs.ShmFile` interfaces | `vfs/interface_test.go`, `vfs/shm_test.go` |
| `vfs/crypto` | [ncruces vfs/adiantum](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs/adiantum) + [vfs/xts](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs/xts) | ✓ landed | `crypto.New(Options)` | `vfs/crypto/integration_test.go` |
| `vfs/cksm` | [ncruces vfs/cksm.go](https://github.com/ncruces/go-sqlite3/blob/main/vfs/cksm.go) | ✓ landed | `cksm.New(Options)` + `(*sqlite.Conn).EnableChecksums(schema)` | `vfs/cksm/cksm_test.go` |
| `vfs/mvcc` | [ncruces vfs/mvcc](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs/mvcc) | ✓ landed (Go-native re-implementation, no wbt dep) | `mvcc.New(Options)` | `vfs/mvcc/mvcc_test.go`; a transaction larger than the page cache reads back its own spilled pages and truncations (`TestMVCC_SpilledPagesReadBack`, `TestMVCC_CopyAndClearInOneTransaction`) |
| `vfs/memdb` | [ncruces vfs/memdb](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs/memdb) | ✓ landed | `memdb.New(Options)` | `vfs/memdb/memdb_test.go` |
| `vfs.NewReader(io.ReaderAt, size)` | [ncruces vfs/readervfs](https://pkg.go.dev/github.com/ncruces/go-sqlite3/vfs/readervfs) | ✓ landed | `vfs.NewReader(r, n)` | `TestVFS_OpenFromReaderAt`, `TestVFS_NewReader_NilRejected`, `TestVFS_NewReader_NegativeSizeRejected` (`vfs/vfs_test.go`) |

`vfs/crypto` covers both ncruces sub-packages: pick between Adiantum (default, 32-byte key, length-preserving wide-block cipher) and AES-XTS-256 (64-byte key, mandated by some compliance regimes) via the `Options.Cipher` field. The cipher's tweak is domain-separated by file kind (main DB / journal / WAL / temp DB / temp / sub-journal) so the same plaintext at the same page number in different file kinds produces distinct ciphertext. Encryption-at-rest covers everything that hits xRead/xWrite; the WAL `-shm` index file is plaintext because it is process-local coordination state, not row data.

`vfs/crypto` is confidentiality-only with a single raw `Options.Key`. Multi-recipient encryption (a wrapped data key, no shared secret), crash-safe key rotation, tamper-evident storage (per-page integrity + a signed root), and optional rollback resistance via an external anchor live in `gosqlite.org/vfs/vault`, a self-contained container that keeps the keyslot inside the file and where compression and encryption are independent options.

#### vfs/crypto files and units

| Case | Behavior | Test |
|---|---|---|
| Transient databases spilled by a query (DISTINCT, IN (subquery)) and the super-journal of a multi-database transaction | encrypted (`FileKindTransientDB`; super-journals share `FileKindMainJournal`, since recovery opens rollback journals with the super-journal flag); a file with no SQLite type flag gets `FileKindOther`, so nothing reaches the layer below in plaintext | `vfs/crypto/coverage_test.go::TestTransientDBEncrypted`, `TestSuperJournalEncrypted` |
| WAL truncated by `journal_size_limit` mid-unit | the truncation is rounded up to a whole 512-byte unit (every file but the rollback journal); checkpoint, reopen and WAL recovery keep the commit | `TestWALJournalSizeLimit`, `TestWALJournalSizeLimitRecovery` |
| A cut unit on disk (torn write, outside truncation) | main database: `SQLITE_IOERR_DATA`, never ciphertext as data; WAL and temp files: reads as zeros, so the torn frame is dropped and the database opens | `TestCutUnitMainDBIsAnError`, `TestCutWALUnitReadsAsTorn` |
| Rollback journal or super-journal whose length is not a whole unit (the super-journal name SQLite writes at a journal's end; `journal_size_limit` with `PERSIST`, above and below one unit) | the exact length is carried in the size on disk (`crypto.ExactLengthOnDisk`): every unit whole, plus padding as long as the last unit's content; a crash at any operation (a process crash keeping every write; a power loss keeping only what was synced; a torn power loss with garbage in every byte written since the last sync) recovers, with no error, to the transaction whose commit point it came after, with Adiantum and AES-XTS; one journal ends exactly on a unit boundary, dropping the padding unit | `vfs/crypto/crash_test.go::TestCrashAtEveryPoint`, `TestSuperJournalCrashNotSilent` |
| Powersafe overwrite | `SQLITE_IOCAP_POWERSAFE_OVERWRITE` is cleared (a unit rewrite touches bytes SQLite did not write) and the sector size is at least one unit, so SQLite pads synced WAL commits | `TestPowersafeOverwriteCleared` |
| Safe append reported by the wrapped VFS | `SQLITE_IOCAP_SAFE_APPEND` is cleared, so SQLite starts a new journal header after each sync instead of appending into the unit that holds synced records; a cache-spilling transaction over such a VFS survives a torn power loss at any point | `TestCrashAtEveryPoint/*/spill-safe-append` |
| Main database `page_size` smaller than `Options.PageSize`, then VACUUM | the truncation keeps the last unit whole; data and `integrity_check` survive a reopen | `TestSmallerPageSizeSurvivesTruncation` |
| Main database `page_size` smaller than `Options.PageSize`, crash in a rollback journal mode | the main database reports its unit as the sector size, so SQLite journals every page of a unit it writes; a crash at any operation recovers with `integrity_check` ok; in WAL mode every page of the unit goes to the WAL too (not crash-tested: the harness covers rollback journal modes) | `TestCrashAtEveryPoint/*/small-page` |
| `crypto.Open` with a non-default `Options.PageSize` and WAL | sets `page_size` before `journal_mode`, so a new database gets the cipher's page size; a cfg `page_size` that contradicts `Options.PageSize`, read as SQLite reads it (quoted, hexadecimal), or that is not a number, is refused; a bare `page_size` read does not stop Open setting it | `TestOpenSetsPageSize`, `vfs/crypto/open_test.go::TestOpen_PageSizeRoundTrip` |
| Temp database whose page size differs from the main database's, truncated by its auto_vacuum | temp and transient databases use the 512-byte unit, which any page size divides into | `TestTempDBUnderLargePageSize` |
| crypto over a VFS without shared memory (memdb, a `vfs.Register` VFS that is not a `ShmFile`) | `journal_mode=WAL` keeps the rollback journal instead of crashing in the missing `xShmMap` | `TestNoShmOverVFSWithoutShm`, `TestNoShmOverMemdb` |
| Checksummed and encrypted stack | cksm wraps crypto: a flipped byte is `SQLITE_IOERR_DATA`; crypto over cksm never checksums | `vfs/crypto/chaining_test.go::TestChain_CksmOverCrypto`, `TestChain_CryptoOverCksmDoesNotChecksum` |

### Chaining

`vfs/crypto` and `vfs/cksm` both accept an `Options.WrapVFS string` field that names another registered VFS to layer on top of (rather than the system default). For checksummed-then-encrypted storage, cksm goes on the outside and crypto on the inside:

```go
cryptoName, cryptoFS, _ := crypto.New(crypto.Options{Key: key})
defer cryptoFS.Close()

cksmName, cksmFS, _ := cksm.New(cksm.Options{
    WrapVFS: cryptoName,                          // layer crypto beneath cksm
})
defer cksmFS.Close()

sql.Open("sqlite", "file:db.db?vfs="+cksmName)
```

On write, cksm stamps the checksum trailer into the plaintext page and forwards it to crypto, which encrypts the whole page, trailer included. On read, crypto decrypts and cksm verifies. The reverse stack (`crypto.Options{WrapVFS: cksmName}`) never checksums: cksm turns itself on only when page 1 carries the SQLite header with `reserved_bytes` = 8, and under crypto it sees only ciphertext. Per-file state in each layer lives at the wrapped VFS's `szOsFile` offset, so the layers don't collide.

cksm offers WAL only when the VFS it wraps does: each file gets a methods table with the `xShm*` slots only if the wrapped file's table has them (`iVersion >= 2` and `xShmMap` set). Over memdb or mvcc, `PRAGMA journal_mode=WAL` leaves the journal mode as it was (outside `locking_mode=EXCLUSIVE`, where SQLite keeps the WAL index in heap memory) instead of crashing on the wrapped file's missing `xShmMap` (`vfs/cksm/shm_test.go::TestCksm_WrappedVFSWithoutShm`).

`vfs/cksm` is a page-level checksum VFS — every main-DB page write computes a 32-bit Fletcher-style rolling sum over the page body and stamps the 8-byte trailer; every read verifies it. Activates only when the database's `reserved_bytes` byte (offset 20 of the SQLite header) reads 8, which `(*sqlite.Conn).EnableChecksums(schema)` sets via `SQLITE_FCNTL_RESERVE_BYTES` and then `VACUUM`s the database to rewrite every existing page with the trailer in place.

## Skipped / out of scope

| feature | Reason |
|---|---|
| ncruces `vfs/` core framework (api.go, file.go, lock_*.go, os_*.go, shm_*.go) | Specific to ncruces' Wazero-WASM runtime. Our platform VFS is the transpiled SQLite default VFS, and custom VFSes go through the `vfs.Register` dispatcher — different runtime, same end behavior. |

## User-implementable VFS interface

`vfs.Register(name, impl)` drives any implementation of the public `vfs.VFS` (Open/Delete/Access/FullPathname) and `vfs.File` (ReadAt/WriteAt/Truncate/Sync/Size/Lock/Unlock/CheckReservedLock/SectorSize/DeviceCharacteristics/Close) interfaces through one shared set of generic trampolines — the same `internal/cabi` registry + function-pointer machinery the bespoke sub-packages use, lifted to dispatch into a Go interface. Embed `vfs.NoLock` for accept-everything advisory locking (the single-process case); return a `*vfs.VFSError` to surface a specific SQLITE_* result code; implement the optional `vfs.FileControl` capability interface to handle file-control opcodes. The dispatcher copies every buffer at the C boundary, delegates clock/sleep/randomness to the platform VFS, and refuses `Unregister` while the VFS is in use (see Close safety below).

`vfs.Wrap(base, recorder)` decorates any `vfs.VFS` implementation (not memdb, mvcc, cksm or crypto, which register with SQLite directly) so each Open/Read/Write/Sync reports latency + byte count + error to a `vfs.Recorder`; `vfs.NewSlogRecorder` is the built-in log/slog Recorder (Debug per op, Warn on a genuine fault, with the expected `io.EOF` short-read carved out). A nil Recorder returns the base unchanged. The wrapper forwards the optional `vfs.FileControl` and `vfs.ShmFile` capabilities so wrapping never silently drops them. Test pin: `vfs/wrap_test.go`.

WAL is supported through the optional `vfs.ShmFile` capability: a File that also implements `ShmGroup() string` advertises the `xShm*` methods, so SQLite offers it WAL mode. The dispatcher owns the shared-memory regions (stable C allocations the WAL index lives in) and the 8-slot WAL lock table — user code only declares which open files share a WAL index (same `ShmGroup` key → shared shm). Keys are process-wide, across every registered VFS, so a key names the storage, not just the file name. Coordination is in-process: it backs multiple `database/sql` connections to one Go-managed database within a process, not cross-process WAL over a real filesystem (the platform VFS remains the tool for that). A File that does not implement `ShmFile` stays on the `iVersion 1` methods table and runs in rollback-journal mode. Test pin: `vfs/shm_test.go` (WAL round-trip, shared-reader visibility, and a 1-writer/4-reader concurrent stress under `-race`).

The reference `refMemVFS` in `vfs/interface_test.go` is a complete writable in-memory VFS on this interface and doubles as a copy-paste template; `examples/features/vfs/custom/` is the runnable version (with `vfs.Wrap` instrumentation).

This is the from-scratch path; the wrap-and-forward sub-packages below (crypto/cksm) layer over an existing VFS instead and keep their bespoke trampolines.

## Dispatcher

| Case | Behavior | Test |
|---|---|---|
| Two VFS instances with storage of their own, a file of the same name on each, both in WAL | distinct `ShmGroup` keys (the reference `walVFS` keys by its storage, not the name) give each its own WAL index; interleaved writes on both stay intact | `vfs/dispatcher_fixes_test.go::TestShmGroupKeysAcrossVFSInstances` |
| One storage reached through two registrations (a VFS and its `vfs.Wrap`) | one key, one WAL index: each sees the other's commits | `TestWrapKeepsShm` |
| `vfs.Wrap` over a VFS whose File is a `ShmFile` | the wrapped File is a `ShmFile` too, with the base's key; `journal_mode=WAL` is "wal" | `TestWrapKeepsShm` |
| `VFS.Open` returns a File along with an error | the dispatcher closes the File and reports the error | `TestOpenErrorClosesFile` |
| A file detaches from its shm group (xShmUnmap, or xClose as a safety net) while holding WAL lock slots | its slots are released; an unlock of a slot the file does not hold changes nothing; a file's repeated shared lock counts once | `vfs/shm_lock_internal_test.go::TestShmLockOwnership` |

## Read errors

Only the end of a file lets SQLite see zeros past the last byte (`SQLITE_IOERR_SHORT_READ`): `io.EOF`, a `VFSError` with that code, or a short count with no error. Every other `ReadAt` error reaches SQLite as an error.

| Case | Behavior | Test |
|---|---|---|
| Read fails mid-file: a plain error, one with some bytes delivered, a wrapped `io.EOF`, `io.ErrUnexpectedEOF`, a `VFSError` with or without a code | the statement (or the open, for the first page) fails with `SQLITE_IOERR_READ` or the `VFSError`'s code | `TestUserVFS_ReadFailure` |
| End of file reported as `io.EOF`, as `io.EOF` with a full read, as `VFSError{SQLITE_IOERR_SHORT_READ}`, or as a short count alone | zero-filled; create, rollback and reopen work | `TestUserVFS_EndOfFile` |
| Hot rollback journal that can't be read | recovery fails with `SQLITE_IOERR_READ` and the journal is kept, then rolled back once readable | `TestUserVFS_JournalReadFailure` |
| WAL that can't be read during recovery | the query fails with `SQLITE_IOERR_READ`; the committed data is there once it can | `TestUserVFS_WALReadFailure` |
| `vfs.New` over an empty file, whose `fs.FS` answers a read past the end with `fs.ErrInvalid` | opens as an empty database | `TestVFS_NewEmptyFile` |
| `vfs.New` over files with only `Read` and `Seek` | a file that ends early is not a failed read; one that breaks off early is | `TestVFS_NewSeekOnlyFiles` |
| `vfs.New` over an `archive/zip` file system, stored or deflated (files with only `Read`) | the file is read into memory in full on its first read, and the database opens | `vfs/dispatcher_fixes_test.go::TestVFS_NewFromZip` |
| `vfs.New` over a file with only `Read` whose buffering read fails | every later read fails too, rather than buffering the rest of the file as if it began at offset 0 | `vfs/rofile_internal_test.go::TestROFileSequentialReadFailureSticks` |

## In-memory VFSes

`vfs/memdb` and `vfs/mvcc` share the naming rule: a `/name` database is shared by every connection of one FS and lives until `FS.Close`; any other name is private to its connection.

| Case | Behavior | Test |
|---|---|---|
| memdb: several connections of a pool write one shared database at once | they take turns on SQLite's file lock (BUSY, retried under `busy_timeout`); every acknowledged insert is there and `integrity_check` is ok | `vfs/memdb/lock_test.go::TestMemdb_ConcurrentWritersSerialize` |
| memdb / mvcc: the last connection to a shared database closes, then a new one opens it | the data is still there until `FS.Close` | `TestMemdb_SharedDBOutlivesItsConnections`, `TestMVCC_SharedDBOutlivesItsConnections` |
| mvcc: commit under `synchronous=OFF`, `NORMAL` or `FULL` | published to the shared store at the commit (`SQLITE_FCNTL_COMMIT_PHASETWO`), not at xSync; another pool sees it | `vfs/mvcc/commit_test.go::TestMVCC_CommitWithoutSync` |
| mvcc: commit under `locking_mode=EXCLUSIVE`, which never drops the lock | published at once; a reader sees it | `TestMVCC_CommitInExclusiveLockingMode` |
| mvcc: rollback of a transaction that spilled pages, with a MEMORY or OFF journal | nothing published: the database is as it was, and a reader whose snapshot predates the rollback can still write | `TestMVCC_RollbackPublishesNothing` |

## Close safety

Every VFS here — `vfs.Register`/`Unregister`, `vfs.New`/`NewReader`, cksm, crypto, memdb, mvcc, vault — refuses to close with an error wrapping `vfs.ErrInUse` while it is visibly in use, and a closed VFS's C struct, name and method table are never freed, so a user the check cannot see gets an error instead of reading freed memory. Mechanism: [`internal/cabi/vfsuse.go`](../../internal/cabi/vfsuse.go) (per-name user count, `UnregisterIfUnused`, `AcquireRegisteredVFS`, `OpenGuard`); the driver counts each connection under the VFS it actually opened on.

| Case | Behavior | Test |
|---|---|---|
| Database with files open | refused; VFS stays usable | `vfs/close_in_use_test.go`, `vfs/{cksm,crypto,memdb,mvcc,vault}/close_test.go` |
| Connection with no file (`:memory:`) | refused | `vfs/close_users_test.go::TestCloseRefusedWithFilelessConn` |
| Another VFS wraps it (cksm/crypto `WrapVFS`, incl. over `vfs.New`) | refused until the upper one closes | `TestStackedLowerCloseRefused` (root + `vfs/crypto/close_users_test.go`), `TestStackOverVFSNewRefused` |
| Default VFS (`WithMakeDefault`), conns and wrappers that don't name it | refused | `TestDefaultVFSCounted` (root + `vfs/crypto/close_users_test.go`) |
| Default VFS closing while connections open on it unnamed | each open is counted before the close (refusing it) or fails; no user left on the closed VFS | `TestDefaultVFSCloseRacingOpens`, `TestClosedVFSNotCounted` |
| `Register` of a name SQLite already has (`unix`, another package's VFS) | refused | `TestRegisterRejectsSQLiteName` |
| VFS name that URI decoding treats differently (`+`) | counted under the name SQLite opened | `TestCountedUnderActualVFSName` |
| `xOpen` in progress (e.g. an ATTACH from another connection) | Close waits, then refuses | `TestCloseWaitsForOpenInProgress`, `TestVFSNewCloseWaitsForOpenInProgress` |
| `Open` calling back into the package while `Unregister` waits | no deadlock | `TestUnregisterDoesNotBlockPackage` |
| Unseen user (temp database ATTACHed through it, not yet spilled) | Close succeeds; the later spill fails with an error, no freed memory read | `TestClosedVFSUnseenUserFailsCleanly` (root + `vfs/crypto/close_users_test.go`) |
| `sqlite.DB.Close` with a connection still checked out | returns `ErrInUse`, keeps the VFS; a second Close releases it | `TestDBCloseRetriesVFS`, `TestCloseRetriesVFSThroughCopy` (root) |
| `sqlite.DB.Close` called concurrently, or through copies of the struct | copies share the lock and the VFS closer: the VFS closes once, and every Close returns only once it has | `TestCloseConcurrent`, `TestCloseCopy` (root) |
| `sqlite.DB` used after `Close` | `database/sql`'s closed error, from promoted methods and `PinConn` alike | `TestUseAfterCloseReturnsError` (root) |
| Concurrent / repeated Close | a VFS package's `Close` is idempotent (`Unregister` of a gone name reports it is not registered) | `vfs/vault/close_test.go::TestCloseConcurrent`, `internal/cabi/vfsuse_test.go::TestOpenGuard`, `TestVFSNewCloseWaitsForOpenInProgress` |

Not supported: one package wrapping itself (cksm over cksm) — both layers share the package's per-file map.

## Adding a new VFS wrapper

1. Pick an upstream pattern from the [ncruces/go-sqlite3 vfs/ tree](https://github.com/ncruces/go-sqlite3/tree/main/vfs) or the SQLite extensions registry.
2. Mirror the `vfs/crypto` layout: `cksm.go`-style `New`/`Close`/`FS`, `vfs.go`-style `perFileState` + `xOpen` trampoline, `iomethods.go`-style 12 io-method trampolines plus `callXFoo` wrappers, optional `derive_*.go` or `cipher.go` for any helpers.
3. Use `internal/cabi.FuncPointer` for Go→C function-pointer slots and `internal/cabi.AsFunc[F]` for C→Go reads back from stored uintptrs, or the typed `cabi.CallX*` family for io-method slot dispatch. (All three are the same pattern as `vfs/crypto`.)
4. Add a row to the table above; flip to ✓ landed once tests + lint pass.
5. Add/update the matching [`skills/`](../../skills/) entry and the relevant [`docs/`](../../docs/) page so consumer agents and humans find it.
6. Optional: drop a runnable example under `examples/vfs-<name>/`.

Last reviewed against ncruces/go-sqlite3 main on 2026-06-13.
