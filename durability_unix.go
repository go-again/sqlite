//go:build unix

package sqlite // import "gosqlite.org"

import (
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// fdatasyncSwitch calls the modernc_fdatasync() switch the transpiled library
// exports on every unix target: onoff 1 and 0 select fdatasync(2) and fsync(2)
// for commits, a negative value queries; the result is the previous setting,
// or -1 where SQLite never calls fdatasync (darwin).
func fdatasyncSwitch(onoff int32) int32 {
	tls := libc.NewTLS()
	defer tls.Close()
	return sqlite3.Xmodernc_fdatasync(tls, onoff)
}

// ofdLockingSwitch calls the modernc_ofd_locking() gate the transpiled library
// exports on every unix target: onoff 1 and 0 switch OFD locking on and off, a
// negative value queries; the result is the previous setting, -1 where OFD
// locks are unavailable (every unix target but Linux), -2 when the mode is
// frozen by an already-attempted lock.
func ofdLockingSwitch(onoff int32) int32 {
	tls := libc.NewTLS()
	defer tls.Close()
	return sqlite3.Xmodernc_ofd_locking(tls, onoff)
}
