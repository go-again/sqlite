package crypto

import (
	"fmt"
	"sync"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
	"gosqlite.org/vfs"
)

// Cipher selects the encryption mode.
type Cipher int

const (
	// Adiantum is the default. 32-byte key, length-preserving
	// tweakable wide-block cipher (XChaCha12 + Poly1305 + NH + AES).
	// Pure Go via lukechampine.com/adiantum.
	Adiantum Cipher = iota
	// AESXTS is AES-XTS-256. 64-byte key = two AES-256 keys.
	// Backed by golang.org/x/crypto/xts. For compliance regimes
	// that mandate AES.
	AESXTS
)

// String renders a Cipher as a human label suitable for logs and
// table-driven tests. The values match the canonical names used
// throughout the package's docs.
func (c Cipher) String() string {
	switch c {
	case Adiantum:
		return "Adiantum"
	case AESXTS:
		return "AES-XTS"
	}
	return fmt.Sprintf("Cipher(%d)", int(c))
}

// Options configures [New].
type Options struct {
	// Key is the raw cipher key. Length depends on Cipher: 32 bytes
	// for Adiantum, 64 bytes for AES-XTS-256. New() takes a
	// defensive copy, so the caller is free to zero or reuse the
	// slice as soon as New returns. For multi-recipient encryption (a
	// wrapped key, no shared secret) and authenticated/tamper-evident
	// storage, use gosqlite.org/vfs/vault instead.
	Key []byte

	// Cipher picks the mode. Defaults to Adiantum.
	Cipher Cipher

	// PageSize is the main database's cipher unit, and should be the
	// database's PRAGMA page_size. Defaults to 4096 (SQLite's default).
	// Must be a power of two between 512 and 65536 inclusive. It is part
	// of the on-disk format: reopen a database with the PageSize it was
	// written with, or every read decrypts garbage and SQLite reports
	// "file is not a database". [Open] sets page_size to it for a new
	// database; with [New], put _pragma=page_size(N) in the DSN.
	//
	// Keep the two equal. A larger page_size works: each page spans
	// several units. A smaller one works too, more slowly: every page
	// write rewrites the whole unit, neighbor pages included. The VFS
	// reports the unit as the sector size, so SQLite treats every page of
	// a unit as written whenever one is: it journals them all in a
	// rollback journal mode, which the crash tests cover, and writes them
	// all to the WAL in WAL mode, which multiplies WAL writes by
	// PageSize/page_size.
	PageSize int

	// Recorder, if non-nil, receives one OnRead / OnWrite event per
	// xRead / xWrite trampoline invocation. See [Recorder] and
	// [NewSlogRecorder]. Nil means no recording.
	Recorder Recorder

	// WrapVFS is the name of an existing registered VFS that this
	// crypto VFS should layer on top of (the wrapped VFS receives our
	// post-encryption pages and is responsible for actually putting
	// them on disk). Empty means wrap the system default VFS, which
	// is the standalone-encryption case. The VFS this one wraps decides
	// whether WAL is available: this VFS offers SQLite shared memory only
	// for a file whose wrapped methods have it, so over memdb or mvcc
	// journal_mode=WAL keeps the rollback journal (outside
	// locking_mode=EXCLUSIVE, where SQLite needs no shared memory).
	//
	// For checksummed and encrypted storage, wrap this VFS with
	// [gosqlite.org/vfs/cksm] (cksm.Options.WrapVFS set to this VFS's
	// name), so cksm checksums the plaintext page and this VFS encrypts
	// it, checksum included. The reverse, WrapVFS set to a cksm VFS,
	// never checksums: cksm sees only ciphertext, which never carries the
	// SQLite header cksm turns itself on by.
	WrapVFS string
}

