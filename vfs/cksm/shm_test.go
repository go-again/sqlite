package cksm_test

import (
	"database/sql"
	"strings"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/cksm"
	"gosqlite.org/vfs/memdb"
	"gosqlite.org/vfs/mvcc"
)

// TestCksm_WrappedVFSWithoutShm pins that cksm offers WAL only when the VFS
// it wraps does. Over memdb or mvcc, which have no shared-memory methods,
// PRAGMA journal_mode=WAL used to report "wal" and the next statement called
// the wrapped file's missing xShmMap, killing the process.
func TestCksm_WrappedVFSWithoutShm(t *testing.T) {
	if raceEnabled {
		t.Skip("skipping under -race: see openDB skip note in cksm_test.go")
	}
	for _, tc := range []struct {
		kind string
		new  func() (string, func() error, error)
	}{
		{"memdb", func() (string, func() error, error) {
			n, fs, err := memdb.New(memdb.Options{})
			if err != nil {
				return "", nil, err
			}
			return n, fs.Close, nil
		}},
		{"mvcc", func() (string, func() error, error) {
			n, fs, err := mvcc.New(mvcc.Options{})
			if err != nil {
				return "", nil, err
			}
			return n, fs.Close, nil
		}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			inner, closeInner, err := tc.new()
			if err != nil {
				t.Fatal(err)
			}
			defer closeInner()
			name, fs, err := cksm.New(cksm.Options{WrapVFS: inner})
			if err != nil {
				t.Fatal(err)
			}
			defer fs.Close()

			db, err := sql.Open(sqlite.DriverName, "file:/w.db?vfs="+name)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			var mode string
			if err := db.QueryRow(`PRAGMA journal_mode = WAL`).Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if strings.EqualFold(mode, "wal") {
				t.Fatalf("journal_mode = %q over %s, which has no shared memory", mode, tc.kind)
			}
			if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("count: n=%d err=%v, want 1 <nil>", n, err)
			}
		})
	}
}
