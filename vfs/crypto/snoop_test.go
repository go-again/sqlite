package crypto_test

import (
	"bytes"
	"io"
	"io/fs"
	"sync"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/vfs"
)

// snoopVFS is an in-memory vfs.VFS to stack crypto on, so a test sees exactly
// the bytes crypto hands the layer below it: every write, with the open flags
// of the file it went to. Anonymous files (temp and transient databases, which
// SQLite opens with no name) never reach the OS, so this is the only way to
// inspect what a spill writes. Its files are not ShmFiles, so the dispatcher
// gives them the version-1 io-methods table, without shared memory.
//
// Single connection only: it embeds vfs.NoLock.
type snoopVFS struct {
	mu     sync.Mutex
	files  map[string]*snoopData
	writes []snoopWrite
	// onDelete, if set, runs at the start of Delete, before the file goes.
	onDelete func(name string)
}

type snoopWrite struct {
	flags vfs.OpenFlags
	data  []byte
}

type snoopData struct {
	mu   sync.Mutex
	data []byte
}

func newSnoopVFS() *snoopVFS { return &snoopVFS{files: map[string]*snoopData{}} }

// snapshot copies every named file's bytes, as a crash at this moment would
// leave them on disk.
func (v *snoopVFS) snapshot() map[string][]byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make(map[string][]byte, len(v.files))
	for name, d := range v.files {
		d.mu.Lock()
		out[name] = append([]byte(nil), d.data...)
		d.mu.Unlock()
	}
	return out
}

// newSnoopVFSFrom returns a snoopVFS holding the files of a snapshot.
func newSnoopVFSFrom(files map[string][]byte) *snoopVFS {
	v := newSnoopVFS()
	for name, b := range files {
		v.files[name] = &snoopData{data: append([]byte(nil), b...)}
	}
	return v
}

// register registers v under a test-unique name, unregistered at cleanup.
func (v *snoopVFS) register(t *testing.T) string {
	t.Helper()
	return v.registerAs(t, "snoop-"+t.Name())
}

func (v *snoopVFS) registerAs(t *testing.T, name string) string {
	t.Helper()
	if err := vfs.Register(name, v); err != nil {
		t.Fatalf("vfs.Register: %v", err)
	}
	t.Cleanup(func() { _ = vfs.Unregister(name) })
	return name
}

// wroteTo reports whether any write to a file opened with flag carried marker.
// A zero flag matches every file.
func (v *snoopVFS) wroteTo(flag vfs.OpenFlags, marker []byte) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, w := range v.writes {
		if (flag == 0 || w.flags.Has(flag)) && bytes.Contains(w.data, marker) {
			return true
		}
	}
	return false
}

// opened reports whether a file with flag was written at all.
func (v *snoopVFS) opened(flag vfs.OpenFlags) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, w := range v.writes {
		if w.flags.Has(flag) {
			return true
		}
	}
	return false
}

func (v *snoopVFS) Open(name string, flags vfs.OpenFlags) (vfs.File, vfs.OpenFlags, error) {
	if name == "" {
		return &snoopFile{v: v, flags: flags, d: &snoopData{}}, flags, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	d := v.files[name]
	if d == nil {
		if !flags.Has(vfs.OpenCreate) {
			return nil, 0, &vfs.VFSError{Code: sqlite3.SQLITE_CANTOPEN}
		}
		d = &snoopData{}
		v.files[name] = d
	}
	return &snoopFile{v: v, flags: flags, d: d}, flags, nil
}

func (v *snoopVFS) Delete(name string, _ bool) error {
	if v.onDelete != nil {
		v.onDelete(name)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.files[name]; !ok {
		return fs.ErrNotExist
	}
	delete(v.files, name)
	return nil
}

func (v *snoopVFS) Access(name string, _ vfs.AccessOp) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.files[name]
	return ok, nil
}

func (v *snoopVFS) FullPathname(name string) (string, error) { return name, nil }

type snoopFile struct {
	vfs.NoLock
	v     *snoopVFS
	flags vfs.OpenFlags
	d     *snoopData
}

func (f *snoopFile) ReadAt(p []byte, off int64) (int, error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if off >= int64(len(f.d.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.d.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *snoopFile) WriteAt(p []byte, off int64) (int, error) {
	f.v.mu.Lock()
	f.v.writes = append(f.v.writes, snoopWrite{flags: f.flags, data: append([]byte(nil), p...)})
	f.v.mu.Unlock()
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if end := off + int64(len(p)); end > int64(len(f.d.data)) {
		f.d.data = append(f.d.data, make([]byte, end-int64(len(f.d.data)))...)
	}
	copy(f.d.data[off:], p)
	return len(p), nil
}

func (f *snoopFile) Truncate(size int64) error {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if size < int64(len(f.d.data)) {
		f.d.data = f.d.data[:size]
	} else {
		f.d.data = append(f.d.data, make([]byte, size-int64(len(f.d.data)))...)
	}
	return nil
}

func (f *snoopFile) Sync(vfs.SyncFlags) error { return nil }

func (f *snoopFile) Size() (int64, error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	return int64(len(f.d.data)), nil
}

func (f *snoopFile) SectorSize() int                        { return 512 }
func (f *snoopFile) DeviceCharacteristics() vfs.DeviceFlags { return 0 }
func (f *snoopFile) Close() error                           { return nil }
