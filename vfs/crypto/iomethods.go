package crypto

import (
	"sync"
	"time"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
)

// scratchPool reuses encrypt/decrypt scratch buffers across calls.
// xRead and xWrite allocate pageSize-multiples per invocation; on a
// hot SELECT path that's a measurable GC source. We pool by capacity
// rather than by exact size — most reads are a single page, so the
// pool effectively caches one pageSize-sized buffer per goroutine.
//
// The pool stores *[]byte to keep the type alloc-free; clearing the
// length before put lets the next caller resize without resetting
// elements (encryption overwrites anyway).
var scratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

func getScratch(n int64) *[]byte {
	bp := scratchPool.Get().(*[]byte)
	if int64(cap(*bp)) < n {
		// Pool's buffer was too small. Return it to the pool so the
		// next caller can reuse it instead of dropping it on the
		// floor — otherwise repeated grow-paths drain the pool.
		scratchPool.Put(bp)
		buf := make([]byte, n)
		return &buf
	}
	*bp = (*bp)[:n]
	return bp
}

func putScratch(bp *[]byte) {
	*bp = (*bp)[:0]
	scratchPool.Put(bp)
}

// iomethods.go — the wrapping io-method trampolines.
//
// Encryption-flavored methods (xRead, xWrite, xTruncate) encrypt every
// file this VFS opened; see fileKindFor. All other methods forward
// unchanged — locking, sync, file control, sector size are orthogonal
// to crypto.

// defaultMethodsFor returns the wrapped VFS's io-methods for pFile,
// saved in its perFileState slot at fs.wrappedSzOsFile.
func defaultMethodsFor(pFile uintptr) *sqlite3.Tsqlite3_io_methods {
	fs := fsForFile(pFile)
	if fs == nil {
		return nil
	}
	return (*sqlite3.Tsqlite3_io_methods)(unsafe.Pointer(fs.perFileStateOf(pFile).defaultMethods))
}

func xCloseTrampoline(tls *libc.TLS, pFile uintptr) int32 {
	methods := defaultMethodsFor(pFile)
	unregisterFile(pFile)
	return cabi.CallXClose(tls, methods.FxClose, pFile)
}

// xReadTrampoline reads `amt` bytes at `off` into `buf`. For
// encrypted files we round the request out to the enclosing page
// span, fetch and decrypt those pages, then copy the requested slice
// to the caller.
func xReadTrampoline(tls *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64) int32 {
	fs := fsForFile(pFile)
	if fs == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	var start time.Time
	if fs.recorder != nil {
		start = time.Now()
	}
	rc := readEncrypted(tls, pFile, buf, amt, off, fs)
	if fs.recorder != nil {
		fs.recorder.OnRead(fs.perFileStateOf(pFile).fileKind, int64(off), int64(amt), time.Since(start), rc)
	}
	return rc
}

// xWriteTrampoline writes `amt` bytes from `buf` at `off`. For
// encrypted files we encrypt each affected page (read-modify-write
// for partial pages) and forward the page-aligned encrypted block.
func xWriteTrampoline(tls *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64) int32 {
	fs := fsForFile(pFile)
	if fs == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	var start time.Time
	if fs.recorder != nil {
		start = time.Now()
	}
	rc := writeEncrypted(tls, pFile, buf, amt, off, fs)
	if fs.recorder != nil {
		fs.recorder.OnWrite(fs.perFileStateOf(pFile).fileKind, int64(off), int64(amt), time.Since(start), rc)
	}
	return rc
}

// xTruncateTrampoline keeps files a whole number of cipher units,
// rounding the size SQLite asks for up to the next unit boundary: a unit
// cut short can no longer be decrypted, so the bytes of it that remain
// would be lost.
//
// SQLite truncates the WAL and the temporary files to sizes of its own
// choosing (journal_size_limit, for one, makes the WAL end wherever the
// limit or the last frame does), and reads them by their own headers,
// frame counts and checksums, so it ignores the bytes past the size it
// asked for. It truncates a database to a whole number of pages, which
// is a whole number of units unless the main database's page_size is
// smaller than [Options.PageSize]; then the last unit keeps a few stale
// pages past the database's end, which SQLite does not read: it takes
// the page count from the header.
//
// The rollback journal is the exception, truncated exactly as asked.
// SQLite looks for a journal's super-journal name a fixed distance
// before the end of the file, and truncates the journal to end right
// after the name when it writes one, so a rounded size would hide the
// name, and crash recovery would roll back a transaction across
// attached databases that had committed. Cut short, the journal's last
// unit cannot be decrypted; see readSpan for how reads treat it.
func xTruncateTrampoline(tls *libc.TLS, pFile uintptr, size sqlite3.Tsqlite3_int64) int32 {
	fs := fsForFile(pFile)
	if fs == nil {
		return sqlite3.SQLITE_INTERNAL
	}
	pst := fs.perFileStateOf(pFile)
	if unit := sqlite3.Tsqlite3_int64(pst.unit); size%unit != 0 && pst.fileKind != FileKindMainJournal {
		size += unit - size%unit
	}
	return cabi.CallXTruncate(tls, defaultMethodsFor(pFile).FxTruncate, pFile, size)
}

