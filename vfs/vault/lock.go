package vault

import (
	"errors"
	"fmt"
	"os"
)

// ErrBusy reports that a database is in use by someone it can't be shared
// with: another process (vault keeps one process per database, with an advisory
// lock on the file, where the platform and the filesystem have one), an offline
// operation such as [Compact] or [Rekey], or, for an offline operation, an open in
// this process. A read-write open of a database this process has open read-only
// fails with it too. Test for it with [errors.Is].
var ErrBusy = errors.New("vault: database is in use")

// errLocked is lockFile's report of a lock held elsewhere.
var errLocked = errors.New("locked by another open file")

// openLocked opens path with flag, takes the advisory lock (shared or
// exclusive) on it, and checks that the file it locked is still the one at
// path: an offline operation in another process replaces the file by renaming
// a new one over it, and the lock on the old one would protect nothing. A lock
// held elsewhere fails with [ErrBusy].
func openLocked(path string, flag int, shared bool) (*os.File, error) {
	for attempt := 0; ; attempt++ {
		f, err := os.OpenFile(path, flag, 0o600)
		if err != nil {
			return nil, err
		}
		if err := lockFile(f, shared); err != nil {
			_ = f.Close()
			if errors.Is(err, errLocked) {
				// Most likely another process; or this one, through another name for
				// the file (a link).
				return nil, fmt.Errorf("%w: %q is open elsewhere (in another process, or through another path)", ErrBusy, path)
			}
			return nil, fmt.Errorf("vault: lock %q: %w", path, err)
		}
		same, err := sameFile(f, path)
		if err != nil || same {
			if err != nil {
				_ = unlockFile(f)
				_ = f.Close()
				return nil, err
			}
			return f, nil
		}
		_ = unlockFile(f)
		_ = f.Close()
		if attempt == 3 {
			return nil, fmt.Errorf("%w: %q keeps being replaced", ErrBusy, path)
		}
	}
}

// sameFile reports whether f is still the file at path.
func sameFile(f *os.File, path string) (bool, error) {
	a, err := f.Stat()
	if err != nil {
		return false, err
	}
	b, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(a, b), nil
}