// FS is a registered encryption VFS. Each [New] returns a distinct
// FS; call Close to unregister and release resources.
type FS struct {
	name  string
	cname uintptr // libc-allocated C-string copy of name
	cvfs  uintptr // libc-allocated Tsqlite3_vfs we registered
	tls   *libc.TLS
	// cipher is built once in New from the raw key and never mutated, so the io
	// trampolines read it without synchronization — it is published before the VFS
	// is registered, which happens-before any open and therefore any I/O.
	cipher   PageCipher
	pageSize int32
	recorder Recorder // optional; nil = no observability
	token    uintptr  // registry handle, stored in pVfs->FpAppData

	// ioMethods (version 1) and ioMethodsShm (version 2, with the xShm*
	// methods) live in their own libc allocation rather than inline on
	// FS. Go's checkptr (-race) is happier when the methods tables are a
	// discrete allocation than a field inside a larger struct — modernc's
	// transpiled lib does pointer arithmetic against the table
	// internally. xOpen picks one per file (see initIoMethods).
	ioMethods    *sqlite3.Tsqlite3_io_methods
	ioMethodsShm *sqlite3.Tsqlite3_io_methods

	// wrappedVfsPtr is the Tsqlite3_vfs we forward xOpen to. With
	// Options.WrapVFS == "" this is the system default VFS; with a
	// non-empty WrapVFS it is whatever Xsqlite3_vfs_find returned for
	// that name (typically another vfs/cksm or vfs/crypto).
	wrappedVfsPtr uintptr
	// wrapName is the name of the VFS this one wraps when it is not the
	// default, counted as in use (cabi.AcquireVFS) until Close so it cannot
	// close underneath this one.
	wrapName string
	// guard orders xOpen against Close.
	guard cabi.OpenGuard
	// wrappedSzOsFile is the wrapped VFS's szOsFile. Our perFileState
	// lives at this offset from pFile, so each chained layer can find
	// its own slot without colliding with the layer beneath it.
	wrappedSzOsFile int32
}

const defaultPageSize = 4096

// stateMu serializes [New] so libc TLS setup and the global VFS
// registration table aren't raced.
var stateMu sync.Mutex

// fsRegistry maps the opaque token stored in pVfs->FpAppData back to
// the *FS that owns the cipher. Promoted into [cabi.Registry] so the four VFS sub-packages
// share one copy of the lookup machinery.
var fsRegistry = cabi.NewRegistry[FS]()

func registerFS(fs *FS) uintptr { return fsRegistry.Register(fs) }
func lookupFS(tok uintptr) *FS  { return fsRegistry.Lookup(tok) }
func unregisterFS(tok uintptr)  { fsRegistry.Unregister(tok) }

