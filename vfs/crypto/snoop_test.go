package crypto_test

import (
	"bytes"
	"io"
	"io/fs"
	"math/rand/v2"
	"slices"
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
	// onDelete, if set, runs at the end of Delete, once the file is gone.
	onDelete func(name string)
	// ops logs every change to a named file, and test marks, in order, for
	// replaying the files as a crash would leave them (see replay).
	ops []snoopOp
	// devFlags is what every file reports from DeviceCharacteristics.
	devFlags vfs.DeviceFlags
}

// snoopOp is one logged change: a create ('c'), write ('w'), truncate ('t'),
// sync ('s') or delete ('d') of the named file, or a test mark ('m').
type snoopOp struct {
	kind byte
	name string
	off  int64
	data []byte
	mark int
}

func (v *snoopVFS) logOp(op snoopOp) {
	if op.name == "" && op.kind != 'm' {
		return // an anonymous temp file: never reopened, so no crash state
	}
	v.mu.Lock()
	v.ops = append(v.ops, op)
	v.mu.Unlock()
}

// mark logs a test mark between the file operations.
func (v *snoopVFS) mark(m int) { v.logOp(snoopOp{kind: 'm', mark: m}) }

// crashModel is how replay leaves the files at a crash.
type crashModel int

const (
	// processCrash keeps every completed write.
	processCrash crashModel = iota
	// powerLoss keeps each file as of its last sync.
	powerLoss
	// tornPowerLoss keeps each file as of its last sync, and fills every byte
	// written since with garbage, as a power loss mid-write can.
	tornPowerLoss
)

func (m crashModel) String() string {
	return [...]string{"process crash", "power loss", "torn power loss"}[m]
}

// replay returns the named files as a crash after the first n logged
// operations leaves them under model, with the marks logged before it.
// Creates and deletes, directory operations, are kept under every model.
func (v *snoopVFS) replay(n int, model crashModel) (files map[string][]byte, marks []int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	cur := map[string][]byte{}
	durable := map[string][]byte{}
	pending := map[string][]snoopOp{} // writes since the file's last sync
	for _, op := range v.ops[:n] {
		switch op.kind {
		case 'c':
			cur[op.name] = []byte{}
			durable[op.name] = []byte{}
			delete(pending, op.name)
		case 'w':
			cur[op.name] = writeAt(cur[op.name], op.off, op.data)
			pending[op.name] = append(pending[op.name], op)
		case 't':
			b := cur[op.name]
			if op.off < int64(len(b)) {
				b = b[:op.off]
			} else {
				b = append(b, make([]byte, op.off-int64(len(b)))...)
			}
			cur[op.name] = b
		case 's':
			durable[op.name] = append([]byte(nil), cur[op.name]...)
			delete(pending, op.name)
		case 'd':
			delete(cur, op.name)
			delete(durable, op.name)
			delete(pending, op.name)
		case 'm':
			marks = append(marks, op.mark)
		}
	}
	switch model {
	case processCrash:
		return cur, marks
	case tornPowerLoss:
		rng := rand.New(rand.NewPCG(uint64(n), 0)) //nolint:gosec // test garbage, not a secret
		for name, ws := range pending {
			b := durable[name]
			for _, w := range ws {
				garbage := make([]byte, len(w.data))
				for i := range garbage {
					garbage[i] = byte(rng.Uint32())
				}
				b = writeAt(b, w.off, garbage)
			}
			durable[name] = b
		}
	}
	return durable, marks
}

// opLog returns a copy of the logged operations.
func (v *snoopVFS) opLog() []snoopOp {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.ops)
}

// writeAt returns b with p written at off, growing b as needed.
func writeAt(b []byte, off int64, p []byte) []byte {
	if end := off + int64(len(p)); end > int64(len(b)) {
		b = append(b, make([]byte, end-int64(len(b)))...)
	}
	copy(b[off:], p)
	return b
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
		v.ops = append(v.ops, snoopOp{kind: 'c', name: name})
	}
	return &snoopFile{v: v, name: name, flags: flags, d: d}, flags, nil
}

func (v *snoopVFS) Delete(name string, _ bool) error {
	v.mu.Lock()
	if _, ok := v.files[name]; !ok {
		v.mu.Unlock()
		return fs.ErrNotExist
	}
	delete(v.files, name)
	v.ops = append(v.ops, snoopOp{kind: 'd', name: name})
	v.mu.Unlock()
	if v.onDelete != nil {
		v.onDelete(name)
	}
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
	name  string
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
	f.v.logOp(snoopOp{kind: 'w', name: f.name, off: off, data: append([]byte(nil), p...)})
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if end := off + int64(len(p)); end > int64(len(f.d.data)) {
		f.d.data = append(f.d.data, make([]byte, end-int64(len(f.d.data)))...)
	}
	copy(f.d.data[off:], p)
	return len(p), nil
}

func (f *snoopFile) Truncate(size int64) error {
	f.v.logOp(snoopOp{kind: 't', name: f.name, off: size})
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if size < int64(len(f.d.data)) {
		f.d.data = f.d.data[:size]
	} else {
		f.d.data = append(f.d.data, make([]byte, size-int64(len(f.d.data)))...)
	}
	return nil
}

func (f *snoopFile) Sync(vfs.SyncFlags) error {
	f.v.logOp(snoopOp{kind: 's', name: f.name})
	return nil
}

func (f *snoopFile) Size() (int64, error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	return int64(len(f.d.data)), nil
}

func (f *snoopFile) SectorSize() int                        { return 512 }
func (f *snoopFile) DeviceCharacteristics() vfs.DeviceFlags { return f.v.devFlags }
func (f *snoopFile) Close() error                           { return nil }
