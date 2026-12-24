package crypto

import (
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
)

// ExactLengthOnDisk returns how long a file whose content is length bytes is
// on disk, when the file is encrypted in whole units of unit bytes but must
// keep its exact length: length itself when it is a whole number of units;
// otherwise every unit whole, the one holding the tail included, followed by
// length%unit bytes of padding. [ExactLengthFromDisk] inverts it.
//
// So the length is carried by the file's own size, which the file system
// updates with the data, and no unit ever has to be re-encrypted to a
// different extent: growing a file past its tail leaves the tail's unit as
// it is. This VFS uses it for the rollback journal and the super-journal,
// whose length SQLite reads (it finds a journal's super-journal name a fixed
// distance from the end); gosqlite.org/vfs/vault uses it for the same files.
func ExactLengthOnDisk(length, unit int64) int64 {
	if length%unit != 0 {
		return length + unit
	}
	return length
}

// ExactLengthFromDisk returns the content length of a file that is onDisk
// bytes long on disk, laid out as [ExactLengthOnDisk] describes. Every unit
// below the length rounded up is whole on disk. A file shorter than one unit
// but not empty, which ExactLengthOnDisk never produces (a write a crash tore
// short can), has length 0.
func ExactLengthFromDisk(onDisk, unit int64) int64 {
	if onDisk%unit != 0 {
		return max(onDisk-unit, 0)
	}
	return onDisk
}

// exactLength reports whether files of kind keep their exact length on disk
// (see ExactLengthOnDisk) rather than being rounded up to whole units: the
// rollback journals, and the super-journals, which share their kind.
func exactLength(kind byte) bool {
	return kind == FileKindMainJournal
}

// diskSize returns the wrapped file's size on disk. The size goes through
// C-visible memory, not a Go variable, whose stack could move while the
// wrapped VFS writes to it.
func diskSize(tls *libc.TLS, pFile uintptr) (int64, int32) {
	pSize := tls.Alloc(8)
	defer tls.Free(8)
	if rc := cabi.CallXFileSize(tls, defaultMethodsFor(pFile).FxFileSize, pFile, pSize); rc != sqlite3.SQLITE_OK {
		return 0, rc
	}
	return *(*int64)(unsafe.Pointer(pSize)), sqlite3.SQLITE_OK
}

func roundUp(n, unit int64) int64 { return (n + unit - 1) / unit * unit }

// readUnits fills span, the plaintext of the units from start, for an
// exact-length file of content length size: the units below
// roundUp(size) are read and decrypted (all of them are whole on disk), the
// rest are zeros.
func readUnits(tls *libc.TLS, pFile uintptr, fs *FS, pst *perFileState, span []byte, start, size int64) int32 {
	unit := int64(pst.unit)
	n := min(int64(len(span)), max(roundUp(size, unit)-start, 0))
	clear(span[n:])
	if n == 0 {
		return sqlite3.SQLITE_OK
	}
	rc := cabi.CallXRead(tls, defaultMethodsFor(pFile).FxRead, pFile, uintptr(unsafe.Pointer(&span[0])), int32(n), sqlite3.Tsqlite3_int64(start))
	switch rc {
	case sqlite3.SQLITE_OK:
	case sqlite3.SQLITE_IOERR_SHORT_READ:
		// The size on disk said these units were there.
		return sqlite3.SQLITE_IOERR_READ
	default:
		return rc
	}
	decryptSpan(fs.cipher, span[:n], start, unit, pst.fileKind)
	return sqlite3.SQLITE_OK
}

// readExact is readEncrypted for an exact-length file: it reads amt bytes at
// off, zero-filling past the content's end with SQLITE_IOERR_SHORT_READ.
func readExact(tls *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64, fs *FS, pst *perFileState) int32 {
	unit := int64(pst.unit)
	disk, rc := diskSize(tls, pFile)
	if rc != sqlite3.SQLITE_OK {
		return rc
	}
	size := ExactLengthFromDisk(disk, unit)
	start := int64(off) / unit * unit
	end := roundUp(int64(off)+int64(amt), unit)

	bp := getScratch(end - start)
	defer putScratch(bp)
	scratch := *bp
	if rc := readUnits(tls, pFile, fs, pst, scratch, start, size); rc != sqlite3.SQLITE_OK {
		return rc
	}
	dst := (*libc.RawMem)(unsafe.Pointer(buf))[:amt:amt]
	at := int64(off) - start
	copy(dst, scratch[at:at+int64(amt)])
	if int64(off)+int64(amt) > size {
		clear(dst[max(size-int64(off), 0):])
		return sqlite3.SQLITE_IOERR_SHORT_READ
	}
	return sqlite3.SQLITE_OK
}

