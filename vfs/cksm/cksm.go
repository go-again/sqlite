package cksm

import (
	"encoding/binary"
	"fmt"
	"sync"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
	"gosqlite.org/vfs"
)

// Options configures a [New] registration. All fields are optional.
type Options struct {
	// PageSize must match the database's PRAGMA page_size. Defaults to
	// 4096 (SQLite's default). Must be a power of two in [512, 65536].
	PageSize int

	// WrapVFS is the name of an existing registered VFS that this
	// cksm VFS should layer on top of. Empty means wrap the system
	// default VFS. Set to a [vfs/crypto] name to get
	// "checksummed-then-encrypted" composition.
	WrapVFS string
}

// FS is a registered checksum VFS. Each [New] returns a distinct FS;
// call Close to unregister and release resources.
type FS struct {
	name     string
	cname    uintptr
	cvfs     uintptr
	tls      *libc.TLS
	pageSize int32
	token    uintptr

	// ourIoMethods lives in its own heap allocation rather than as an
	// inline FS field. Two reasons: (1) it has a stable address that
	// can be safely cast to uintptr for the C side, and (2) Go's
	// checkptr (-race) is happier with a Tsqlite3_io_methods-sized
	// allocation than a field inside a larger struct when modernc's
	// transpiled lib does pointer arithmetic against the methods
	// table.
	ourIoMethods *sqlite3.Tsqlite3_io_methods
	// ourIoMethodsNoShm is the same table without the shared-memory
	// slots, for a file whose wrapped VFS has none (see initIoMethods),
	// allocated the same way.
	ourIoMethodsNoShm *sqlite3.Tsqlite3_io_methods

	// wrappedVfsPtr is the Tsqlite3_vfs we forward xOpen to. With
	// Options.WrapVFS == "" this is the system default VFS; otherwise
	// it is the VFS whose name the caller passed.
	wrappedVfsPtr uintptr
	// wrapName is the name of the VFS this one wraps when it is not the
	// default, counted as in use (cabi.AcquireVFS) until Close so it cannot
	// close underneath this one.
	wrapName string
	// guard orders xOpen against Close.
	guard cabi.OpenGuard

	// wrappedSzOsFile is the wrapped VFS's szOsFile. Our perFileState
	// lives at this offset from pFile.
	wrappedSzOsFile int32
}

const defaultPageSize = 4096

// stateMu serializes [New] so libc TLS setup and the global VFS
// registration table aren't raced.
var stateMu sync.Mutex

// fsRegistry maps the opaque token stored in pVfs->FpAppData (and
// later copied into per-file state) back to the *FS that owns it.
// Promoted into [cabi.Registry] so the four VFS sub-packages share
// one copy of the lookup machinery.
var fsRegistry = cabi.NewRegistry[FS]()

func registerFS(fs *FS) uintptr { return fsRegistry.Register(fs) }
func lookupFS(tok uintptr) *FS  { return fsRegistry.Lookup(tok) }
func unregisterFS(tok uintptr)  { fsRegistry.Unregister(tok) }

