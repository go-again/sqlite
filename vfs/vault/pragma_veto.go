package vault

import (
	"errors"
	"strings"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/vfs"
)

// syncLevelFull is SQLite's internal safety level for synchronous=FULL; OFF is
// 1, NORMAL 2, EXTRA 4 (see [sqliteSyncLevel]).
const syncLevelFull = 3

// errSyncBelowFull is the refusal of a synchronous level below FULL in an
// authenticated container in WAL mode.
const errSyncBelowFull = "vault: an authenticated database in WAL mode needs synchronous=FULL or EXTRA: a WAL commit is sealed into the container at its sync, and one NORMAL or OFF leaves unsealed is lost in a crash"

// errWALBelowFull is the refusal of a switch to WAL of an authenticated
// container with a connection that has been below FULL.
const errWALBelowFull = "vault: an authenticated database in WAL mode needs synchronous=FULL or EXTRA, and a connection open on this one is below FULL: set it to FULL outside a transaction, or close it"

var errWALBelowFullErr = errors.New(errWALBelowFull)

// pragma sees each PRAGMA on this database before SQLite runs it
// (SQLITE_FCNTL_PRAGMA). In an authenticated container it refuses the ones that
// would leave the database in WAL mode below synchronous=FULL: a synchronous
// level of NORMAL or OFF while it is in WAL mode, and a switch to WAL while any
// connection on it is at one. Every other pragma is SQLite's to run.
//
// A connection that went below FULL counts until it asks for FULL again with no
// lock on the file. SQLite refuses a change of level inside a transaction, after
// this has seen the request, so a request made while the connection holds a lock
// — inside a transaction that has read or written, or beside a statement still
// running — is no proof of the level, and the connection keeps counting until it
// closes. A transaction that has not touched the file yet holds no lock, so a
// request for FULL there, which SQLite refuses with an error, still counts as
// made. A switch this does not see — an unqualified journal_mode, which
// SQLite applies to every ATTACHed database but reports only to the main one —
// is refused when it writes the database header (see
// [container.refuseWALSwitch]).
//
// arg is SQLite's char*[3]: an error message to fill in, the pragma's name and
// its value (NULL when it has none).
func (f *mainFile) pragma(arg uintptr) error {
	if !f.c.authenticated {
		return vfs.ErrNotFound
	}
	word := unsafe.Sizeof(uintptr(0))
	name := strings.ToLower(libc.GoString(*(*uintptr)(unsafe.Pointer(arg + word))))
	pValue := *(*uintptr)(unsafe.Pointer(arg + 2*word))
	if pValue == 0 || (name != "synchronous" && name != "journal_mode") {
		return vfs.ErrNotFound
	}
	value := libc.GoString(pValue)
	c := f.c
	c.mu.Lock()
	defer c.mu.Unlock()
	switch name {
	case "synchronous":
		if sqliteSyncLevel(value) >= syncLevelFull {
			if f.syncBelowFull && f.lock == vfs.LockNone {
				f.syncBelowFull = false
				c.syncBelowFull--
			}
			break
		}
		if c.walModeLocked() {
			return pragmaRefused(arg, errSyncBelowFull)
		}
		if !f.syncBelowFull {
			f.syncBelowFull = true
			c.syncBelowFull++
		}
	case "journal_mode":
		if isWALMode(value) && c.syncBelowFull > 0 {
			return pragmaRefused(arg, errWALBelowFull)
		}
	}
	return vfs.ErrNotFound
}

// dropSyncLevel forgets this handle's synchronous level as it closes.
func (f *mainFile) dropSyncLevel() {
	if !f.syncBelowFull {
		return
	}
	f.c.mu.Lock()
	f.c.syncBelowFull--
	f.c.mu.Unlock()
	f.syncBelowFull = false
}

