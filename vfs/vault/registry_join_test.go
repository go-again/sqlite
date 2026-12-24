package vault

import (
	"context"
	"errors"
	"testing"

	sqlite "gosqlite.org"
)

// TestReadOnlyThenReadWriteOpen: a read-write open of a path this process holds
// read-only is refused at the open, with ErrBusy. It used to share the read-only
// container, and every write on it failed with SQLITE_IOERR_WRITE.
func TestReadOnlyThenReadWriteOpen(t *testing.T) {
	path := makeHolderDB(t)
	ro, err := Open(context.Background(), sqlite.Config{Path: path, Mode: sqlite.ModeReadOnly}, Options{Key: holderKey})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.QueryRow(`SELECT count(*) FROM t`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	rw, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: holderKey})
	if err == nil {
		_, err = rw.Exec(`INSERT INTO t VALUES (2)`)
		_ = rw.Close()
		t.Fatalf("read-write open beside a read-only one: opened, and the insert gave %v; want ErrBusy at the open", err)
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("read-write open beside a read-only one: %v, want ErrBusy", err)
	}
	// The other way round shares the container.
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	rw, err = Open(context.Background(), sqlite.Config{Path: path}, Options{Key: holderKey})
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	mustExec(t, rw, `INSERT INTO t VALUES (2)`)
	ro, err = Open(context.Background(), sqlite.Config{Path: path, Mode: sqlite.ModeReadOnly}, Options{Key: holderKey})
	if err != nil {
		t.Fatalf("read-only open beside a read-write one: %v", err)
	}
	if n := rowCountQuery(t, ro); n != 2 {
		t.Fatalf("read-only open sees %d rows, want 2", n)
	}
}

func rowCountQuery(t *testing.T, db *sqlite.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestCompactLogicalKeepsConcurrentWrite: an opener that comes while
// CompactLogical has the source open is refused with ErrBusy. It used to join the
// source's container, and the rename threw its committed write away.
func TestCompactLogicalKeepsConcurrentWrite(t *testing.T) {
	path := makeHolderDB(t)
	var joinErr error
	testHookCompactLogicalCopied = func() {
		db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: holderKey})
		if err == nil {
			_, err = db.Exec(`INSERT INTO t VALUES (2)`)
			err = errors.Join(err, db.Close())
		}
		joinErr = err
	}
	defer func() { testHookCompactLogicalCopied = nil }()
	if err := CompactLogical(sqlite.Config{Path: path}, Options{Key: holderKey}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(joinErr, ErrBusy) {
		t.Fatalf("open during CompactLogical: %v, want ErrBusy (rows after it: %d)", joinErr, countRows(t, path, Options{Key: holderKey}))
	}
}
