package mvcc

import (
	"maps"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/vfs/internal/memio"
)

// SQLite lock levels (mirror sqlite3.SQLITE_LOCK_*).
const (
	lockNone      int32 = 0
	lockShared    int32 = 1
	lockReserved  int32 = 2
	lockPending   int32 = 3
	lockExclusive int32 = 4
)

// xClose drops the file handle and abandons any uncommitted writes. A
// shared database stays in its FS until FS.Close.
func xCloseTrampoline(_ *libc.TLS, pFile uintptr) int32 {
	pst := perFileStateOf(pFile)
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_OK
	}
	// Drop any lock the handle still holds. SQLite normally walks the
	// lock state machine down to NONE before xClose, but force-cleanup
	// paths (context cancel mid-tx, abnormal Close) can skip xUnlock.
	// Leaking writeMu would deadlock the next writer on a shared DB.
	h.mu.Lock()
	if h.lockLvl >= lockReserved && h.db != nil {
		h.db.writeMu.Unlock()
	}
	h.lockLvl = lockNone
	h.mu.Unlock()
	dropHandle(pst.token)
	pst.token = 0
	return sqlite3.SQLITE_OK
}

// xRead resolves the current snapshot, copies bytes for the requested
// range into the caller buffer, zero-fills any missing tail, and
// reports IOERR_SHORT_READ when the read straddled the end.
func xReadTrampoline(_ *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64) int32 {
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_IOERR_READ
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	// The writer's buffer, once it exists, is the whole file as this
	// handle sees it: a clone of the base snapshot with its writes and
	// truncations applied. Reading the snapshot as well would return a
	// page as it was before this transaction wrote it, and pages a
	// truncation dropped.
	pages, size := h.writeBuf, h.writeSz
	if pages == nil {
		snap := h.snap
		if snap == nil {
			snap = h.db.snap.Load()
		}
		pages, size = snap.pages, snap.size
	}

	dst := unsafe.Slice((*byte)(unsafe.Pointer(buf)), int(amt))
	// Zero so any gaps surface as zeroed bytes (SQLite expects this on
	// SHORT_READ).
	clear(dst)

	end := int64(off) + int64(amt)
	n := memio.ReadFromPages(pages, int64(off), end, dst)

	if end > size {
		return sqlite3.SQLITE_IOERR_SHORT_READ
	}
	if n < amt {
		return sqlite3.SQLITE_IOERR_SHORT_READ
	}
	return sqlite3.SQLITE_OK
}

// xWrite buffers writes in the file handle until commit. The first
// write since the handle was opened (or since the last commit) clones
// the handle's snapshot into the write buffer so the writer always
// works against a stable base.
func xWriteTrampoline(_ *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64) int32 {
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_IOERR_WRITE
	}
	if h.readOnly {
		return sqlite3.SQLITE_READONLY
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureWriteBuf()

	src := unsafe.Slice((*byte)(unsafe.Pointer(buf)), int(amt))
	page := make([]byte, amt)
	copy(page, src)
	h.writeBuf[int64(off)] = page
	if e := int64(off) + int64(amt); e > h.writeSz {
		h.writeSz = e
	}
	h.hasWrite = true
	return sqlite3.SQLITE_OK
}

func (h *fileHandle) ensureWriteBuf() {
	if h.writeBuf != nil {
		return
	}
	base := h.snap
	if base == nil {
		base = h.db.snap.Load()
	}
	h.writeBuf = make(map[int64][]byte, len(base.pages))
	maps.Copy(h.writeBuf, base.pages)
	h.writeSz = base.size
}

// xTruncate buffers the new size; effective at commit.
func xTruncateTrampoline(_ *libc.TLS, pFile uintptr, size sqlite3.Tsqlite3_int64) int32 {
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_IOERR_TRUNCATE
	}
	if h.readOnly {
		return sqlite3.SQLITE_READONLY
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureWriteBuf()
	// Drop any pending page that starts at or past the new size; trim
	// the last partial page that straddles the boundary.
	for k, v := range h.writeBuf {
		if k >= int64(size) {
			delete(h.writeBuf, k)
			continue
		}
		if k+int64(len(v)) > int64(size) {
			h.writeBuf[k] = v[:int64(size)-k]
		}
	}
	h.writeSz = int64(size)
	h.hasWrite = true
	return sqlite3.SQLITE_OK
}

// xSync has nothing to flush: a transaction is published when it commits
// (see xFileControl), and SQLite skips xSync entirely under
// synchronous=OFF.
func xSyncTrampoline(_ *libc.TLS, _ uintptr, _ int32) int32 {
	return sqlite3.SQLITE_OK
}

// publish makes the handle's buffered writes the database's current
// snapshot, atomically: a reader sees all of the transaction or none of it.
// The handle keeps the new snapshot as its own, so its next write
// transaction is not mistaken for one that started before this commit.
func (h *fileHandle) publish() {
	if !h.hasWrite || h.writeBuf == nil {
		return
	}
	newSnap := &snapshot{pages: h.writeBuf, size: h.writeSz}
	h.db.snap.Store(newSnap)
	h.writeBuf = nil
	h.writeSz = 0
	h.hasWrite = false
	h.snap = newSnap
}

