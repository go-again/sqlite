package cksm

import (
	"bytes"
	"errors"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
)

// perFileState lives at the tail of each Tsqlite3_file allocation
// SQLite hands to our xOpen. The wrapped VFS writes its own state into
// [0..wrappedSzOsFile-1]; we tack our state on after it, at the offset
// stored on the owning *FS.
type perFileState struct {
	defaultMethods uintptr // pMethods value the wrapped VFS installed
	fsToken        uintptr // registry handle; 0 = forward verbatim
	pageSize       int32
	// enabled is 1 once the file's SQLite header has been inspected
	// and reserved_bytes==8 confirmed; 0 means pass-through.
	// atomic.Int32 because xRead and xWrite can race across different
	// pFiles for the same FS.
	enabled atomic.Int32
	isMain  int32   // 1 for main DB, 0 for everything else
	_       [4]byte // pad to 8-byte alignment
}

// initIoMethods fills the FS's two owned io-methods tables: one with the
// shared-memory slots, for a file whose wrapped methods have them, and one
// without, for a file whose wrapped methods don't. SQLite offers WAL only to a
// file whose table has xShmMap, so a file over a VFS without shared memory
// must not get the first table: its xShm* trampolines would call the
// wrapped file's missing methods. The tables are allocated via libc so
// checkptr (-race) doesn't track their arithmetic — modernc's transpiled lib
// does pointer-arithmetic against the methods struct internally, and Go-heap
// allocations would trip the analyzer. Returns an error on OOM so callers can
// fail gracefully instead of crashing the host process.
func (fs *FS) initIoMethods() error {
	size := libc.Tsize_t(unsafe.Sizeof(sqlite3.Tsqlite3_io_methods{}))
	p := libc.Xmalloc(fs.tls, size)
	if p == 0 {
		return errors.New("cksm: alloc io-methods: out of memory")
	}
	q := libc.Xmalloc(fs.tls, size)
	if q == 0 {
		libc.Xfree(fs.tls, p)
		return errors.New("cksm: alloc io-methods: out of memory")
	}
	fs.ourIoMethods = (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(p))
	fs.ourIoMethodsNoShm = (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(q))
	*fs.ourIoMethodsNoShm = sqlite3.Tsqlite3_io_methods{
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
	*fs.ourIoMethods = *fs.ourIoMethodsNoShm
	fs.ourIoMethods.FiVersion = 2
	fs.ourIoMethods.FxShmMap = cabi.FuncPointer(xShmMapTrampoline)
	fs.ourIoMethods.FxShmLock = cabi.FuncPointer(xShmLockTrampoline)
	fs.ourIoMethods.FxShmBarrier = cabi.FuncPointer(xShmBarrierTrampoline)
	fs.ourIoMethods.FxShmUnmap = cabi.FuncPointer(xShmUnmapTrampoline)
	return nil
}

// hasShm reports whether a wrapped file's io-methods table has the
// shared-memory methods, which SQLite requires of a WAL database: iVersion 2
// or later with xShmMap set, the same test SQLite itself applies.
func hasShm(methods uintptr) bool {
	if methods == 0 {
		return false
	}
	m := (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(methods))
	return m.FiVersion >= 2 && m.FxShmMap != 0
}

func (fs *FS) perFileStateOf(pFile uintptr) *perFileState {
	return (*perFileState)(unsafe.Pointer(pFile + uintptr(fs.wrappedSzOsFile)))
}

// fileMap maps every pFile this package's xOpen handled to its
// owning *FS. Trampolines look up by pFile pointer so chained
// inner/outer VFSes (e.g. crypto-on-cksm) don't collide — each
// package's PtrMap is independent.
var fileMap = cabi.NewPtrMap[FS]()

func registerFile(pFile uintptr, fs *FS) { fileMap.Set(pFile, fs) }
func unregisterFile(pFile uintptr)       { fileMap.Delete(pFile) }
func fsForFile(pFile uintptr) *FS        { return fileMap.Get(pFile) }

// xOpenTrampoline forwards to the wrapped VFS, captures its methods,
// and installs our own.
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

	if flags&sqlite3.SQLITE_OPEN_MAIN_DB != 0 {
		pst.fsToken = fs.token
		pst.pageSize = fs.pageSize
		pst.isMain = 1
		// pst.enabled stays 0; the first xRead at offset 0 will
		// inspect the header and set it.
	}

	registerFile(pFile, fs)
	methods := fs.ourIoMethodsNoShm
	if hasShm(pst.defaultMethods) {
		methods = fs.ourIoMethods
	}
	base.FpMethods = uintptr(unsafe.Pointer(methods))
	return sqlite3.SQLITE_OK
}

// initFromHeader inspects the first 100 bytes of a database file —
// the SQLite header — and enables/disables checksumming based on byte
// 20 (reserved_bytes).
func initFromHeader(pst *perFileState, page []byte) {
	if len(page) < 100 {
		return
	}
	if !bytes.HasPrefix(page, []byte("SQLite format 3\x00")) {
		return
	}
	if page[20] == 8 {
		pst.enabled.Store(1)
	} else {
		pst.enabled.Store(0)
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