// sqliteSyncLevel is the safety level SQLite sets for PRAGMA synchronous = v:
// 1 for OFF, 2 for NORMAL, 3 for FULL, 4 for EXTRA, and up to 7, which SQLite
// treats as FULL. It parses v as SQLite's getSafetyLevel does, then maps it as
// the pragma does: a number is taken modulo 256; "on", "yes" and "true" are
// NORMAL, as is anything SQLite doesn't know, "normal" included.
func sqliteSyncLevel(v string) int {
	var n int
	switch {
	case v != "" && v[0] >= '0' && v[0] <= '9':
		n = int(uint8(sqliteAtoi(v)))
	default:
		n = 1
		for _, w := range []struct {
			word  string
			level int
		}{{"on", 1}, {"no", 0}, {"off", 0}, {"false", 0}, {"yes", 1}, {"true", 1}, {"extra", 3}, {"full", 2}} {
			if asciiEqualFold(v, w.word) {
				n = w.level
				break
			}
		}
	}
	level := (n + 1) & 7
	if level == 0 {
		level = 1
	}
	return level
}

// sqliteAtoi is SQLite's sqlite3Atoi for a string that starts with a digit: the
// int32 value of its leading decimal (or 0x hexadecimal) digits, or 0 when it
// doesn't fit.
func sqliteAtoi(z string) int32 {
	if len(z) > 2 && z[0] == '0' && (z[1] == 'x' || z[1] == 'X') && isHex(z[2]) {
		z = strings.TrimLeft(z[2:], "0")
		var u uint32
		i := 0
		for ; i < len(z) && i < 8 && isHex(z[i]); i++ {
			u = u*16 + uint32(hexVal(z[i]))
		}
		if u&0x80000000 != 0 || (i < len(z) && isHex(z[i])) {
			return 0
		}
		return int32(u)
	}
	z = strings.TrimLeft(z, "0")
	var v int64
	i := 0
	for ; i < len(z) && i < 11 && z[i] >= '0' && z[i] <= '9'; i++ {
		v = v*10 + int64(z[i]-'0')
	}
	if i > 10 || v > 2147483647 {
		return 0
	}
	return int32(v)
}

func isHex(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

func hexVal(b byte) byte {
	switch {
	case b >= 'a':
		return b - 'a' + 10
	case b >= 'A':
		return b - 'A' + 10
	}
	return b - '0'
}

// isWALMode reports whether PRAGMA journal_mode = v selects WAL. SQLite takes
// the first mode v is a prefix of, and only "w", "wa" and "wal" lead to WAL.
func isWALMode(v string) bool {
	return v != "" && len(v) <= 3 && asciiEqualFold(v, "wal"[:len(v)])
}

// asciiEqualFold is strings.EqualFold with SQLite's ASCII-only case folding.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// pragmaRefused fails the PRAGMA with msg as its error message, which SQLite
// takes from the first slot of arg and frees.
func pragmaRefused(arg uintptr, msg string) error {
	tls := libc.NewTLS()
	defer tls.Close()
	if p := sqlite3.Xsqlite3_malloc(tls, int32(len(msg)+1)); p != 0 {
		b := unsafe.Slice((*byte)(unsafe.Pointer(p)), len(msg)+1)
		copy(b, msg)
		b[len(msg)] = 0
		*(*uintptr)(unsafe.Pointer(arg)) = p
	}
	return &vfs.VFSError{Code: sqlite3.SQLITE_ERROR}
}

// walModeLocked reports whether the database is in WAL mode: its header's file
// format bytes say 2. Caller holds c.mu.
func (c *container) walModeLocked() bool {
	var hdr [20]byte
	if n, _ := c.readAtLocked(hdr[:], 0); n < len(hdr) {
		return false
	}
	return hdr[18] == 2 || hdr[19] == 2
}

// refuseWALSwitch refuses a write of p at off that switches an authenticated
// database to WAL while a connection on it is below synchronous=FULL: one that
// sets a file format byte of the header to 2 where it isn't yet. Caller holds
// c.mu.
func (c *container) refuseWALSwitch(p []byte, off int64) error {
	if !c.authenticated || c.syncBelowFull == 0 || off > 19 || off+int64(len(p)) <= 18 {
		return nil
	}
	switches := false
	for i := max(off, 18); i <= 19 && i < off+int64(len(p)); i++ {
		if p[i-off] == 2 {
			switches = true
		}
	}
	if !switches || c.walModeLocked() {
		return nil
	}
	return &vfs.VFSError{Code: sqlite3.SQLITE_IOERR_WRITE, Err: errWALBelowFullErr}
}
