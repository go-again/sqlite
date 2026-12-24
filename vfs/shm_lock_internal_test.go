package vfs

import (
	"testing"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// TestShmLockOwnership pins that the WAL lock table tracks which file holds
// each slot, as SQLite's unix VFS does: a file that goes away holding slots
// releases them, an unlock of a slot the file does not hold changes nothing,
// and a file's repeated shared lock on a slot counts once.
func TestShmLockOwnership(t *testing.T) {
	const (
		lockShared   = sqlite3.SQLITE_SHM_LOCK | sqlite3.SQLITE_SHM_SHARED
		lockExcl     = sqlite3.SQLITE_SHM_LOCK | sqlite3.SQLITE_SHM_EXCLUSIVE
		unlockShared = sqlite3.SQLITE_SHM_UNLOCK | sqlite3.SQLITE_SHM_SHARED
		unlockExcl   = sqlite3.SQLITE_SHM_UNLOCK | sqlite3.SQLITE_SHM_EXCLUSIVE
	)
	attach := func(t *testing.T, key string) *openFile {
		t.Helper()
		of := &openFile{}
		shmMu.Lock()
		g := shmGroups[key]
		if g == nil {
			g = &shmGroup{tls: libc.NewTLS()}
			shmGroups[key] = g
		}
		g.refs++
		shmMu.Unlock()
		of.shm, of.shmKey = g, key
		return of
	}
	want := func(t *testing.T, what string, got, want int32) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %d, want %d", what, got, want)
		}
	}

	t.Run("detach releases", func(t *testing.T) {
		a, b := attach(t, t.Name()), attach(t, t.Name())
		defer b.detachShm()
		want(t, "a: exclusive 0", a.shmLock(0, 1, lockExcl), sqlite3.SQLITE_OK)
		want(t, "a: shared 3", a.shmLock(3, 1, lockShared), sqlite3.SQLITE_OK)
		want(t, "b: exclusive 0 while a holds it", b.shmLock(0, 1, lockExcl), sqlite3.SQLITE_BUSY)
		want(t, "b: exclusive 3 while a reads it", b.shmLock(3, 1, lockExcl), sqlite3.SQLITE_BUSY)
		a.detachShm()
		want(t, "b: exclusive 0 after a left", b.shmLock(0, 1, lockExcl), sqlite3.SQLITE_OK)
		want(t, "b: exclusive 3 after a left", b.shmLock(3, 1, lockExcl), sqlite3.SQLITE_OK)
	})

	t.Run("unlock of a slot not held", func(t *testing.T) {
		a, b := attach(t, t.Name()), attach(t, t.Name())
		defer a.detachShm()
		defer b.detachShm()
		want(t, "a: exclusive 1", a.shmLock(1, 1, lockExcl), sqlite3.SQLITE_OK)
		want(t, "a: shared 2", a.shmLock(2, 1, lockShared), sqlite3.SQLITE_OK)
		want(t, "b: unlock exclusive 1", b.shmLock(1, 1, unlockExcl), sqlite3.SQLITE_OK)
		want(t, "b: unlock shared 2", b.shmLock(2, 1, unlockShared), sqlite3.SQLITE_OK)
		want(t, "b: exclusive 1, still a's", b.shmLock(1, 1, lockExcl), sqlite3.SQLITE_BUSY)
		want(t, "b: exclusive 2, still read by a", b.shmLock(2, 1, lockExcl), sqlite3.SQLITE_BUSY)
	})

	t.Run("repeated shared counts once", func(t *testing.T) {
		a, b := attach(t, t.Name()), attach(t, t.Name())
		defer a.detachShm()
		defer b.detachShm()
		want(t, "a: shared 4", a.shmLock(4, 1, lockShared), sqlite3.SQLITE_OK)
		want(t, "a: shared 4 again", a.shmLock(4, 1, lockShared), sqlite3.SQLITE_OK)
		want(t, "a: unlock shared 4", a.shmLock(4, 1, unlockShared), sqlite3.SQLITE_OK)
		want(t, "b: exclusive 4", b.shmLock(4, 1, lockExcl), sqlite3.SQLITE_OK)
	})
}
