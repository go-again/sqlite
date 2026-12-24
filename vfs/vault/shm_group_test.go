package vault

import (
	"path/filepath"
	"testing"

	"gosqlite.org/vfs"
)

// TestShmGroupPerContainer: the WAL-index key is process-wide, so every
// container must have one of its own. A shared container is keyed by its path;
// two unshared containers, which have none, used to both return "" and so
// would have shared one WAL index.
func TestShmGroupPerContainer(t *testing.T) {
	open := func() *mainFile {
		f, err := openMainOver(newCrashBacking(nil), false, defaultBlockSize, defaultPageSize, defaultSegEntries, CompressionDefault)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	a, b := open(), open()
	if a.ShmGroup() == "" || a.ShmGroup() == b.ShmGroup() {
		t.Errorf("unshared containers keyed %q and %q", a.ShmGroup(), b.ShmGroup())
	}

	v, err := NewVFS(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	f, _, err := v.Open(filepath.Join(t.TempDir(), "a.dbz"), vfs.OpenMainDB|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if got := f.(*mainFile).ShmGroup(); got != f.(*mainFile).c.name || got == "" {
		t.Errorf("shared container keyed %q, want its path %q", got, f.(*mainFile).c.name)
	}
}
