package memdb_test

import (
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/memdb"
)

// TestMemdb_ConcurrentWritersSerialize pins that a shared database is locked
// like a file: connections of one pool that write at once take turns, so
// every acknowledged insert is there afterwards and the database stays
// intact. Without real locks each connection was granted EXCLUSIVE at once
// and they wrote over each other's pages.
func TestMemdb_ConcurrentWritersSerialize(t *testing.T) {
	name, fs, err := memdb.New(memdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	db, err := sql.Open(sqlite.DriverName, "file:/c.db?vfs="+name+"&_pragma=busy_timeout(20000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(`CREATE TABLE t(x BLOB)`); err != nil {
		t.Fatal(err)
	}

	const writers, each = 4, 100
	var acked atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for range writers {
		wg.Go(func() {
			for range each {
				if _, err := db.Exec(`INSERT INTO t VALUES (randomblob(500))`); err != nil {
					errs <- err
					continue
				}
				acked.Add(1)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("insert: %v", err)
	}

	var n int64
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != acked.Load() {
		t.Errorf("count(*) = %d, acknowledged inserts = %d", n, acked.Load())
	}
	var ic string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
		t.Errorf("integrity_check = %q, %v", ic, err)
	}
}

// TestMemdb_SharedDBOutlivesItsConnections pins that a shared database lives
// until FS.Close, not until its last connection closes: a pool that drops its
// idle connections, or a program that closes and reopens the *sql.DB, finds
// its data still there.
func TestMemdb_SharedDBOutlivesItsConnections(t *testing.T) {
	name, fs, err := memdb.New(memdb.Options{})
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
