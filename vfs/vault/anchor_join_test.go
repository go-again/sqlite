package vault

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	sqlite "gosqlite.org"
)

// TestSecondOpenerAnchor: an Options.Anchor given by a second opener of a
// container already open in the process is checked, and advanced by commits
// made through it. It used to be ignored.
func TestSecondOpenerAnchor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchored.dbz")
	key := randKey(t)
	first, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key, Authenticate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	mustExec(t, first, `CREATE TABLE t(v)`)

	ahead := &memAnchor{gen: 1000}
	if err := openErr(path, Options{Key: key, Authenticate: true, Anchor: ahead}); !errors.Is(err, ErrRolledBack) {
		t.Fatalf("second opener whose anchor is ahead of the container: %v, want ErrRolledBack", err)
	}

	behind := &memAnchor{}
	second, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key, Authenticate: true, Anchor: behind})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	mustExec(t, second, `INSERT INTO t VALUES (1)`)
	if behind.gen == 0 {
		t.Fatal("a commit through the second opener did not advance its anchor")
	}
}

// goneAnchor is an anchor whose storage can go away.
type goneAnchor struct {
	memAnchor
	gone atomic.Bool
}

func (a *goneAnchor) StoreGeneration(g uint64) error {
	if a.gone.Load() {
		return errors.New("the anchor's storage is gone")
	}
	return a.memAnchor.StoreGeneration(g)
}

// valueAnchor is an anchor of a type == can't compare (it holds a slice).
type valueAnchor struct {
	m    *memAnchor
	tags []string
}

func (a valueAnchor) LoadGeneration() (uint64, error) { return a.m.LoadGeneration() }
func (a valueAnchor) StoreGeneration(g uint64) error  { return a.m.StoreGeneration(g) }

// TestSecondOpenerAnchorGoesWithIt: a second opener's anchor is advanced only
// while it is open. Once it closes, its anchor no longer takes part in the
// commits of the others, which a failing store would otherwise fail.
func TestSecondOpenerAnchorGoesWithIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchored.dbz")
	key := randKey(t)
	opts := Options{Key: key, Authenticate: true}
	first, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	mustExec(t, first, `CREATE TABLE t(v)`)

	for range 3 {
		joiner := &goneAnchor{}
		second, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key, Authenticate: true, Anchor: joiner})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, second, `INSERT INTO t VALUES (1)`)
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
		joiner.gone.Store(true)
		mustExec(t, first, `INSERT INTO t VALUES (2)`)
	}
	// An anchor == can't compare is held and dropped without a panic.
	second, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key, Authenticate: true, Anchor: valueAnchor{m: &memAnchor{}, tags: []string{"x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	c := liveContainer(t, path)
	c.mu.RLock()
	n := len(c.anchors)
	c.mu.RUnlock()
	if n != 0 {
		t.Fatalf("%d anchors held after their openers closed, want 0", n)
	}
}

// TestAnchorWaitsForDurableCommit: under synchronous=OFF a commit skips its
// fsyncs, and the anchor waits until it is made durable: a power loss could
// otherwise leave the file below the anchor, which then refuses it for good.
func TestAnchorWaitsForDurableCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "off.dbz")
	anchor := &memAnchor{}
	opts := Options{Key: randKey(t), Authenticate: true, Anchor: anchor}
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{Synchronous: sqlite.SynchronousOff}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (1)`)
	c := liveContainer(t, path)
	c.mu.RLock()
	gen, lag := c.committedGen, c.anchorLag
	c.mu.RUnlock()
	if got, _ := anchor.LoadGeneration(); got >= gen || !lag {
		t.Fatalf("anchor at %d (lag %v) after commits without fsync up to %d; want it behind", got, lag, gen)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if got, _ := anchor.LoadGeneration(); got != gen {
		t.Fatalf("anchor at %d after close, want %d", got, gen)
	}
	if err := openErr(path, opts); err != nil {
		t.Fatalf("reopen: %v", err)
	}
}
