package vfs

import (
	"errors"
	"fmt"
	"io/fs"

	sqlite3 "modernc.org/sqlite/lib"
)

// VFSError carries an explicit SQLite result code out of a [VFS] or
// [File] method. Return one when the default error→code mapping (a
// plain error becomes the failed operation's SQLITE_IOERR_* code, such as
// SQLITE_IOERR_READ) is too coarse — e.g. to surface
// SQLITE_BUSY from Lock, or SQLITE_READONLY from WriteAt.
//
//	return &vfs.VFSError{Code: sqlite.SQLITE_BUSY}
//
// Code should be one of the SQLITE_* result codes (extended codes are
// fine). Left at zero, which is SQLITE_OK, it is ignored and the default
// mapping applies: a method that returns an error has not succeeded. Err, if
// set, is unwrapped by errors.Is/As.
type VFSError struct {
	Code int
	Err  error
}

func (e *VFSError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("vfs: sqlite code %d: %v", e.Code, e.Err)
	}
	return fmt.Sprintf("vfs: sqlite code %d", e.Code)
}

// Unwrap exposes the wrapped cause to errors.Is/As.
func (e *VFSError) Unwrap() error { return e.Err }

// Errno wraps a bare SQLite result code as a [VFSError].
func Errno(code int) *VFSError { return &VFSError{Code: code} }

// ErrNotFound is the sentinel a [FileControl] implementation returns for
// an opcode it does not handle; the dispatcher maps it to
// SQLITE_NOTFOUND so SQLite falls back to its default behavior.
var ErrNotFound = Errno(sqlite3.SQLITE_NOTFOUND)

// codeOf resolves err to a SQLite result code. A *VFSError yields its
// explicit Code, if it has one; everything else falls through to fallback (the call-site's
// most specific SQLITE_IOERR_* variant). A nil err is SQLITE_OK. The io.EOF
// that ends a read is not an error; readCode handles it.
func codeOf(err error, fallback int32) int32 {
	if err == nil {
		return sqlite3.SQLITE_OK
	}
	var ve *VFSError
	if errors.As(err, &ve) && ve.Code != sqlite3.SQLITE_OK {
		return int32(ve.Code)
	}
	return fallback
}

// isNotExist reports whether err signals a missing file, honoring both
// a *VFSError wrapping fs.ErrNotExist and a bare fs.ErrNotExist.
func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }
