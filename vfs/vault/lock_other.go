//go:build !(unix && !aix) && !windows

package vault

import "os"

// lockFile is a no-op where vault has no advisory lock to take: there, nothing
// stops a second process opening the database.
func lockFile(*os.File, bool) error { return nil }

func unlockFile(*os.File) error { return nil }

// renameNeedsClose says whether a file must be closed before another is renamed
// over it. It need not here, so the lock on it is held across the rename.
const renameNeedsClose = false
