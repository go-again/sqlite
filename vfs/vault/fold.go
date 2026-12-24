package vault

import (
	"errors"
	"fmt"
	"os"

	sqlite "gosqlite.org"
	"gosqlite.org/internal/cabi"
	"gosqlite.org/vfs"
)

// foldSidecars brings into the container at path what an earlier session left
// beside it: committed transactions still in the -wal, and a hot -journal. The
// offline operations read and rewrite the container file alone, so without this a
// rewrite under a new data key leaves a -wal nothing can decrypt, and one under the
// same key loses track of it.
//
// It opens the database through a vault VFS with kc, which recovers the -wal or
// plays the journal back as any open does, checkpoints with TRUNCATE and closes.
// The close removes the -wal; a -journal that is left over is not hot after that
// open and is removed too. It does nothing when there is no -wal and no -journal
// with anything in it: an empty one, as journal_mode=TRUNCATE leaves, is only
// removed. kc must be able to write the database (in writer mode, a WriteAs of its
// current writers).
func foldSidecars(path string, kc keyConfig) error {
	if !exists(path+"-wal") && !nonEmpty(path+"-journal") {
		if err := os.Remove(path + "-journal"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := checkpointClosed(path, kc); err != nil {
		return fmt.Errorf("vault: fold the -wal / -journal of %q into it first: %w", path, err)
	}
	if err := os.Remove(path + "-journal"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if fi, err := os.Stat(path + "-wal"); err == nil {
		if fi.Size() != 0 {
			return fmt.Errorf("vault: %q still has a -wal after a checkpoint", path)
		}
		if err := os.Remove(path + "-wal"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// checkpointClosed opens the database at path through a vault VFS with kc, reads
// it (which recovers a -wal or plays a hot journal back), checkpoints the WAL with
// TRUNCATE and closes it.
func checkpointClosed(path string, kc keyConfig) error {
	v := &VFS{
		name:       cabi.UniqueName("vault"),
		blockSize:  defaultBlockSize,
		pageSize:   defaultPageSize,
		segEntries: defaultSegEntries,
		keyCfg:     kc,
	}
	if err := vfs.Register(v.name, v); err != nil {
		return err
	}
	// Only the open is bounded, as sqlite.Open's ping is: the checkpoint copies the
	// whole -wal, however long that takes.
	openCtx, cancel := boundedOpenContext()
	db, err := sqlite.Open(openCtx, sqlite.Config{
		Path: path, VFS: v.name, VFSCloser: v, MaxOpenConns: 1,
		Pragmas: sqlite.Pragmas{Extra: map[string]string{"mmap_size": "0"}},
	})
	cancel()
	if err != nil {
		v.cipherMu.Lock()
		if v.mainOpenErr != nil {
			err = v.mainOpenErr
		}
		v.cipherMu.Unlock()
		_ = v.Close()
		return err
	}
	var n, busy, logFrames, done int
	err = db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n)
	if err == nil {
		err = db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done)
	}
	if err == nil && busy != 0 {
		err = errors.New("the checkpoint could not finish")
	}
	return errors.Join(err, db.Close())
}

// requireNoWAL refuses a database whose -wal holds anything: committed
// transactions an operation reading the container file alone would leave out.
// A -journal needs no such check. The container commits each transaction whole,
// so a hot journal only holds pages of one it never committed: playing it back
// would restore what the container already holds.
func requireNoWAL(path string) error {
	if nonEmpty(path + "-wal") {
		return fmt.Errorf("vault: %q has a -wal with transactions not yet in the container (left by a session that did not close cleanly, or written by an open since); open and close it first", path)
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func nonEmpty(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Size() > 0
}