func xSyncTrampoline(tls *libc.TLS, pFile uintptr, flags int32) int32 {
	fs := fsForFile(pFile)
	if fs == nil || fs.recorder == nil {
		return cabi.CallXSync(tls, defaultMethodsFor(pFile).FxSync, pFile, flags)
	}
	start := time.Now()
	rc := cabi.CallXSync(tls, defaultMethodsFor(pFile).FxSync, pFile, flags)
	fs.recorder.OnSync(fs.perFileStateOf(pFile).fileKind, time.Since(start), rc)
	return rc
}

func xFileSizeTrampoline(tls *libc.TLS, pFile, pSize uintptr) int32 {
	return cabi.CallXFileSize(tls, defaultMethodsFor(pFile).FxFileSize, pFile, pSize)
}

func xLockTrampoline(tls *libc.TLS, pFile uintptr, level int32) int32 {
	return cabi.CallXLock(tls, defaultMethodsFor(pFile).FxLock, pFile, level)
}

func xUnlockTrampoline(tls *libc.TLS, pFile uintptr, level int32) int32 {
	return cabi.CallXLock(tls, defaultMethodsFor(pFile).FxUnlock, pFile, level)
}

func xCheckReservedLockTrampoline(tls *libc.TLS, pFile, pResOut uintptr) int32 {
	return cabi.CallXCheckReservedLock(tls, defaultMethodsFor(pFile).FxCheckReservedLock, pFile, pResOut)
}

func xFileControlTrampoline(tls *libc.TLS, pFile uintptr, op int32, pArg uintptr) int32 {
	return cabi.CallXFileControl(tls, defaultMethodsFor(pFile).FxFileControl, pFile, op, pArg)
}

// xSectorSizeTrampoline reports at least auxCryptUnit. SQLite starts a
// journal header after a sync, and pads a synced WAL commit, at sector
// boundaries; a sector that is a whole number of cipher units keeps
// what it writes next out of the units that hold what it has synced.
func xSectorSizeTrampoline(tls *libc.TLS, pFile uintptr) int32 {
	return max(cabi.CallXSectorSize(tls, defaultMethodsFor(pFile).FxSectorSize, pFile), auxCryptUnit)
}

// xDeviceCharacteristicsTrampoline clears SQLITE_IOCAP_POWERSAFE_OVERWRITE
// and passes every other flag through. A write that starts or ends inside
// a cipher unit rewrites the whole unit, bytes SQLite did not ask to
// write included, so a crash can damage them: the promise powersafe
// overwrite makes does not hold. Without it SQLite pads each synced WAL
// commit to a sector boundary, so the next frame never shares a unit
// with a synced one.
func xDeviceCharacteristicsTrampoline(tls *libc.TLS, pFile uintptr) int32 {
	return cabi.CallXSectorSize(tls, defaultMethodsFor(pFile).FxDeviceCharacteristics, pFile) &^ sqlite3.SQLITE_IOCAP_POWERSAFE_OVERWRITE
}

// xShm* trampolines forward 1:1 to the wrapped VFS. The WAL
// shared-memory region (`-shm` file) is the WAL index — process-
// internal coordination state, not row data — and stays plaintext
// on disk. They are in the version-2 table only, which a file gets
// when the wrapped VFS's table has them too (see initIoMethods): that
// table is what unlocks PRAGMA journal_mode = WAL.

func xShmMapTrampoline(tls *libc.TLS, pFile uintptr, iPage, pgsz, bExtend int32, pp uintptr) int32 {
	return cabi.AsFunc[func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32](
		defaultMethodsFor(pFile).FxShmMap)(tls, pFile, iPage, pgsz, bExtend, pp)
}

func xShmLockTrampoline(tls *libc.TLS, pFile uintptr, offset, n, flags int32) int32 {
	return cabi.AsFunc[func(*libc.TLS, uintptr, int32, int32, int32) int32](
		defaultMethodsFor(pFile).FxShmLock)(tls, pFile, offset, n, flags)
}

func xShmBarrierTrampoline(tls *libc.TLS, pFile uintptr) {
	cabi.AsFunc[func(*libc.TLS, uintptr)](
		defaultMethodsFor(pFile).FxShmBarrier)(tls, pFile)
}