// writeExact is writeEncrypted for an exact-length file. It writes the units
// the write touches; a write that grows the content appends the new padding in
// the same write, then truncates if the file must get shorter on disk (the
// padding shrank, or the content now ends on a unit boundary). Past the end
// of the content the plaintext stays zero, so a gap later reads as zeros.
//
// A unit that holds content SQLite has already synced is rewritten only if
// SQLite writes into it, which it does not do after a sync: it starts again at
// a sector boundary, a whole number of units (see xSectorSizeTrampoline).
// Growing past the content's end leaves the tail's unit alone.
func writeExact(tls *libc.TLS, pFile, buf uintptr, amt int32, off sqlite3.Tsqlite3_int64, fs *FS, pst *perFileState) int32 {
	unit := int64(pst.unit)
	disk, rc := diskSize(tls, pFile)
	if rc != sqlite3.SQLITE_OK {
		return rc
	}
	size := ExactLengthFromDisk(disk, unit)
	wEnd := int64(off) + int64(amt)
	newSize := max(size, wEnd)
	start := int64(off) / unit * unit
	end := roundUp(wEnd, unit)
	pad := int64(0)
	if wEnd == newSize {
		pad = ExactLengthOnDisk(newSize, unit) - end
	}

	bp := getScratch(end - start + pad)
	defer putScratch(bp)
	scratch := *bp
	units := scratch[:end-start]
	if int64(off) != start || wEnd != end {
		if rc := readUnits(tls, pFile, fs, pst, units, start, size); rc != sqlite3.SQLITE_OK {
			return rc
		}
	}
	copy(units[int64(off)-start:], (*libc.RawMem)(unsafe.Pointer(buf))[:amt:amt])
	if wEnd >= size {
		clear(units[wEnd-start:]) // past the content's end: keep it zero
	}
	encryptSpan(fs.cipher, units, start, unit, pst.fileKind)
	clear(scratch[end-start:])
	if rc := cabi.CallXWrite(tls, defaultMethodsFor(pFile).FxWrite, pFile, uintptr(unsafe.Pointer(&scratch[0])), int32(len(scratch)), sqlite3.Tsqlite3_int64(start)); rc != sqlite3.SQLITE_OK {
		return rc
	}
	if want := ExactLengthOnDisk(newSize, unit); max(disk, start+int64(len(scratch))) > want {
		return cabi.CallXTruncate(tls, defaultMethodsFor(pFile).FxTruncate, pFile, sqlite3.Tsqlite3_int64(want))
	}
	return sqlite3.SQLITE_OK
}

// truncateExact sets an exact-length file's content length to n. When n ends
// inside a unit, that unit is first rewritten with its bytes past n zeroed,
// so a gap later reads as zeros; then the file is cut (or extended) to
// ExactLengthOnDisk(n). SQLite truncates a journal before the sync that covers
// the result (after writing a super-journal name), or once its content is
// dead (journal_size_limit, after the header is zeroed and synced), so a crash
// between the two steps loses nothing SQLite relies on.
func truncateExact(tls *libc.TLS, pFile uintptr, n int64, fs *FS, pst *perFileState) int32 {
	unit := int64(pst.unit)
	if n%unit != 0 {
		disk, rc := diskSize(tls, pFile)
		if rc != sqlite3.SQLITE_OK {
			return rc
		}
		size := ExactLengthFromDisk(disk, unit)
		start := n / unit * unit
		bp := getScratch(unit)
		defer putScratch(bp)
		u := *bp
		if rc := readUnits(tls, pFile, fs, pst, u, start, size); rc != sqlite3.SQLITE_OK {
			return rc
		}
		clear(u[n-start:])
		encryptSpan(fs.cipher, u, start, unit, pst.fileKind)
		if rc := cabi.CallXWrite(tls, defaultMethodsFor(pFile).FxWrite, pFile, uintptr(unsafe.Pointer(&u[0])), int32(unit), sqlite3.Tsqlite3_int64(start)); rc != sqlite3.SQLITE_OK {
			return rc
		}
	}
	return cabi.CallXTruncate(tls, defaultMethodsFor(pFile).FxTruncate, pFile, sqlite3.Tsqlite3_int64(ExactLengthOnDisk(n, unit)))
}