func xFileSizeTrampoline(_ *libc.TLS, pFile, pSize uintptr) int32 {
	h := handleFor(pFile)
	if h == nil {
		*(*sqlite3.Tsqlite3_int64)(unsafe.Pointer(pSize)) = 0
		return sqlite3.SQLITE_OK
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// As in xRead, the writer's buffer is the file once it exists.
	sz := h.writeSz
	if h.writeBuf == nil {
		snap := h.snap
		if snap == nil {
			snap = h.db.snap.Load()
		}
		sz = snap.size
	}
	*(*sqlite3.Tsqlite3_int64)(unsafe.Pointer(pSize)) = sqlite3.Tsqlite3_int64(sz)
	return sqlite3.SQLITE_OK
}

// xLock implements a simple SQLite-style lock state machine. Shared
// readers cache a snapshot; writers serialize on the per-DB writeMu.
func xLockTrampoline(_ *libc.TLS, pFile uintptr, level int32) int32 {
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_IOERR_LOCK
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if level <= h.lockLvl {
		return sqlite3.SQLITE_OK
	}
	if level >= lockReserved && h.lockLvl < lockReserved {
		if !h.db.writeMu.TryLock() {
			return sqlite3.SQLITE_BUSY
		}
		// If another writer published while we held our lockShared read
		// snapshot, SQLite's page cache for this connection is now stale:
		// it does not re-read already-cached pages mid-statement, so
		// committing our buffered writes would silently overwrite that
		// concurrent commit (a lost update — unlike real SQLite, mvcc
		// can't block the commit because EXCLUSIVE here doesn't exclude a
		// peer's SHARED). Abort with BUSY rather than refresh-and-proceed:
		// SQLite restarts the statement, re-acquires lockShared, sees the
		// bumped change-counter on page 1, and flushes its cache to read
		// the fresh snapshot. (Merely updating h.snap is not enough — the
		// stale pages are already in SQLite's cache.)
		latest := h.db.snap.Load()
		if h.snap != nil && h.snap != latest {
			h.db.writeMu.Unlock()
			return sqlite3.SQLITE_BUSY
		}
		h.snap = latest
	}
	if level >= lockShared && h.lockLvl < lockShared {
		// Capture snapshot for the duration of the read transaction.
		h.snap = h.db.snap.Load()
	}
	h.lockLvl = level
	return sqlite3.SQLITE_OK
}

func xUnlockTrampoline(_ *libc.TLS, pFile uintptr, level int32) int32 {
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_OK
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if level >= h.lockLvl {
		return sqlite3.SQLITE_OK
	}
	if h.lockLvl >= lockReserved && level < lockReserved {
		// Releasing the writer lock. A commit has already published the
		// write buffer, so one left here belongs to a transaction that
		// rolled back or never finished: abandon it.
		if h.hasWrite {
			h.writeBuf = nil
			h.writeSz = 0
			h.hasWrite = false
		}
		h.db.writeMu.Unlock()
	}
	if level == lockNone {
		h.snap = nil
	}
	h.lockLvl = level
	return sqlite3.SQLITE_OK
}

func xCheckReservedLockTrampoline(_ *libc.TLS, _ uintptr, pResOut uintptr) int32 {
	// We never grant RESERVED to two handles, so any caller that holds
	// it asked us for it; this method polls "is anyone else holding
	// RESERVED?" so reporting 0 is correct.
	*(*int32)(unsafe.Pointer(pResOut)) = 0
	return sqlite3.SQLITE_OK
}

// xFileControl publishes a transaction on SQLITE_FCNTL_COMMIT_PHASETWO,
// which the pager sends once a commit has written and truncated the
// database file, whatever the synchronous setting or locking mode, and
// never for a rollback. The pager ignores the opcode's SQLITE_NOTFOUND, so
// every other opcode can report it.
func xFileControlTrampoline(_ *libc.TLS, pFile uintptr, op int32, _ uintptr) int32 {
	if op != sqlite3.SQLITE_FCNTL_COMMIT_PHASETWO {
		return sqlite3.SQLITE_NOTFOUND
	}
	h := handleFor(pFile)
	if h == nil {
		return sqlite3.SQLITE_IOERR
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.publish()
	return sqlite3.SQLITE_OK
}

func xSectorSizeTrampoline(_ *libc.TLS, _ uintptr) int32 {
	return 4096
}

func xDeviceCharacteristicsTrampoline(_ *libc.TLS, _ uintptr) int32 {
	// SQLITE_IOCAP_ATOMIC | SQLITE_IOCAP_POWERSAFE_OVERWRITE — our
	// writes either land entirely or not at all (memory swap), and
	// there's no torn-write concern.
	return 0x0001 | 0x1000
}
