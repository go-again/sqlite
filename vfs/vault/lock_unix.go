//go:build unix && !aix

package vault

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// lockFile takes an advisory flock(2) on the whole of f, shared or exclusive,
// without waiting: a conflicting lock held through another open file fails it
// with errLocked. It goes when f is closed. A filesystem that has no flock lets
// the open go ahead unlocked, as it must not fail every open there.
func lockFile(f *os.File, shared bool) error {
	how := unix.LOCK_EX | unix.LOCK_NB
	if shared {
		how = unix.LOCK_SH | unix.LOCK_NB
	}
	for {
		err := unix.Flock(int(f.Fd()), how)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EWOULDBLOCK):
			return errLocked
		case errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
			return nil
		default:
			return err
		}
	}
}

// unlockFile releases lockFile's lock before f is closed.
func unlockFile(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_UN) }

// renameNeedsClose says whether a file must be closed before another is renamed
// over it. It need not here, so the lock on it is held across the rename.
const renameNeedsClose = false
