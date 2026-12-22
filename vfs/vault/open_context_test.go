package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite "gosqlite.org"
	"gosqlite.org/internal/cabi"
	"gosqlite.org/vfs"
)

type countingCloser struct{ n int }

func (c *countingCloser) Close() error { c.n++; return nil }

// flipContext reports itself live for its first `live` Err calls and done with
// err from then on, closing Done at the same moment — a deterministic way to
// end a context at a chosen step instead of racing a timer.
type flipContext struct {
	live int
	err  error

	mu    sync.Mutex
	calls int
	done  chan struct{}
	once  sync.Once
}

func newFlipContext(live int, err error) *flipContext {
	return &flipContext{live: live, err: err, done: make(chan struct{})}
}

func (c *flipContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *flipContext) Value(any) any               { return nil }
func (c *flipContext) Done() <-chan struct{}       { return c.done }

func (c *flipContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls <= c.live {
		return nil
	}
	c.once.Do(func() { close(c.done) })
	return c.err
}

func (c *flipContext) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// stackContext is live until it is consulted from inside a function whose name
// ends in target, and done (with context.Canceled) from then on. It ends a
// context at an exact point of an open — "the first time X checks it" — without
// depending on how many checks come before.
type stackContext struct {
	target string

	mu      sync.Mutex
	flipped bool
	done    chan struct{}
}

func newStackContext(target string) *stackContext {
	return &stackContext{target: target, done: make(chan struct{})}
}

func (c *stackContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *stackContext) Value(any) any               { return nil }
func (c *stackContext) Done() <-chan struct{}       { return c.done }

func (c *stackContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.flipped && calledFrom(c.target) {
		c.flipped = true
		close(c.done)
	}
	if c.flipped {
		return context.Canceled
	}
	return nil
}

func (c *stackContext) Flipped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flipped
}

func calledFrom(target string) bool {
	pc := make([]uintptr, 128)
	frames := runtime.CallersFrames(pc[:runtime.Callers(3, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, target) {
			return true
		}
		if !more {
			return false
		}
	}
}

// vfsNameProbe records the unique-name counter NewVFS draws from. Its check
// fails the test if, since the probe, any name was drawn or the vault VFS the
// next NewVFS would have registered exists. Tests here do not run in parallel.
func vfsNameProbe(t *testing.T) func() {
	t.Helper()
	counter := func() uint64 {
		n, err := strconv.ParseUint(strings.TrimPrefix(cabi.UniqueName("probe"), "probe"), 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := counter()
	return func() {
		t.Helper()
		if name := fmt.Sprintf("vault%x", start+1); func() bool { _, ok := vfs.Find(name); return ok }() {
			t.Fatalf("VFS %q left registered", name)
		}
		if got := counter(); got != start+1 {
			t.Fatalf("%d VFS name(s) drawn since the probe, want none", got-start-1)
		}
	}
}

// requireEmptyDir fails if dir has any entry — the snapshot working dir lives
// under Options.TempDir.
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("%s holds %d entries (first %q), want none", dir, len(ents), ents[0].Name())
	}
}

func doneContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// TestOpenDoneContext: under a context that is already done, Open returns
// before registering a VFS or creating the file, the error matches ctx.Err(),
// and a caller-supplied VFSCloser is closed.
func TestOpenDoneContext(t *testing.T) {
	ctx := doneContext()
	path := filepath.Join(t.TempDir(), "app.dbz")
	c := &countingCloser{}
	check := vfsNameProbe(t)
	db, err := Open(ctx, sqlite.Config{Path: path, VFSCloser: c}, Options{Key: bytes.Repeat([]byte{7}, 32)})
	if err == nil {
		db.Close()
		t.Fatal("Open succeeded under a done context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want one matching context.Canceled", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
	}
	check()
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times, want 1", c.n)
	}
}

// TestOpenSnapshotDoneContext: under a context that is already done,
// OpenSnapshot returns before it creates a working dir or the file, the error
// matches ctx.Err(), an existing compressed file is untouched, and a
// caller-supplied VFSCloser is closed.
func TestOpenSnapshotDoneContext(t *testing.T) {
	ctx := doneContext()
	dir := t.TempDir()
	tmp := t.TempDir()

	t.Run("fresh", func(t *testing.T) {
		path := filepath.Join(dir, "fresh.db.az")
		c := &countingCloser{}
		check := vfsNameProbe(t)
		db, err := OpenSnapshot(ctx, sqlite.Config{Path: path, VFSCloser: c}, Options{TempDir: tmp})
		if err == nil {
			db.Close()
			t.Fatal("OpenSnapshot succeeded under a done context")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want one matching context.Canceled", err)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("OpenSnapshot left a file at cfg.Path (stat: %v)", statErr)
		}
		requireEmptyDir(t, tmp)
		check()
		if c.n != 1 {
			t.Fatalf("VFSCloser closed %d times, want 1", c.n)
		}
	})

	t.Run("existing", func(t *testing.T) {
		path := writeCompressedDB(t, dir, 1, CompressionDefault)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c := &countingCloser{}
		if _, err := OpenSnapshot(ctx, sqlite.Config{Path: path, VFSCloser: c}, Options{TempDir: tmp}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want one matching context.Canceled", err)
		}
		requireEmptyDir(t, tmp)
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Fatal("a cancelled OpenSnapshot changed cfg.Path")
		}
		if c.n != 1 {
			t.Fatalf("VFSCloser closed %d times, want 1", c.n)
		}
	})
}