// New registers a checksum VFS and returns its name (slot into a DSN
// as `?vfs=<name>`), a handle for cleanup, and any error.
//
// Each call registers a distinct VFS. Calls from multiple goroutines
// are safe — a package-level mutex serializes them.
func New(opts Options) (name string, fs *FS, err error) {
	pageSize := opts.PageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if !isValidPageSize(pageSize) {
		return "", nil, fmt.Errorf("cksm: invalid PageSize %d (must be power of two in [512, 65536])", pageSize)
	}

	stateMu.Lock()
	defer stateMu.Unlock()

	tls := libc.NewTLS()
	var defPtr uintptr
	if opts.WrapVFS != "" {
		// Count as a user of the wrapped VFS before finding it, so it cannot
		// close between the lookup and this VFS's registration; undone below
		// if New fails.
		cabi.AcquireVFS(opts.WrapVFS)
		defer func() {
			if err != nil {
				cabi.ReleaseVFS(opts.WrapVFS)
			}
		}()
		cName, allocErr := libc.CString(opts.WrapVFS)
		if allocErr != nil {
			tls.Close()
			return "", nil, fmt.Errorf("cksm: alloc WrapVFS name: %w", allocErr)
		}
		defPtr = sqlite3.Xsqlite3_vfs_find(tls, cName)
		libc.Xfree(tls, cName)
		if defPtr == 0 {
			tls.Close()
			return "", nil, fmt.Errorf("cksm: WrapVFS %q not registered", opts.WrapVFS)
		}
	} else {
		// The default VFS may be one vfs.Register installed with
		// WithMakeDefault: count as its user too, so it cannot close
		// underneath this one (undone below if New fails). Finding it and
		// counting it is one step, so it cannot close in between.
		defPtr, opts.WrapVFS = cabi.AcquireRegisteredVFS(tls, 0)
		if defPtr == 0 {
			tls.Close()
			return "", nil, fmt.Errorf("cksm: no default VFS registered")
		}
		defer func() {
			if err != nil {
				cabi.ReleaseVFS(opts.WrapVFS)
			}
		}()
	}
	defVfs := (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(defPtr))

	name = cabi.UniqueName("cksm")
	cname, allocErr := libc.CString(name)
	if allocErr != nil {
		tls.Close()
		return "", nil, fmt.Errorf("cksm: alloc VFS name: %w", allocErr)
	}

	cvfs := libc.Xmalloc(tls, libc.Tsize_t(unsafe.Sizeof(sqlite3.Tsqlite3_vfs{})))
	if cvfs == 0 {
		libc.Xfree(tls, cname)
		tls.Close()
		return "", nil, fmt.Errorf("cksm: alloc VFS struct: out of memory")
	}

	fs = &FS{
		name:            name,
		cname:           cname,
		cvfs:            cvfs,
		tls:             tls,
		pageSize:        int32(pageSize),
		wrappedVfsPtr:   defPtr,
		wrapName:        opts.WrapVFS,
		wrappedSzOsFile: defVfs.FszOsFile,
	}
	if err := fs.initIoMethods(); err != nil {
		// initIoMethods allocates an io-methods table via libc.Xmalloc;
		// failure means the table didn't land, but the cname + cvfs
		// allocations and the tls handle above are still live. Release
		// them so a long-running app that retries New() with degraded
		// memory doesn't leak per failed attempt.
		libc.Xfree(tls, cvfs)
		libc.Xfree(tls, cname)
		tls.Close()
		return "", nil, err
	}
	fs.token = registerFS(fs)

	ourVfs := (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(cvfs))
	// xDelete, xAccess and xFullPathname take pVfs, which a VFS implemented
	// in Go (vfs.Register, another of this module's VFSes) uses to find its
	// own state, so they are forwarded with the wrapped VFS's pointer rather
	// than copied. The rest ignore pVfs on every VFS this can wrap.
	*ourVfs = sqlite3.Tsqlite3_vfs{
		FiVersion:          1,
		FszOsFile:          defVfs.FszOsFile + int32(unsafe.Sizeof(perFileState{})),
		FmxPathname:        defVfs.FmxPathname,
		FpNext:             0,
		FzName:             cname,
		FpAppData:          fs.token,
		FxOpen:             cabi.FuncPointer(xOpenTrampoline),
		FxDelete:           cabi.FuncPointer(xDeleteTrampoline),
		FxAccess:           cabi.FuncPointer(xAccessTrampoline),
		FxFullPathname:     cabi.FuncPointer(xFullPathnameTrampoline),
		FxDlOpen:           defVfs.FxDlOpen,
		FxDlError:          defVfs.FxDlError,
		FxDlSym:            defVfs.FxDlSym,
		FxDlClose:          defVfs.FxDlClose,
		FxRandomness:       defVfs.FxRandomness,
		FxSleep:            defVfs.FxSleep,
		FxCurrentTime:      defVfs.FxCurrentTime,
		FxGetLastError:     defVfs.FxGetLastError,
		FxCurrentTimeInt64: defVfs.FxCurrentTimeInt64,
		FxSetSystemCall:    defVfs.FxSetSystemCall,
		FxGetSystemCall:    defVfs.FxGetSystemCall,
		FxNextSystemCall:   defVfs.FxNextSystemCall,
	}

	if rc := sqlite3.Xsqlite3_vfs_register(tls, cvfs, 0); rc != sqlite3.SQLITE_OK {
		unregisterFS(fs.token)
		if fs.ourIoMethods != nil {
			libc.Xfree(tls, uintptr(unsafe.Pointer(fs.ourIoMethods)))
		}
		if fs.ourIoMethodsNoShm != nil {
			libc.Xfree(tls, uintptr(unsafe.Pointer(fs.ourIoMethodsNoShm)))
		}
		libc.Xfree(tls, cvfs)
		libc.Xfree(tls, cname)
		tls.Close()
		return "", nil, fmt.Errorf("cksm: Xsqlite3_vfs_register rc=%d", rc)
	}
	return name, fs, nil
}

// Name returns the registered VFS name.
func (fs *FS) Name() string { return fs.name }

// Close unregisters the VFS. It refuses, with an error wrapping
// [vfs.ErrInUse], while the VFS is in use: a database opened through it still
// has files open, a connection this module's driver opened on it is still open
// (even an in-memory one, with no file), or another VFS wraps it. Close those
// first; the VFS stays usable. Idempotent once it has succeeded, and safe for
// concurrent use.
//
// The VFS's C struct, name and method tables are not freed, so a user Close
// could not see — such as a temp database another connection ATTACHed through
// it — gets an error from it afterwards rather than reading freed memory (a few
// hundred bytes per closed VFS).
func (fs *FS) Close() error {
	// The guard waits out an xOpen in progress and fails later ones; the
	// teardown runs once, under it. stateMu is not held, so a slow xOpen
	// being waited for does not stall New.
	var rc int32
	if !fs.guard.Close(func() bool {
		if !cabi.UnregisterIfUnused(fs.name,
			func() bool { return fileMap.Any(func(o *FS) bool { return o == fs }) },
			func() { rc = sqlite3.Xsqlite3_vfs_unregister(fs.tls, fs.cvfs) }) {
			return false
		}
		unregisterFS(fs.token)
		fs.tls.Close()
		if fs.wrapName != "" {
			cabi.ReleaseVFS(fs.wrapName)
		}
		return true
	}) {
		return fmt.Errorf("cksm: Close %q: %w", fs.name, vfs.ErrInUse)
	}
	if rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("cksm: Xsqlite3_vfs_unregister rc=%d", rc)
	}
	return nil
}

func isValidPageSize(n int) bool {
	if n < 512 || n > 65536 {
		return false
	}
	return n&(n-1) == 0
}

// compute is the SQLite cksumvfs Fletcher-style rolling 64-bit
// checksum: two interleaved 32-bit sums over the page's 8-byte
// little-endian words. Identical algorithm to the upstream cksumvfs
// extension; on-disk compatible.
func compute(a []byte) (cksm [8]byte) {
	var s1, s2 uint32
	for len(a) >= 8 {
		s1 += binary.LittleEndian.Uint32(a[0:4]) + s2
		s2 += binary.LittleEndian.Uint32(a[4:8]) + s1
		a = a[8:]
	}
	binary.LittleEndian.PutUint32(cksm[0:4], s1)
	binary.LittleEndian.PutUint32(cksm[4:8], s2)
	return cksm
}
