package vault

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	sqlite "gosqlite.org"
)

// TestSynchronousOffCommits proves a transaction commits when it ends whatever
// the sync level: with synchronous=OFF SQLite never calls xSync on the main
// database, which used to be the container's only commit point, so every write
// was lost on close.
func TestSynchronousOffCommits(t *testing.T) {
	for _, jm := range []sqlite.JournalMode{sqlite.JournalDelete, sqlite.JournalTruncate, sqlite.JournalPersist, sqlite.JournalMemory, sqlite.JournalWAL, sqlite.JournalOff} {
		for _, sync := range []sqlite.Synchronous{sqlite.SynchronousOff, sqlite.SynchronousNormal, sqlite.SynchronousFull} {
			for _, locking := range []string{"NORMAL", "EXCLUSIVE"} {
				t.Run(fmt.Sprintf("%s/%s/%s", jm, sync, locking), func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "s.dbz")
					cfg := sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
						JournalMode: jm, Synchronous: sync,
						Extra: map[string]string{"locking_mode": locking},
					}}
					db, err := Open(context.Background(), cfg, Options{})
					if err != nil {
						t.Fatal(err)
					}
					mustExec(t, db, `CREATE TABLE t(x)`)
					mustExec(t, db, `INSERT INTO t VALUES (1), (2), (3)`)
					mustExec(t, db, `BEGIN; INSERT INTO t VALUES (4); ROLLBACK`)
					mustExec(t, db, `UPDATE t SET x = x * 10`)
					// The files as the process dying now would leave them: Close's own
					// commits must not be what makes the transactions last.
					crashed := filepath.Join(t.TempDir(), "crashed.dbz")
					copyDBFiles(t, path, crashed)
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					for _, p := range []string{path, crashed} {
						if n, sum := countSum(t, p); n != 3 || sum != 60 {
							t.Fatalf("%s: (count, sum) = (%d, %d), want (3, 60)", filepath.Base(p), n, sum)
						}
					}
				})
			}
		}
	}
}

// copyDBFiles copies the container at src and whatever sidecars it has to dst.
func copyDBFiles(t *testing.T, src, dst string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-journal"} {
		b, err := os.ReadFile(src + suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func countSum(t *testing.T, path string) (n, sum int) {
	t.Helper()
	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT count(*), coalesce(sum(x), 0) FROM t`).Scan(&n, &sum); err != nil {
		t.Fatalf("%s: %v", filepath.Base(path), err)
	}
	return n, sum
}

// failSyncOnce is a backing whose next Sync fails once armed.
type failSyncOnce struct {
	backing
	armed atomic.Bool
}

func (b *failSyncOnce) Sync() error {
	if b.armed.CompareAndSwap(true, false) {
		return errors.New("injected sync failure")
	}
	return b.backing.Sync()
}

// liveContainer returns the registered container of the open database at path.
func liveContainer(t *testing.T, path string) *container {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	containers.mu.Lock()
	defer containers.mu.Unlock()
	c := containers.m[abs]
	if c == nil {
		t.Fatalf("%s is not open", path)
	}
	return c
}

// TestCheckpointCommitFailureKeepsWAL: a checkpoint that could not commit the
// frames it copied must leave them in the WAL. SQLite ignores the error of the
// file control that ends the copy, and under synchronous=OFF makes no xSync
// after it, so a failed commit there used to let it count the frames as copied
// and empty the WAL: a crash then lost every transaction in it.
func TestCheckpointCommitFailureKeepsWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL, Synchronous: sqlite.SynchronousOff,
		Extra: map[string]string{"wal_autocheckpoint": "0"},
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `CREATE TABLE t(x)`)
	mustExec(t, db, `INSERT INTO t VALUES (1), (2), (3)`)

	c := liveContainer(t, path)
	fb := &failSyncOnce{backing: c.back}
	c.mu.Lock()
	c.back = fb
	c.mu.Unlock()
	fb.armed.Store(true)
	_, err = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	if err == nil {
		t.Fatal("a checkpoint whose commit failed reported success")
	}
	crashed := filepath.Join(t.TempDir(), "crashed.dbz")
	copyDBFiles(t, path, crashed)
	if n, sum := countSum(t, crashed); n != 3 || sum != 6 {
		t.Fatalf("after the failed checkpoint and a crash: (count, sum) = (%d, %d), want (3, 6)", n, sum)
	}

	// The next checkpoint commits and empties the WAL.
	mustExec(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() != 0 {
		t.Fatalf("-wal after a checkpoint that committed: %v, %v", fi, err)
	}
	crashed = filepath.Join(t.TempDir(), "crashed.dbz")
	copyDBFiles(t, path, crashed)
	if n, sum := countSum(t, crashed); n != 3 || sum != 6 {
		t.Fatalf("after the checkpoint and a crash: (count, sum) = (%d, %d), want (3, 6)", n, sum)
	}
}

// TestCheckpointCommitsOnce: a checkpoint commits the container once, not once
// when the copy ends and again at the xSync after it.
func TestCheckpointCommitsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "once.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path, MaxOpenConns: 1, Pragmas: sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL, Synchronous: sqlite.SynchronousNormal,
		Extra: map[string]string{"wal_autocheckpoint": "0"},
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `CREATE TABLE t(x)`)
	mustExec(t, db, `INSERT INTO t VALUES (1), (2), (3)`)
	c := liveContainer(t, path)
	gen := func() uint64 {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return c.committedGen
	}
	before := gen()
	mustExec(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if d := gen() - before; d != 1 {
		t.Fatalf("a checkpoint made %d commits, want 1", d)
	}
}
