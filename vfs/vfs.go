package vfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"sync"
	"time"

	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
)

// FS is a read-only VFS registered by [New] or [NewReader]. Close unregisters
// it.
type FS struct {
	name   string
	mu     sync.Mutex
	closed bool
}

// Name returns the registered VFS name.
func (f *FS) Name() string { return f.name }

// Close unregisters the VFS. It refuses, with an error wrapping [ErrInUse],
// while the VFS is in use — a database opened through it still has files
// open, a connection this module's driver opened on it is still open, or
// another VFS wraps it; close those first. Closing a closed FS returns nil.
func (f *FS) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	if err := Unregister(f.name); err != nil {
		return err
	}
	f.closed = true
	return nil
}

// New registers f as a read-only SQLite VFS and returns the name to pass via
// the DSN ?vfs=<name> parameter, and the handle whose Close unregisters it.
// SQLite's file names are passed to f.Open as they are, so they must be valid
// io/fs paths ("seed.db", "data/seed.db"). Nothing is ever written: a journal
// or temp file cannot be created, and a hot journal next to the database
// fails the read with SQLITE_READONLY_ROLLBACK, as with mode=ro.
//
// A file is read through its io.ReaderAt if it has one, or else by seeking
// and reading. A file that has neither — an archive/zip entry, say — is
// read into memory in full on its first read, and served from there until
// the database closes it: one copy per open file, so a pool of several
// connections holds several.
//
// New is concurrency-safe; multiple calls register independent VFS instances.
// It is a [Register] of an adapter over f, so [FS.Close] has the close
// safety of [Unregister]: it refuses with [ErrInUse] while the VFS is in use.
func New(f fs.FS) (string, *FS, error) {
	if f == nil {
		return "", nil, errors.New("vfs: New: fs.FS is nil")
	}
	name := cabi.UniqueName("rovfs")
	if err := Register(name, &roVFS{fsys: f}); err != nil {
		return "", nil, err
	}
	return name, &FS{name: name}, nil
}

// NewReader registers an immutable single-file SQLite VFS backed by r,
// returning the DSN-ready VFS name and a handle. The caller MUST keep
// r alive (and its contents immutable) for as long as any database is
// open against the returned VFS. The reported file name within the VFS
// is "db" — open it via `?vfs=<name>&filename=db&mode=ro`, or just
// `file:db?vfs=<name>&mode=ro`.
//
// Common use: you have a database baked into memory (decompressed, or
// fetched from a network) and you want SQLite to read it without
// wrapping it in a synthetic fs.FS yourself. NewReader is the
// equivalent of ncruces' vfs/readervfs sub-package.
func NewReader(r io.ReaderAt, size int64) (string, *FS, error) {
	if r == nil {
		return "", nil, errors.New("vfs: NewReader: ReaderAt is nil")
	}
	if size < 0 {
		return "", nil, errors.New("vfs: NewReader: negative size")
	}
	return New(&readerFS{r: r, size: size})
}

// readerFS adapts an io.ReaderAt + size into a one-file fs.FS for [New].
// The single file is named "db".
type readerFS struct {
	r    io.ReaderAt
	size int64
}

func (rf *readerFS) Open(name string) (fs.File, error) {
	if name != "db" && name != "." {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &readerFile{rf: rf}, nil
}

// readerFile is the fs.File for the synthetic "db" entry. It carries
// a cursor for sequential Read calls and exposes ReadAt, which roFile
// prefers.
type readerFile struct {
	rf  *readerFS
	pos int64
}

func (f *readerFile) Stat() (fs.FileInfo, error) {
	return &readerInfo{size: f.rf.size}, nil
}

func (f *readerFile) Read(p []byte) (int, error) {
	if f.pos >= f.rf.size {
		return 0, io.EOF
	}
	n, err := f.rf.r.ReadAt(p, f.pos)
	f.pos += int64(n)
	return n, err
}

func (f *readerFile) ReadAt(p []byte, off int64) (int, error) {
	return f.rf.r.ReadAt(p, off)
}

func (f *readerFile) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = f.pos + offset
	case io.SeekEnd:
		abs = f.rf.size + offset
	default:
		return 0, errors.New("vfs: NewReader.Seek: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("vfs: NewReader.Seek: negative position")
	}
	f.pos = abs
	return abs, nil
}

func (f *readerFile) Close() error { return nil }