// writeCompressedDB writes a database compressed at level holding about mb MiB
// of incompressible rows, so inflating it takes many chunks.
func writeCompressedDB(t *testing.T, dir string, mb int, level Compression) string {
	t.Helper()
	path := filepath.Join(dir, fmt.Sprintf("data-%dmb-l%d.db.az", mb, level))
	db, err := OpenSnapshot(context.Background(), sqlite.Config{Path: path}, Options{Level: level, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	fillRandom(t, db, mb)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeRawDB writes a plain SQLite database of about mb MiB, which
// OpenSnapshot adopts by copying it raw.
func writeRawDB(t *testing.T, dir string, mb int) string {
	t.Helper()
	path := filepath.Join(dir, fmt.Sprintf("raw-%dmb.db", mb))
	db, err := sqlite.Open(context.Background(), sqlite.Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	fillRandom(t, db, mb)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func fillRandom(t *testing.T, db *sqlite.DB, mb int) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE t (v BLOB)`)
	row := make([]byte, 64<<10)
	for range mb * 16 {
		rand.Read(row)
		mustExec(t, db, `INSERT INTO t VALUES (?)`, row)
	}
}

// inflationFixtures are an 8 MiB database stored three ways, one per inflate
// path, each checked to be what its name says.
func inflationFixtures(t *testing.T) []struct{ name, path string } {
	t.Helper()
	dir := t.TempDir()
	fx := []struct{ name, path string }{
		{"zstd", writeCompressedDB(t, dir, 8, CompressionDefault)},
		{"lz4", writeCompressedDB(t, dir, 8, CompressionFastest)},
		{"raw copy", writeRawDB(t, dir, 8)},
	}
	magic := map[string][]byte{
		"zstd":     {0x28, 0xB5, 0x2F, 0xFD},
		"lz4":      {0x04, 0x22, 0x4D, 0x18},
		"raw copy": []byte(sqliteMagic[:4]),
	}
	for _, f := range fx {
		if got := header(t, f.path, 4); !bytes.Equal(got, magic[f.name]) {
			t.Fatalf("%s fixture starts % x, want % x", f.name, got, magic[f.name])
		}
	}
	return fx
}

// inflateChecks inflates path under a context that never ends and returns how
// many times inflate consulted it — the baseline a cancelled inflation must stop
// well short of.
func inflateChecks(t *testing.T, path string) (checks int, size int64) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "data.db")
	ctx := newFlipContext(1<<30, context.Canceled)
	if err := inflate(ctx, path, work, 0); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(work)
	if err != nil {
		t.Fatal(err)
	}
	return ctx.Calls(), fi.Size()
}

// TestInflationHonoursContext: a context that ends while an 8 MiB file inflates
// — zstd, LZ4 and raw copy — stops the inflation between chunks. The context
// ends after a fixed number of checks, so nothing depends on timing; the
// decoders' read-ahead varies the exact count, so each case asserts the
// inflation stopped well short of the checks a full one makes.
func TestInflationHonoursContext(t *testing.T) {
	for _, fx := range inflationFixtures(t) {
		fullChecks, fullSize := inflateChecks(t, fx.path)
		if fullChecks < 12 {
			t.Fatalf("%s: a full inflation checks ctx only %d times; fixture too small", fx.name, fullChecks)
		}

		// A deadline expiring during OpenSnapshot's inflation: the error matches
		// context.DeadlineExceeded, the working dir is gone, the destination is
		// byte-identical and the caller's VFSCloser is closed.
		t.Run("OpenSnapshot/"+fx.name, func(t *testing.T) {
			before, err := os.ReadFile(fx.path)
			if err != nil {
				t.Fatal(err)
			}
			tmp := t.TempDir()
			c := &countingCloser{}
			// One check before the working dir exists, then two inside inflate.
			ctx := newFlipContext(3, context.DeadlineExceeded)
			db, err := OpenSnapshot(ctx, sqlite.Config{Path: fx.path, VFSCloser: c}, Options{TempDir: tmp})
			if err == nil {
				db.Close()
				t.Fatal("OpenSnapshot succeeded past its deadline")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want one matching context.DeadlineExceeded", err)
			}
			if !strings.Contains(err.Error(), "inflate") {
				t.Fatalf("err = %v, want it to come from the inflation", err)
			}
			if got := ctx.Calls(); got > fullChecks/2 {
				t.Fatalf("ctx checked %d times, a full inflation %d: the inflation did not stop early", got, fullChecks)
			}
			requireEmptyDir(t, tmp)
			if after, _ := os.ReadFile(fx.path); !bytes.Equal(before, after) {
				t.Fatal("a cancelled inflation changed the destination")
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times, want 1", c.n)
			}
		})

		// inflate itself leaves a partial working copy well short of the full one.
		t.Run("inflate/"+fx.name, func(t *testing.T) {
			work := filepath.Join(t.TempDir(), "data.db")
			ctx := newFlipContext(2, context.Canceled)
			if err := inflate(ctx, fx.path, work, 0); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want one matching context.Canceled", err)
			}
			part, err := os.Stat(work)
			if err != nil {
				t.Fatal(err)
			}
			if part.Size() > fullSize/2 {
				t.Fatalf("partial working copy is %d of %d bytes; inflation did not stop early", part.Size(), fullSize)
			}
		})
	}
}

// TestOpenCancelledDuringContainerLoad: Open's context ends exactly when the
// first connection's container load first consults it. The open fails with an
// error matching context.Canceled (carried out of SQLite by mainOpenErr), the
// VFS is unregistered, the caller's VFSCloser is closed and the file is
// byte-identical.
func TestOpenCancelledDuringContainerLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.dbz")
	key := bytes.Repeat([]byte{7}, 32)
	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	ctx := newStackContext(".newContainerOver")
	c := &countingCloser{}
	db, err = Open(ctx, sqlite.Config{Path: path, VFSCloser: c}, Options{Key: key})
	if err == nil {
		db.Close()
		t.Fatal("Open succeeded although its context ended during the container load")
	}
	if !ctx.Flipped() {
		t.Fatal("the container load never consulted the open's context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want one matching context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "vault: open") {
		t.Fatalf("err = %v, want the container's own open error", err)
	}
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times, want 1", c.n)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("a cancelled open changed the file")
	}
	// Nothing was left registered or open: the same file opens normally.
	db, err = Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key})
	if err != nil {
		t.Fatalf("reopen after a cancelled open: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("reopen: n=%d err=%v", n, err)
	}
}

// TestOpenContextNotRetained: cancelling Open's context after it returns leaves
// the handle usable — including a new pooled connection, whose container open
// would see a retained context.
func TestOpenContextNotRetained(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.dbz")
	ctx, cancel := context.WithCancel(context.Background())
	db, err := Open(ctx, sqlite.Config{Path: path}, Options{Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	mustExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`)
	bg := context.Background()
	var conns []interface{ Close() error }
	for range 3 {
		sc, err := db.Conn(bg)
		if err != nil {
			t.Fatalf("new conn after cancel: %v", err)
		}
		var n int
		if err := sc.QueryRowContext(bg, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("query on new conn after cancel: n=%d err=%v", n, err)
		}
		conns = append(conns, sc)
	}
	for _, sc := range conns {
		sc.Close()
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// A reopen, on which the container is loaded afresh, works too.
	db, err = Open(bg, sqlite.Config{Path: path}, Options{Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("reopen: n=%d err=%v", n, err)
	}
}

// TestOpenSnapshotContextNotRetained: cancelling OpenSnapshot's context after it
// returns leaves the handle usable, and the recompression at Close still runs.
func TestOpenSnapshotContextNotRetained(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db.az")
	ctx, cancel := context.WithCancel(context.Background())
	db, err := OpenSnapshot(ctx, sqlite.Config{Path: path}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	mustExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`)
	sc, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("new conn after cancel: %v", err)
	}
	sc.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if !isCompressed(t, path) {
		t.Fatal("Close did not recompress after the open's context was cancelled")
	}
}

// TestVFSOpenHonoursOpenContext: while an Open is in progress, the main-DB open
// stops before it touches the file once that Open's context is done, and the
// failure is what Open reports (mainOpenErr) — matching ctx.Err().
func TestVFSOpenHonoursOpenContext(t *testing.T) {
	v, err := NewVFS(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	v.cipherMu.Lock()
	v.openCtx = doneContext()
	v.cipherMu.Unlock()

	path := filepath.Join(t.TempDir(), "app.dbz")
	if _, _, err := v.Open(path, vfs.OpenMainDB|vfs.OpenReadWrite|vfs.OpenCreate); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want one matching context.Canceled", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the main-DB open created the file (stat: %v)", statErr)
	}
	v.cipherMu.Lock()
	mainErr := v.mainOpenErr
	v.cipherMu.Unlock()
	if !errors.Is(mainErr, context.Canceled) {
		t.Fatalf("mainOpenErr = %v, want one matching context.Canceled", mainErr)
	}
}

// TestNewContainerOverHonoursContext: loading an existing container stops
// between reads once kc.ctx is done, closing the backing.
func TestNewContainerOverHonoursContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for live := range 4 {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		ctx := newFlipContext(live, context.Canceled)
		_, err = newContainerOver(fileBacking{f}, true, defaultBlockSize, defaultPageSize, defaultSegEntries, CompressionDefault, keyConfig{ctx: ctx})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("live=%d: err = %v, want one matching context.Canceled", live, err)
		}
		if _, err := f.Stat(); err == nil {
			t.Fatalf("live=%d: backing left open", live)
		}
	}
}

// TestOpenOwnsCallerVFSCloser: Open and OpenSnapshot keep a caller-supplied
// VFSCloser alongside their own teardown — closed once by db.Close, after it —
// and close it on an error return.
func TestOpenOwnsCallerVFSCloser(t *testing.T) {
	ctx := context.Background()
	openers := []struct {
		name string
		open func(sqlite.Config, Options) (*sqlite.DB, error)
	}{
		{"Open", func(c sqlite.Config, o Options) (*sqlite.DB, error) { return Open(ctx, c, o) }},
		{"OpenSnapshot", func(c sqlite.Config, o Options) (*sqlite.DB, error) { return OpenSnapshot(ctx, c, o) }},
	}
	for _, op := range openers {
		t.Run(op.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.dbz")
			c := &countingCloser{}
			db, err := op.open(sqlite.Config{Path: path, VFSCloser: c}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `CREATE TABLE t(x)`)
			if c.n != 0 {
				t.Fatalf("VFSCloser closed %d times while the handle is open", c.n)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times by db.Close, want 1", c.n)
			}
			if !isCompressed(t, path) {
				t.Fatal("the opener's own teardown did not run")
			}

			c = &countingCloser{}
			if _, err := op.open(sqlite.Config{Path: sqlite.InMemory, VFSCloser: c}, Options{}); err == nil {
				t.Fatal("opener accepted an in-memory path")
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times on an error return, want 1", c.n)
			}
		})
	}
}

// TestNewContainerOverEmptyFileNotInterrupted: a new (empty) file's
// initialisation is never cut short by the open's context, so a cancelled open
// cannot leave an empty file it created behind.
func TestNewContainerOverEmptyFileNotInterrupted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.dbz")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := newContainerOver(fileBacking{f}, false, defaultBlockSize, defaultPageSize, defaultSegEntries, CompressionDefault, keyConfig{ctx: doneContext()})
	if err != nil {
		t.Fatalf("initialising an empty file under a done context: %v", err)
	}
	ct.refs = 1
	if err := ct.release(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		t.Fatalf("the empty file was not initialised (stat: %v, %v)", fi, err)
	}
}

// TestCompactLogicalIgnoresVFSCloser: CompactLogical opens the database for
// itself; a Config.VFSCloser is not its to close, as before the openers took a
// context.
func TestCompactLogicalIgnoresVFSCloser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	c := &countingCloser{}
	if err := CompactLogical(sqlite.Config{Path: path, VFSCloser: c}, Options{}); err != nil {
		t.Fatal(err)
	}
	if c.n != 0 {
		t.Fatalf("CompactLogical closed the VFSCloser %d times, want 0", c.n)
	}
}
