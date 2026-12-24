package crypto

import (
	"errors"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
)

// perFileState lives at the tail of each Tsqlite3_file allocation
// SQLite hands to our xOpen. The wrapped VFS writes its own state into
// [0..wrappedSzOsFile-1]; we tack our state on after it, at the offset
// stored on the owning *FS. Total per-file allocation =
// fs.wrappedSzOsFile + sizeof(perFileState).
type perFileState struct {
	// defaultMethods is the saved pMethods value the wrapped VFS's
	// xOpen installed. We overwrite the file's visible pMethods with
	// our own table; this field lets io-method trampolines forward.
	defaultMethods uintptr

	// unit is the file's cipher unit in bytes (see cryptUnitFor), fixed
	// at open so the xRead/xWrite hot paths need no lookup per call.
	unit int32

	// fileKind tags the file as main DB / journal / WAL / temp /
	// sub-journal / … so the cipher can domain-separate the tweak. See
	// cipher.go's FileKind* constants. Every file this VFS opens has a
	// non-zero kind: none is forwarded unencrypted.
	fileKind byte

	_ [3]byte // pad to 8-byte alignment
}

// initIoMethods fills the FS's two io-methods tables. Called once at
// New() time. Returns an error on OOM so callers can fail gracefully
// instead of crashing the host process.
//
// ioMethodsShm is version 2, with the xShm* methods: iVersion>=2 and a
// non-zero xShmMap is what SQLite checks before it will switch to WAL
// journaling, and SQLite checks only the outermost table. So a file
// gets it only when the wrapped VFS's own table has shared memory (see
// xOpenTrampoline); otherwise it gets ioMethods, version 1, and SQLite
// never calls shm methods the layer below does not have: it keeps a
// rollback journal, or under locking_mode=EXCLUSIVE runs WAL with the
// index in heap memory. xShmMap/Lock/Barrier/Unmap forward 1:1 — the WAL
// `-shm` index is memory-mapped shared state, not user-row data, so it
// stays plaintext on disk (see doc.go).
func (fs *FS) initIoMethods() error {
	// Allocate the methods tables via libc so checkptr (-race) doesn't
	// instrument arithmetic against them — modernc's transpiled lib does
	// pointer arithmetic against the table internally.
	size := libc.Tsize_t(unsafe.Sizeof(sqlite3.Tsqlite3_io_methods{}))
	p := libc.Xmalloc(fs.tls, 2*size)
	if p == 0 {
		return errors.New("crypto: alloc io-methods: out of memory")
	}
	fs.ioMethods = (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(p))
	fs.ioMethodsShm = (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(p + uintptr(size)))
	*fs.ioMethods = sqlite3.Tsqlite3_io_methods{
		FiVersion:               1,
		FxClose:                 cabi.FuncPointer(xCloseTrampoline),
		FxRead:                  cabi.FuncPointer(xReadTrampoline),
		FxWrite:                 cabi.FuncPointer(xWriteTrampoline),
		FxTruncate:              cabi.FuncPointer(xTruncateTrampoline),
		FxSync:                  cabi.FuncPointer(xSyncTrampoline),
		FxFileSize:              cabi.FuncPointer(xFileSizeTrampoline),
		FxLock:                  cabi.FuncPointer(xLockTrampoline),
		FxUnlock:                cabi.FuncPointer(xUnlockTrampoline),
		FxCheckReservedLock:     cabi.FuncPointer(xCheckReservedLockTrampoline),
		FxFileControl:           cabi.FuncPointer(xFileControlTrampoline),
		FxSectorSize:            cabi.FuncPointer(xSectorSizeTrampoline),
		FxDeviceCharacteristics: cabi.FuncPointer(xDeviceCharacteristicsTrampoline),
	}
	*fs.ioMethodsShm = *fs.ioMethods
	fs.ioMethodsShm.FiVersion = 2
	fs.ioMethodsShm.FxShmMap = cabi.FuncPointer(xShmMapTrampoline)
	fs.ioMethodsShm.FxShmLock = cabi.FuncPointer(xShmLockTrampoline)
	fs.ioMethodsShm.FxShmBarrier = cabi.FuncPointer(xShmBarrierTrampoline)
	fs.ioMethodsShm.FxShmUnmap = cabi.FuncPointer(xShmUnmapTrampoline)
	return nil
}

// perFileStateOf returns the per-file state slot for pFile, using
// this FS's wrappedSzOsFile as the offset.
func (fs *FS) perFileStateOf(pFile uintptr) *perFileState {
	return (*perFileState)(unsafe.Pointer(pFile + uintptr(fs.wrappedSzOsFile)))
}

// fileMap tracks every pFile this package's xOpen handled, mapping
// it to its owning *FS. Trampolines use this map instead of
// pMethods-reverse-mapping because the latter only identifies the
// OUTERMOST VFS in a chain — an inner VFS called via the outer's
// callXFoo sees the outer's pMethods, not its own. Map keyed by pFile
// pointer is layering-agnostic. Each crypto.New() call maintains its
// own pFile entries; chained inner / outer FSes from other packages
// have their own PtrMaps and don't collide.
var fileMap = cabi.NewPtrMap[FS]()

func registerFile(pFile uintptr, fs *FS) { fileMap.Set(pFile, fs) }
func unregisterFile(pFile uintptr)       { fileMap.Delete(pFile) }
func fsForFile(pFile uintptr) *FS        { return fileMap.Get(pFile) }

