//go:build !unix

package sqlite // import "gosqlite.org"

// fdatasyncSwitch: the Windows VFS has its own sync code and the transpiled
// library exports no modernc_fdatasync() there.
func fdatasyncSwitch(int32) int32 { return -1 }

// ofdLockingSwitch: the Windows VFS compiles none of the unix locking code,
// and OFD locks are a Linux facility in any case.
func ofdLockingSwitch(int32) int32 { return -1 }
