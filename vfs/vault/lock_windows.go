//go:build windows

package vault

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockOffsetHigh places the locked byte at 2^62, far past any data: Windows
// byte-range locks are mandatory, and one over the container's bytes would stop
// its own reads through any other handle.
const lockOffsetHigh = 1 << 30

// lockFile takes a LockFileEx lock on one byte of f, shared or exclusive,
// without waiting: a conflicting lock held through another handle fails it with
// errLocked. It goes when f is closed.
func lockFile(f *os.File, shared bool) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if !shared {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ol := windows.Overlapped{OffsetHigh: lockOffsetHigh}
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return errLocked
	}
	return err
}

// unlockFile releases lockFile's lock before f is closed.
func unlockFile(f *os.File) error {
	ol := windows.Overlapped{OffsetHigh: lockOffsetHigh}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

// renameNeedsClose says whether a file must be closed before another is renamed
// over it: Windows refuses to replace a file that is open.
const renameNeedsClose = true