// xOpenTrampoline is SQLite's entry point for any file open via our
// registered VFS. Forward to the wrapped VFS, capture its installed
// io-methods, swap the visible methods to our wrapping table (with
// shared memory only if the wrapped table has it), and stash the file
// kind and cipher unit for the io-method trampolines.
func xOpenTrampoline(tls *libc.TLS, pVfs, zName, pFile uintptr, flags int32, pOutFlags uintptr) int32 {
	ourVfs := (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(pVfs))
	fs := lookupFS(ourVfs.FpAppData)
	if fs == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	// Close must not free this VFS between here and registerFile below.
	if !fs.guard.BeginOpen() {
		return sqlite3.SQLITE_CANTOPEN
	}
	defer fs.guard.EndOpen()
	wrappedVfs := (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(fs.wrappedVfsPtr))
	rc := cabi.CallXOpen(tls, wrappedVfs.FxOpen, fs.wrappedVfsPtr, zName, pFile, flags, pOutFlags)
	if rc != sqlite3.SQLITE_OK {
		return rc
	}

	base := (*sqlite3.Tsqlite3_file)(unsafe.Pointer(pFile))
	pst := fs.perFileStateOf(pFile)
	pst.defaultMethods = base.FpMethods
	pst.fileKind = fileKindFor(flags)
	pst.unit = int32(cryptUnitFor(pst.fileKind, fs.pageSize))

	registerFile(pFile, fs)
	if wrapped := (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(base.FpMethods)); wrapped.FiVersion >= 2 && wrapped.FxShmMap != 0 {
		base.FpMethods = uintptr(unsafe.Pointer(fs.ioMethodsShm))
	} else {
		base.FpMethods = uintptr(unsafe.Pointer(fs.ioMethods))
	}
	return sqlite3.SQLITE_OK
}

// fileKindFor maps an xOpen flags bitmap to the cipher's file-kind
// tag. Every file is encrypted: the main DB is the obvious target; the
// journals, super-journal and WAL hold page images (or, for the
// super-journal, the journals' names); the temp and transient databases
// and the temp/sub-journals hold rows that spill out of large queries
// and transactions (a DISTINCT, an IN (subquery), a sort). A file
// opened with none of SQLite's type flags gets FileKindOther, so
// nothing reaches the layer below in plaintext.
//
// A super-journal shares FileKindMainJournal with the rollback journals:
// SQLite opens a rollback journal with SQLITE_OPEN_SUPER_JOURNAL too,
// when crash recovery checks whether a database's journal still names a
// super-journal (pager_delsuper), so the two kinds must decrypt alike.
//
// The -shm companion of a WAL database is not opened here: SQLite
// reaches it through xShmMap (a separate VFS path), never xRead/xWrite.
// The shm region stores the WAL index — file offsets and frame
// pointers, not row data — and SQLite expects to read specific magic
// bytes at known offsets, so it stays plaintext.
func fileKindFor(flags int32) byte {
	switch {
	case flags&sqlite3.SQLITE_OPEN_MAIN_DB != 0:
		return FileKindMainDB
	case flags&(sqlite3.SQLITE_OPEN_MAIN_JOURNAL|sqlite3.SQLITE_OPEN_SUPER_JOURNAL) != 0:
		return FileKindMainJournal
	case flags&sqlite3.SQLITE_OPEN_WAL != 0:
		return FileKindWAL
	case flags&sqlite3.SQLITE_OPEN_TEMP_DB != 0:
		return FileKindTempDB
	case flags&sqlite3.SQLITE_OPEN_TEMP_JOURNAL != 0:
		return FileKindTempJournal
	case flags&sqlite3.SQLITE_OPEN_SUBJOURNAL != 0:
		return FileKindSubJournal
	case flags&sqlite3.SQLITE_OPEN_TRANSIENT_DB != 0:
		return FileKindTransientDB
	default:
		return FileKindOther
	}
}

// wrappedFor returns the wrapped VFS behind pVfs, one of this package's VFS
// structs, or 0 if it has closed.
func wrappedFor(pVfs uintptr) (uintptr, *sqlite3.Tsqlite3_vfs) {
	fs := lookupFS((*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(pVfs)).FpAppData)
	if fs == nil {
		return 0, nil
	}
	return fs.wrappedVfsPtr, (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(fs.wrappedVfsPtr))
}

func xDeleteTrampoline(tls *libc.TLS, pVfs, zName uintptr, syncDir int32) int32 {
	p, w := wrappedFor(pVfs)
	if w == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	return cabi.CallXDelete(tls, w.FxDelete, p, zName, syncDir)
}

func xAccessTrampoline(tls *libc.TLS, pVfs, zName uintptr, flags int32, pResOut uintptr) int32 {
	p, w := wrappedFor(pVfs)
	if w == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	return cabi.CallXAccess(tls, w.FxAccess, p, zName, flags, pResOut)
}

func xFullPathnameTrampoline(tls *libc.TLS, pVfs, zName uintptr, nOut int32, zOut uintptr) int32 {
	p, w := wrappedFor(pVfs)
	if w == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	return cabi.CallXFullPathname(tls, w.FxFullPathname, p, zName, nOut, zOut)
}
