package cabi

import (
	"sync"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// Closing a registered VFS is made safe in two layers.
//
// Memory safety does not depend on knowing every user. SQLite can reach a VFS
// in ways no hook reports — a connection's db->pVfs (`:memory:`, a temp
// database ATTACHed with `file:?vfs=X` that has not spilled yet, the default
// VFS), a connection closed into a zombie, an upper VFS that wraps it — so a
// VFS's C struct, name and method tables are never freed. Close unregisters it
// from SQLite and drops its Go state; anything still holding the pointer then
// reaches valid memory whose callbacks fail with an error (no state is found
// for the token) instead of reading freed memory. The cost is a few hundred
// bytes per closed VFS.
//
// On top of that, Close refuses with ErrInUse while the VFS is visibly in use,
// so ordinary mistakes are reported rather than turned into errors later:
//
//   - Open files: each VFS package tracks those itself.
//   - Connections: the driver counts every connection as a user of the VFS it
//     actually opened on until the handle is closed ([AcquireVFS] /
//     [ReleaseVFS]). A connection naming its VFS is counted from just before
//     sqlite3_open_v2. One SQLite resolved differently — the default VFS, or a
//     name SQLite decoded differently — is known only after the open, and is
//     counted then only if it is still registered ([AcquireRegisteredVFS]);
//     otherwise the open fails.
//   - A VFS layered over another (cksm over crypto) counts as a user of the
//     lower one for its whole life, the default VFS included.
//   - An xOpen in progress has not registered its file yet; [OpenGuard] makes
//     Close wait for it, and makes an xOpen that starts after Close fail.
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

// AcquireRegisteredVFS records one more user of the VFS at pVfs — or of the
// default VFS, if pVfs is 0 — provided SQLite still has it registered, and
// returns its pointer and name; it returns 0 and "" otherwise. The check and
// the count happen under the users lock, which [UnregisterIfUnused] holds
// across the unregister, so a VFS counted here was registered at that moment
// and cannot close until [ReleaseVFS].
func AcquireRegisteredVFS(tls *libc.TLS, pVfs uintptr) (uintptr, string) {
	vfsUsers.Lock()
	defer vfsUsers.Unlock()
	var name string
	if pVfs == 0 {
		if pVfs = sqlite3.Xsqlite3_vfs_find(tls, 0); pVfs == 0 {
			return 0, ""
		}
		name = libc.GoString((*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(pVfs)).FzName)
	} else {
		name = libc.GoString((*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(pVfs)).FzName)
		cname, err := libc.CString(name)
		if err != nil {
			return 0, ""
		}
		found := sqlite3.Xsqlite3_vfs_find(tls, cname)
		libc.Xfree(tls, cname)
		if found != pVfs {
			return 0, ""
		}
	}
	vfsUsers.n[name]++
	return pVfs, name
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
// every later BeginOpen fails, and later Close calls return true without
// running tryClose, so tryClose is the place for one-time teardown. Close must
// not be called with a lock an xOpen of this VFS may take, or it can wait
// forever for that xOpen.
func (g *OpenGuard) Close(tryClose func() bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return true
	}
	g.closed = tryClose()
	return g.closed
}
