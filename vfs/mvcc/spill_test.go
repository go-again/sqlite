package mvcc_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/mvcc"
)

// openSpill opens a shared mvcc database with a page cache small enough that
// a large transaction spills: SQLite writes dirty pages to the VFS mid
// transaction, drops them from its cache, and reads them back from the VFS.
func openSpill(t *testing.T, opts string) *sql.DB {
	t.Helper()
	name, fs, err := mvcc.New(mvcc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqlite.DriverName, "file:/spill.db?vfs="+name+opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		if err := fs.Close(); err != nil {
			t.Error(err)
		}
	})
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA cache_size=10"); err != nil {
		t.Fatal(err)
	}
	return db
}

func integrity(t *testing.T, db *sql.DB) {
	t.Helper()
	var s string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s != "ok" {
		t.Fatalf("integrity_check: %.300s", s)
	}
}

// TestMVCC_SpilledPagesReadBack: a page the writer wrote to the VFS earlier in
// the same transaction reads back as written, not as it was in the snapshot
// the transaction started from. (GitHub go-again/sqlite#1: the read merged
// the snapshot over the writer's buffer, so a spilled page came back old and
// the commit corrupted the database.)
func TestMVCC_SpilledPagesReadBack(t *testing.T) {
	db := openSpill(t, "")
	pad := strings.Repeat("x", 500)
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		if _, err := tx.Exec("INSERT INTO t VALUES(?, ?)", i, "old"+pad); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE t SET v = 'new' || ?", pad); err != nil {
		t.Fatal(err)
	}
	var stale int
	if err := tx.QueryRow("SELECT count(*) FROM t WHERE v <> 'new' || ?", pad).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Errorf("inside the transaction %d rows read back as before the UPDATE", stale)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	integrity(t, db)
}

// TestMVCC_CopyAndClearInOneTransaction is the shape of go-again/sqlite#1: a
// transaction copies a table into another table of the same database and
// deletes the source, under auto_vacuum=INCREMENTAL, after a transaction that
// rewrote every row.
func TestMVCC_CopyAndClearInOneTransaction(t *testing.T) {
	db := openSpill(t, "&_pragma=auto_vacuum(INCREMENTAL)")
	pad := strings.Repeat("z", 1000)
	for _, q := range []string{
		"CREATE TABLE kv(id TEXT PRIMARY KEY, n INTEGER, payload BLOB)",
		"CREATE TABLE scratch(id TEXT PRIMARY KEY, n INTEGER, payload BLOB)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(queries ...string) {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range queries {
			if _, err := tx.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		if _, err := tx.Exec("INSERT INTO kv VALUES(?, ?, ?)", fmt.Sprintf("m/%05d", i), i, pad); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		exec("UPDATE kv SET n = n + 1, payload = payload || 'y'")
		exec("DELETE FROM scratch", "INSERT INTO scratch SELECT id, n, payload FROM kv", "DELETE FROM kv")
		integrity(t, db)
		exec("INSERT INTO kv SELECT id, n, payload FROM scratch")
		integrity(t, db)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM kv").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1000 {
		t.Errorf("kv has %d rows, want 1000", n)
	}
}
