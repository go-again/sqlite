package cabi

import "sync"

// A registered VFS's C struct, name and method tables are freed when it
// closes, so it must not close while anything can still call through them.
// Open files are the visible case, and each VFS package tracks those itself.
// The rest is tracked here:
//
//   - A connection whose database has no file of its own — `:memory:`, an
//     empty-named temp database, or one whose temp files have not spilled yet
//     — still holds the VFS (db->pVfs) for its whole life, for temp files,
//     randomness, the clock and sleep. The driver counts every connection it
//     opens on a named VFS as a user from just before sqlite3_open_v2 until
//     the handle is closed ([AcquireVFS] / [ReleaseVFS]).
//   - A VFS layered over another (cksm over crypto) forwards to the lower one
//     for its whole life, so it counts as a user of the lower one.
//   - An xOpen in progress has not registered its file yet; [OpenGuard]
//     makes Close wait for it, and makes an xOpen that starts after Close
//     fail cleanly.
//
// [UnregisterIfUnused] checks the users and runs the SQLite-side unregister
// under one lock, so a connection either counts before the check — and the
// close is refused — or starts after the VFS is gone from SQLite's list and
// cannot find it.

var vfsUsers = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

// AcquireVFS records one more user of the VFS registered as name.
func AcquireVFS(name string) {
	vfsUsers.Lock()
	vfsUsers.n[name]++
	vfsUsers.Unlock()
}

// ReleaseVFS undoes one [AcquireVFS].
func ReleaseVFS(name string) {
	vfsUsers.Lock()
	if vfsUsers.n[name]--; vfsUsers.n[name] <= 0 {
		delete(vfsUsers.n, name)
	}
	vfsUsers.Unlock()
}

// VFSUsers reports how many users the VFS registered as name has.
func VFSUsers(name string) int {
	vfsUsers.Lock()
	defer vfsUsers.Unlock()
	return vfsUsers.n[name]
}

// UnregisterIfUnused runs unregister — which must remove name from SQLite's
// VFS list — only if name has no users and inUse (the caller's own check, such
// as for open files) reports false, holding the users lock throughout. It
// reports whether unregister ran.
func UnregisterIfUnused(name string, inUse func() bool, unregister func()) bool {
	vfsUsers.Lock()
	defer vfsUsers.Unlock()
	if vfsUsers.n[name] > 0 || (inUse != nil && inUse()) {
		return false
	}
	unregister()
	return true
}

// OpenGuard orders a VFS's xOpen calls against its Close. Embed one per VFS.
type OpenGuard struct {
	mu     sync.RWMutex
	closed bool
}

// BeginOpen starts an xOpen. It reports false once the VFS has closed, and
// the xOpen must then fail without touching the VFS's state; otherwise the
// caller must call EndOpen once the opened file is registered (or the open
// has failed).
func (g *OpenGuard) BeginOpen() bool {
	g.mu.RLock()
	if g.closed {
		g.mu.RUnlock()
		return false
	}
	return true
}

// EndOpen ends an xOpen begun by a successful BeginOpen.
func (g *OpenGuard) EndOpen() { g.mu.RUnlock() }

// Close runs tryClose once no xOpen is in progress, with new ones held off
// until it returns. If tryClose reports true the guard is closed for good:
// every later BeginOpen fails.
func (g *OpenGuard) Close(tryClose func() bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return true
	}
	g.closed = tryClose()
	return g.closed
}
