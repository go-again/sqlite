package mvcc_test

import (
	"database/sql"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/mvcc"
)

// TestMVCC_CommitWithoutSync pins that a transaction is published when it
// commits, whatever the synchronous setting. With synchronous=OFF SQLite never
// syncs the database file, and publishing only at xSync lost every commit.
func TestMVCC_CommitWithoutSync(t *testing.T) {
	for _, sync := range []string{"off", "normal", "full"} {
		t.Run(sync, func(t *testing.T) {
			name, fs, err := mvcc.New(mvcc.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer fs.Close()
			dsn := "file:/s.db?vfs=" + name + "&_pragma=synchronous(" + sync + ")"
			db, err := sql.Open(sqlite.DriverName, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO t VALUES (1), (2)`); err != nil {
				t.Fatal(err)
			}

			// A second pool sees the commits too: they are in the shared store,
			// not only in the first connection's write buffer.
			other, err := sql.Open(sqlite.DriverName, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			var n int
			if err := other.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
				t.Fatalf("count from another pool: n=%d err=%v, want 2 <nil>", n, err)
			}
		})
	}
}

// TestMVCC_CommitInExclusiveLockingMode pins that a commit is published even
// when the writer never drops its lock (locking_mode=EXCLUSIVE), so other
// connections see it at once.
func TestMVCC_CommitInExclusiveLockingMode(t *testing.T) {
	name, fs, err := mvcc.New(mvcc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	w, err := sql.Open(sqlite.DriverName, "file:/x.db?vfs="+name+"&_pragma=synchronous(off)&_pragma=locking_mode(exclusive)")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetMaxOpenConns(1)
	if _, err := w.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	r, err := sql.Open(sqlite.DriverName, "file:/x.db?vfs="+name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var n int
	if err := r.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("count from a reader: n=%d err=%v, want 1 <nil>", n, err)
	}
}

// TestMVCC_RollbackPublishesNothing pins that a rolled-back transaction,
// including one big enough to spill pages to the store, publishes nothing:
// the database is as it was, and a reader whose snapshot predates the
// rollback can still write, which it could not had the rollback replaced
// the snapshot. With journal_mode=OFF SQLite cannot write the old pages
// back, so only the discarded write buffer keeps them.
func TestMVCC_RollbackPublishesNothing(t *testing.T) {
	for _, jm := range []string{"memory", "off"} {
		t.Run(jm, func(t *testing.T) {
			name, fs, err := mvcc.New(mvcc.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer fs.Close()
			open := func() *sql.DB {
				db, err := sql.Open(sqlite.DriverName, "file:/rb.db?vfs="+name+
					"&_pragma=cache_size(2)&_pragma=synchronous(off)&_pragma=journal_mode("+jm+")")
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				t.Cleanup(func() { db.Close() })
				return db
			}
			db, reader := open(), open()
			if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
				t.Fatal(err)
			}
			rtx, err := reader.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer rtx.Rollback()
			var n int
			if err := rtx.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("reader before: n=%d err=%v, want 1 <nil>", n, err)
			}

			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200) INSERT INTO t SELECT randomblob(1000) FROM n`); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}

			if _, err := rtx.Exec(`INSERT INTO t VALUES (2)`); err != nil {
				t.Fatalf("write from a snapshot taken before the rollback: %v", err)
			}
			if err := rtx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
				t.Fatalf("count after rollback: n=%d err=%v, want 2 <nil>", n, err)
			}
			var ic string
			if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
				t.Fatalf("integrity_check = %q, %v", ic, err)
			}
		})
	}
}

// TestMVCC_SharedDBOutlivesItsConnections pins that a shared database lives
// until FS.Close, not until its last connection closes.
func TestMVCC_SharedDBOutlivesItsConnections(t *testing.T) {
	name, fs, err := mvcc.New(mvcc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	dsn := "file:/r.db?vfs=" + name
	db, err := sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (7)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = sql.Open(sqlite.DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var x int
	if err := db.QueryRow(`SELECT x FROM t`).Scan(&x); err != nil || x != 7 {
		t.Fatalf("after reopening: x=%d err=%v, want 7 <nil>", x, err)
	}
}