func xShmUnmapTrampoline(tls *libc.TLS, pFile uintptr, deleteFlag int32) int32 {
	return cabi.AsFunc[func(*libc.TLS, uintptr, int32) int32](
		defaultMethodsFor(pFile).FxShmUnmap)(tls, pFile, deleteFlag)
}

// --- Unit-level encryption helpers ---

// readSpan reads the unit-aligned span starting at offset start into
// span and decrypts it in place. It returns the file's size when the
// read came up short (the span's end otherwise), with SQLITE_OK or
// SQLITE_IOERR_SHORT_READ, or another error code. rmw says the caller
// is a write that will overwrite what it reads.
//
// Past the end of the file, span is zeros, as SQLite expects of a short
// read. A unit the end of the file cuts short cannot be decrypted, and
// its bytes are never handed on as data:
//   - In the main database (which this VFS keeps a whole number of
//     units long) it is damage, and fails the read with
//     SQLITE_IOERR_DATA.
//   - In the rollback journal, which SQLite truncates to sizes of its
//     own (see xTruncateTrampoline), a read of it fails the same way,
//     so that crash recovery stops rather than miss a super-journal
//     name; a write that overwrites it reads it as zeros.
//   - In the other files it can only be a write torn by a crash, and it
//     reads as zeros, which SQLite's frame and record checksums reject
//     like any torn tail, so the database still opens.
//
// A cut unit that is all zeros is a hole, and reads as zeros in every
// file.
func readSpan(tls *libc.TLS, pFile uintptr, fs *FS, pst *perFileState, span []byte, start int64, rmw bool) (eof int64, rc int32) {
	methods := defaultMethodsFor(pFile)
	unit := int64(pst.unit)
	end := start + int64(len(span))
	rc = cabi.CallXRead(tls, methods.FxRead, pFile, uintptr(unsafe.Pointer(&span[0])), int32(len(span)), sqlite3.Tsqlite3_int64(start))
	switch rc {
	case sqlite3.SQLITE_OK:
		decryptSpan(fs.cipher, span, start, unit, pst.fileKind)
		return end, sqlite3.SQLITE_OK
	case sqlite3.SQLITE_IOERR_SHORT_READ:
	default:
		return 0, rc
	}

	// The size goes through C-visible memory, not a Go variable, whose
	// stack could move while the wrapped VFS writes to it.
	pSize := tls.Alloc(8)
	defer tls.Free(8)
	if rc := cabi.CallXFileSize(tls, methods.FxFileSize, pFile, pSize); rc != sqlite3.SQLITE_OK {
		return 0, rc
	}
	eof = min(max(*(*int64)(unsafe.Pointer(pSize)), start), end)
	whole := (eof - start) / unit * unit
	decryptSpan(fs.cipher, span[:whole], start, unit, pst.fileKind)
	if cut := span[whole:min(whole+unit, int64(len(span)))]; start+whole < eof && !allZero(cut) {
		if pst.fileKind == FileKindMainDB || pst.fileKind == FileKindMainJournal && !rmw {
			return 0, sqlite3.SQLITE_IOERR_DATA
		}
	}
	clear(span[whole:])
	return eof, sqlite3.SQLITE_IOERR_SHORT_READ
}

// readEncrypted reads amt decrypted bytes at off into buf: it reads and
// decrypts the units the request touches (readSpan), then copies the
// requested slice out. A request past the end of the file returns
// SQLITE_IOERR_SHORT_READ with the rest zero-filled, the default VFS
// contract SQLite relies on to tell, say, that a database is fresh.
func readEncrypted(tls *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64, fs *FS) int32 {
	pst := fs.perFileStateOf(pFile)
	unit := int64(pst.unit)
	start := int64(off) / unit * unit
	end := (int64(off) + int64(amt) + unit - 1) / unit * unit

	bp := getScratch(end - start)
	defer putScratch(bp)
	scratch := *bp
	eof, rc := readSpan(tls, pFile, fs, pst, scratch, start, false)
	if rc != sqlite3.SQLITE_OK && rc != sqlite3.SQLITE_IOERR_SHORT_READ {
		return rc
	}
	at := int64(off) - start
	copy((*libc.RawMem)(unsafe.Pointer(buf))[:amt:amt], scratch[at:at+int64(amt)])
	if int64(off)+int64(amt) > eof {
		return sqlite3.SQLITE_IOERR_SHORT_READ
	}
	return sqlite3.SQLITE_OK
}

