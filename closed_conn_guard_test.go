package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"testing"
)

// Regression: Conn methods called after the connection closed passed a NULL
// sqlite3* and a released TLS into SQLite and crashed. Each now returns an
// error wrapping driver.ErrBadConn, or does nothing when it has no error.
func TestClosedConn_MethodsDoNotCrash(t *testing.T) {
	_, _, live := openFileConn(t, filepath.Join(t.TempDir(), "live.db"))
	db, sc, c := openFileConn(t, filepath.Join(t.TempDir(), "closed.db"))
	sc.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"SerializeSchema":         func() error { _, err := c.SerializeSchema("main"); return err },
		"OpenBlob":                func() error { _, err := c.OpenBlob("main", "t", "b", 1, false); return err },
		"CollationNeeded":         func() error { return c.CollationNeeded(func(*Conn, string) {}) },
		"AnyCollationNeeded":      func() error { return c.AnyCollationNeeded() },
		"SetDBConfig":             func() error { _, err := c.SetDBConfig(DBConfigForeignKeys, true); return err },
		"QueryDBConfig":           func() error { _, err := c.QueryDBConfig(DBConfigForeignKeys); return err },
		"CacheFlush":              func() error { return c.CacheFlush() },
		"EnableLoadExtension":     func() error { return c.EnableLoadExtension(true) },
		"LoadExtension":           func() error { return c.LoadExtension("x", "") },
		"EnableChecksums":         func() error { return c.EnableChecksums("main") },
		"SetFileControlInt":       func() error { _, err := c.SetFileControlInt("main", 0, 0); return err },
		"ResetCache":              func() error { return c.ResetCache("main") },
		"FileControlPersistWAL":   func() error { _, err := c.FileControlPersistWAL("main", -1); return err },
		"FileControlDataVersion":  func() error { _, err := c.FileControlDataVersion("main"); return err },
		"FileControlReserveBytes": func() error { _, err := c.FileControlReserveBytes("main", -1); return err },
		"RegisterFTS5Tokenizer": func() error {
			return c.RegisterFTS5Tokenizer("x", func([]string) (FTS5Tokenizer, error) { return nil, nil })
		},
		"SetTrace":              func() error { return c.SetTrace(nil) },
		"TableColumnMetadata":   func() error { _, err := c.TableColumnMetadata("main", "t", "x"); return err },
		"Status":                func() error { _, _, err := c.Status(DBStatusLookasideUsed, false); return err },
		"CreateModule":          func() error { return c.CreateModule("x", nil) },
		"CreateEponymousModule": func() error { return c.CreateEponymousModule("x", nil) },
		"DeclareVTab":           func() error { return c.DeclareVTab("CREATE TABLE x(y)") },
		"OverloadFunction":      func() error { return c.OverloadFunction("x", 1) },
		"CreateModuleSplit":     func() error { return c.CreateModuleSplit("x", nil, nil) },
		"RegisterRTreeGeometry": func() error { return c.RegisterRTreeGeometry("x", nil) },
		"RegisterRTreeQuery":    func() error { return c.RegisterRTreeQuery("x", nil) },
		"CreateSession":         func() error { _, err := c.CreateSession("main"); return err },
		"InvertChangeset":       func() error { _, err := c.InvertChangeset(nil); return err },
		"ConcatChangesets":      func() error { _, err := c.ConcatChangesets(nil, nil); return err },
		"ApplyChangeset":        func() error { return c.ApplyChangeset(nil) },
		"GetSnapshot":           func() error { _, err := c.GetSnapshot("main"); return err },
		"OpenSnapshot":          func() error { return c.OpenSnapshot("main", nil) },
		"SnapshotRecover":       func() error { return c.SnapshotRecover("main") },
		"WALCheckpoint":         func() error { _, _, err := c.WALCheckpoint("main", CheckpointPassive); return err },
		"WALAutoCheckpoint":     func() error { return c.WALAutoCheckpoint(100) },
		"Backup (closed dst)":   func() error { _, err := c.Backup("main", live, "main"); return err },
		"Backup (closed src)":   func() error { _, err := live.Backup("main", c, "main"); return err },
	} {
		if err := call(); !errors.Is(err, driver.ErrBadConn) {
			t.Errorf("%s on a closed connection: %v, want an error wrapping driver.ErrBadConn", name, err)
		}
	}

	c.SetProgressHandler(1, func() bool { return false })
	c.RegisterUpdateHook(func(int, string, string, int64) {})
	c.RegisterAuthorizer(func(int, string, string, string, string) int { return 0 })
	c.RegisterWALHook(nil)
	c.RegisterPreUpdateHook(func(SQLitePreUpdateData) {})
	c.RegisterCommitHook(func() int32 { return 0 })
	c.RegisterRollbackHook(func() {})
	if got := c.TxnState("main"); got != TxnNone {
		t.Errorf("TxnState = %v, want TxnNone", got)
	}
	if got := c.Filename("main"); got != "" {
		t.Errorf("Filename = %q, want empty", got)
	}
	if !c.AutoCommit() {
		t.Error("AutoCommit = false, want true")
	}
	if got := c.ErrorOffset(); got != -1 {
		t.Errorf("ErrorOffset = %d, want -1", got)
	}
}

// Regression: a ReadOnly transaction checked only statements, so a writable
// OpenBlob, Blob.WriteAt and ApplyChangeset wrote inside it.
func TestReadOnlyTx_RefusesBlobAndChangesetWrites(t *testing.T) {
	db, sc, c := openFileConn(t, filepath.Join(t.TempDir(), "ro.db"))
	defer db.Close()
	defer sc.Close()
	ctx := t.Context()
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(id INTEGER PRIMARY KEY, b BLOB); INSERT INTO t VALUES (1, x'00000000')`); err != nil {
		t.Fatal(err)
	}
	// A changeset that inserts a row, recorded on the same connection.
	sess, err := c.CreateSession("main")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Attach("t"); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO t VALUES (2, x'01')`); err != nil {
		t.Fatal(err)
	}
	cs, err := sess.Changeset()
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()
	if _, err := sc.ExecContext(ctx, `DELETE FROM t WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	early, err := c.OpenBlob("main", "t", "b", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	defer early.Close()

	tx, err := sc.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var ro *Error
	if _, err := c.OpenBlob("main", "t", "b", 1, true); !errors.As(err, &ro) || ro.Code() != 8 /* SQLITE_READONLY */ {
		t.Errorf("writable OpenBlob in a ReadOnly tx: %v, want SQLITE_READONLY", err)
	}
	if b, err := c.OpenBlob("main", "t", "b", 1, false); err != nil {
		t.Errorf("read-only OpenBlob in a ReadOnly tx: %v", err)
	} else {
		b.Close()
	}
	if _, err := early.WriteAt([]byte{1}, 0); !errors.As(err, &ro) {
		t.Errorf("Blob.WriteAt in a ReadOnly tx: %v, want SQLITE_READONLY", err)
	}
	if err := c.ApplyChangeset(cs); !errors.As(err, &ro) {
		t.Errorf("ApplyChangeset in a ReadOnly tx: %v, want SQLITE_READONLY", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sc.QueryRowContext(context.Background(), `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after the refused writes: n=%d err=%v, want 1", n, err)
	}
}