// New registers an encryption VFS and returns its name (slot into a
// DSN as `?vfs=<name>`), a handle for cleanup, and any error.
//
// Each call registers a distinct VFS. Calls from multiple goroutines
// are safe — a package-level mutex serializes them. Adiantum
// (default) and AES-XTS-256 are both supported.
func New(opts Options) (name string, fs *FS, err error) {
	pageSize := opts.PageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if !isValidPageSize(pageSize) {
		return "", nil, fmt.Errorf("crypto: invalid PageSize %d (must be power of two in [512, 65536])", pageSize)
	}
	cipher, err := NewCipher(opts.Cipher, opts.Key)
	if err != nil {
		return "", nil, err
	}

	stateMu.Lock()
	defer stateMu.Unlock()

	tls := libc.NewTLS()
	// Find the VFS to wrap: by name when WrapVFS is set, otherwise the
	// system default. Wrapping a named VFS is what lets crypto layer
	// on top of vfs/cksm (cksm registers as "cksmN"; pass that name
	// here).
	var defaultVfsPtr uintptr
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
			return "", nil, fmt.Errorf("crypto: alloc WrapVFS name: %w", allocErr)
		}
		defaultVfsPtr = sqlite3.Xsqlite3_vfs_find(tls, cName)
		libc.Xfree(tls, cName)
		if defaultVfsPtr == 0 {
			tls.Close()
			return "", nil, fmt.Errorf("crypto: WrapVFS %q not registered", opts.WrapVFS)
		}
	} else {
		// The default VFS may be one vfs.Register installed with
		// WithMakeDefault: count as its user too, so it cannot close
		// underneath this one (undone below if New fails). Finding it and
		// counting it is one step, so it cannot close in between.
		defaultVfsPtr, opts.WrapVFS = cabi.AcquireRegisteredVFS(tls, 0)
		if defaultVfsPtr == 0 {
			tls.Close()
			return "", nil, fmt.Errorf("crypto: no default VFS registered")
		}
		defer func() {
			if err != nil {
				cabi.ReleaseVFS(opts.WrapVFS)
			}
		}()
	}
	defaultVfs := (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(defaultVfsPtr))

	name = cabi.UniqueName("crypto")
	cname, allocErr := libc.CString(name)
	if allocErr != nil {
		tls.Close()
		return "", nil, fmt.Errorf("crypto: alloc VFS name: %w", allocErr)
	}

	cvfs := libc.Xmalloc(tls, libc.Tsize_t(unsafe.Sizeof(sqlite3.Tsqlite3_vfs{})))
	if cvfs == 0 {
		libc.Xfree(tls, cname)
		tls.Close()
		return "", nil, fmt.Errorf("crypto: alloc VFS struct: out of memory")
	}

	fs = &FS{
		name:            name,
		cname:           cname,
		cvfs:            cvfs,
		tls:             tls,
		cipher:          cipher,
		pageSize:        int32(pageSize),
		recorder:        opts.Recorder,
		wrappedVfsPtr:   defaultVfsPtr,
		wrapName:        opts.WrapVFS,
		wrappedSzOsFile: defaultVfs.FszOsFile,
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
		FszOsFile:          defaultVfs.FszOsFile + int32(unsafe.Sizeof(perFileState{})),
		FmxPathname:        defaultVfs.FmxPathname,
		FpNext:             0,
		FzName:             cname,
		FpAppData:          fs.token,
		FxOpen:             cabi.FuncPointer(xOpenTrampoline),
		FxDelete:           cabi.FuncPointer(xDeleteTrampoline),
		FxAccess:           cabi.FuncPointer(xAccessTrampoline),
		FxFullPathname:     cabi.FuncPointer(xFullPathnameTrampoline),
		FxDlOpen:           defaultVfs.FxDlOpen,
		FxDlError:          defaultVfs.FxDlError,
		FxDlSym:            defaultVfs.FxDlSym,
		FxDlClose:          defaultVfs.FxDlClose,
		FxRandomness:       defaultVfs.FxRandomness,
		FxSleep:            defaultVfs.FxSleep,
		FxCurrentTime:      defaultVfs.FxCurrentTime,
		FxGetLastError:     defaultVfs.FxGetLastError,
		FxCurrentTimeInt64: defaultVfs.FxCurrentTimeInt64,
		FxSetSystemCall:    defaultVfs.FxSetSystemCall,
		FxGetSystemCall:    defaultVfs.FxGetSystemCall,
		FxNextSystemCall:   defaultVfs.FxNextSystemCall,
	}

	if rc := sqlite3.Xsqlite3_vfs_register(tls, cvfs, 0); rc != sqlite3.SQLITE_OK {
		unregisterFS(fs.token)
		libc.Xfree(tls, uintptr(unsafe.Pointer(fs.ioMethods)))
		libc.Xfree(tls, cvfs)
		libc.Xfree(tls, cname)
		tls.Close()
		return "", nil, fmt.Errorf("crypto: Xsqlite3_vfs_register rc=%d", rc)
	}
	return name, fs, nil
}

// Name returns the registered VFS name, the same string returned as
// the first value from [New]. Useful when a caller wants to thread
// just the *FS around (e.g. via dependency injection) and build the
// DSN at the point of sql.Open.
func (fs *FS) Name() string { return fs.name }

// Close unregisters the VFS. It refuses, with an error wrapping
// [vfs.ErrInUse], while the VFS is in use: a database opened through it still
// has files open, a connection this module's driver opened on it is still open
// (even an in-memory one, with no file), or another VFS wraps it. Close those
// first; the VFS stays usable. Idempotent once it has succeeded, and safe for
// concurrent use.
//
// The VFS's C struct, name and method table are not freed, so a user Close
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
		return fmt.Errorf("crypto: Close %q: %w", fs.name, vfs.ErrInUse)
	}
	// fs.cipher is deliberately not zeroed: a trampoline that resolved this
	// *FS just before Close may still use it, and the threat model excludes
	// live-memory attacks (see doc.go); the GC reclaims it with the *FS.
	if rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("crypto: Xsqlite3_vfs_unregister rc=%d", rc)
	}
	return nil
}

func isValidPageSize(n int) bool {
	if n < 512 || n > 65536 {
		return false
	}
	return n&(n-1) == 0
}