// writeEncrypted writes amt bytes from buf at off: it encrypts each
// unit the write touches and forwards the unit-aligned span. A write
// that covers whole units overwrites them; one that starts or ends
// inside a unit first reads and decrypts the units it touches
// (readSpan), splices the new bytes in, and re-encrypts them.
//
// SQLite's main-DB writes are whole pages, which are whole units when
// the page size matches, so the fast path is the common case there; the
// journals and the WAL, whose records and frames do not line up with
// units, take the read-modify-write path at their edges.
func writeEncrypted(tls *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64, fs *FS) int32 {
	pst := fs.perFileStateOf(pFile)
	unit := int64(pst.unit)
	start := int64(off) / unit * unit
	end := (int64(off) + int64(amt) + unit - 1) / unit * unit

	bp := getScratch(end - start)
	defer putScratch(bp)
	scratch := *bp
	src := (*libc.RawMem)(unsafe.Pointer(buf))[:amt:amt]
	if int64(off) != start || int64(amt) != end-start {
		// A short read leaves the units past the end of the file zeroed,
		// which is right for a first write to them.
		if _, rc := readSpan(tls, pFile, fs, pst, scratch, start, true); rc != sqlite3.SQLITE_OK && rc != sqlite3.SQLITE_IOERR_SHORT_READ {
			return rc
		}
	}
	copy(scratch[int64(off)-start:], src)

	encryptSpan(fs.cipher, scratch, start, unit, pst.fileKind)
	return cabi.CallXWrite(tls, defaultMethodsFor(pFile).FxWrite, pFile, uintptr(unsafe.Pointer(&scratch[0])), int32(end-start), sqlite3.Tsqlite3_int64(start))
}

// auxCryptUnit is the cipher alignment unit for every file but the main
// database: the rollback, super-, temp and sub-journals, the WAL, and the temp and
// transient databases. SQLite writes the journals and the WAL as records and frames
// whose headers (8 bytes for a rollback record, 24 for a WAL frame) never land on a
// page boundary, so aligning the cipher to the page size turned every such write
// into a full-page read-modify-write — measured ~3–7× slower than plaintext on a
// large sequential write. A small 512-byte unit (Adiantum's design sector size, and
// SQLite's smallest page size) bounds each RMW to a sector and leaves the bulk on
// whole-unit boundaries. The temp and transient databases get it too: their page
// size is SQLite's default unless the connection set page_size itself, not
// necessarily the main database's, and any page size is a whole number of 512-byte
// units. Only the main database keeps the page-size unit: its writes are whole
// pages, and its page-by-page, tweaked-by-page-number format is on-disk stable. The
// other files are recreated each session (and crash-recovered by the same build), so
// the unit is a code constant, never stored — no format compatibility concern.
//
// Intentionally mirrored by vfs/vault's auxCryptUnit (vfs.go): the two VFSes are
// independent (vault never reads a file crypto wrote, so the value need not match for
// correctness), but they implement the same small-unit + sparse-hole-skip scheme, so
// keep the unit and the skip semantics in lockstep when changing one.
const auxCryptUnit = 512

// cryptUnitFor returns the cipher alignment unit for a file kind: the page size for
// the main database (page-aligned writes, stable format), the small auxCryptUnit for
// everything else.
func cryptUnitFor(kind byte, pageSize int32) int64 {
	if kind == FileKindMainDB {
		return int64(pageSize)
	}
	return auxCryptUnit
}

func encryptSpan(c PageCipher, span []byte, baseOffset int64, unit int64, kind byte) {
	for i := int64(0); i < int64(len(span)); i += unit {
		unitNum := uint64((baseOffset + i) / unit)
		c.Encrypt(span[i:i+unit], unitNum, kind)
	}
}

// decryptSpan decrypts each whole unit of span. It skips a unit whose on-disk bytes
// are all zero: that is a sparse hole (a never-written region below EOF — possible
// between misaligned aux writes, or an unwritten interior page), which must read back
// as zeros; decrypting it would yield garbage. Real ciphertext is pseudo-random, so
// an all-zero unit is never genuine encrypted data (a coincidental all-zero block is
// ~2^-4096), which is also why this is safe for the unchanged main-DB format.
func decryptSpan(c PageCipher, span []byte, baseOffset int64, unit int64, kind byte) {
	for i := int64(0); i < int64(len(span)); i += unit {
		u := span[i : i+unit]
		if allZero(u) {
			continue // sparse hole: leave it zero rather than decrypt to garbage
		}
		unitNum := uint64((baseOffset + i) / unit)
		c.Decrypt(u, unitNum, kind)
	}
}

// allZero reports whether b is entirely zero, early-exiting on the first non-zero
// byte (so a real ciphertext unit costs ~one byte to reject).
func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

// All consumer-side function-pointer casts go through cabi.CallX*; see
// internal/cabi/callx.go. The trampolines above forward through them
// rather than per-package specializations.