type readerInfo struct {
	size int64
}

func (i *readerInfo) Name() string       { return "db" }
func (i *readerInfo) Size() int64        { return i.size }
func (i *readerInfo) Mode() fs.FileMode  { return 0o444 }
func (i *readerInfo) ModTime() time.Time { return time.Time{} }
func (i *readerInfo) IsDir() bool        { return false }
func (i *readerInfo) Sys() any           { return nil }

// roVFS is the [VFS] that [New] registers: it opens SQLite's files from an
// io/fs.FS, read-only.
type roVFS struct{ fsys fs.FS }

func (v *roVFS) Open(name string, _ OpenFlags) (File, OpenFlags, error) {
	f, err := v.fsys.Open(name)
	if err != nil {
		return nil, 0, Errno(sqlite3.SQLITE_CANTOPEN)
	}
	// Reported read-only, SQLite never takes a write path to the file.
	return &roFile{f: f}, OpenReadOnly, nil
}

// Delete fails: nothing is deleted through a read-only file system. SQLite
// calls it without consulting the read-only flag, to remove a journal it no
// longer needs, and tolerates the failure.
func (v *roVFS) Delete(string, bool) error { return Errno(sqlite3.SQLITE_IOERR_DELETE) }

func (v *roVFS) Access(name string, op AccessOp) (bool, error) {
	if op == AccessReadWrite {
		return false, nil
	}
	_, err := fs.Stat(v.fsys, name)
	return err == nil, nil
}

// FullPathname returns name: names are resolved by the fs.FS.
func (v *roVFS) FullPathname(name string) (string, error) { return name, nil }

// roFile is a file of a [roVFS]. Reads use the file's io.ReaderAt if it has
// one, and otherwise seek and read under mu. A file that can do neither is
// read in full into buf, under mu, on the first read; bufErr keeps a failure
// of that read, since the file has been read past the start by then and a
// second attempt would buffer only the rest.
type roFile struct {
	NoLock
	f      fs.File
	mu     sync.Mutex
	buf    *bytes.Reader
	bufErr error
}

// ReadAt reads from the fs.FS file. Its error for a read that got everything up
// to the end becomes io.EOF, whatever it was: embed and testing/fstest, for two,
// answer a read that starts past the end with fs.ErrInvalid.
func (f *roFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.readAt(p, off)
	if err != nil && err != io.EOF {
		if size, serr := f.Size(); serr == nil && off+int64(n) >= size {
			return n, io.EOF
		}
	}
	return n, err
}

func (f *roFile) readAt(p []byte, off int64) (int, error) {
	if ra, ok := f.f.(io.ReaderAt); ok {
		return ra.ReadAt(p, off)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sk, ok := f.f.(io.Seeker)
	if !ok {
		// A sequential-only file: nothing short of reading it from the
		// start reaches off, so read it once.
		if f.buf == nil {
			if f.bufErr != nil {
				return 0, f.bufErr
			}
			b, err := io.ReadAll(f.f)
			if err != nil {
				f.bufErr = err
				return 0, err
			}
			f.buf = bytes.NewReader(b)
		}
		return f.buf.ReadAt(p, off)
	}
	if _, err := sk.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	// Not io.ReadFull: it reports the end of the file inside p as
	// io.ErrUnexpectedEOF, the same as a source that broke off early. Here the
	// first is the io.EOF a File returns and the second a failed read.
	n := 0
	for n < len(p) {
		m, err := f.f.Read(p[n:])
		n += m
		if err != nil && n < len(p) {
			return n, err
		}
	}
	return n, nil
}

func (f *roFile) WriteAt([]byte, int64) (int, error) { return 0, Errno(sqlite3.SQLITE_READONLY) }
func (f *roFile) Truncate(int64) error               { return Errno(sqlite3.SQLITE_READONLY) }

// Sync succeeds: a file nothing can write to is always in sync.
func (f *roFile) Sync(SyncFlags) error { return nil }

func (f *roFile) Size() (int64, error) {
	fi, err := f.f.Stat()
	if err != nil {
		return 0, Errno(sqlite3.SQLITE_IOERR_FSTAT)
	}
	return fi.Size(), nil
}

func (f *roFile) SectorSize() int                    { return 0 }
func (f *roFile) DeviceCharacteristics() DeviceFlags { return 0 }
func (f *roFile) Close() error                       { return f.f.Close() }
