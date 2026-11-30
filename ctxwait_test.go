package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// These tests pin that a call waiting for a lock — under busy_timeout, or for
// a shared-cache lock — returns once its context is done instead of running
// out the full timeout. busy_timeout is 5 s and the context 200 ms, so a
// call finishing well under the timeout proves the context ended the wait.

const waitBound = 2500 * time.Millisecond

func ctxTestDB(t *testing.T, path, extra string) *sql.DB {
	t.Helper()
	db, err := sql.Open(DriverName, "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(DELETE)"+extra)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func seedT(t *testing.T, path string) {
	t.Helper()
	db := ctxTestDB(t, path, "")
	if _, err := db.Exec(`CREATE TABLE t(x INTEGER); INSERT INTO t VALUES (1),(2),(3)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
}

// holdShared keeps a reader's SHARED lock (rollback-journal mode) until the
// test ends, which makes any COMMIT wait.
func holdShared(t *testing.T, path string) {
	t.Helper()
	db := ctxTestDB(t, path, "")
	rows, err := db.Query(`SELECT x FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no row")
	}
	t.Cleanup(func() { rows.Close() })
}

// holdReserved keeps a write transaction open until the test ends, which
// makes any other writer wait.
func holdReserved(t *testing.T, path string) {
	t.Helper()
	db := ctxTestDB(t, path, "")
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(context.Background(), `BEGIN IMMEDIATE; INSERT INTO t VALUES (99)`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.ExecContext(context.Background(), `ROLLBACK`); c.Close() })
}

func assertCtxEnded(t *testing.T, what string, start time.Time, err error, want error) {
	t.Helper()
	if d := time.Since(start); d > waitBound {
		t.Fatalf("%s took %v — the wait ran on past the context (err %v)", what, d, err)
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s = %v, want %v", what, err, want)
	}
}

func TestBusyWaitEndsWithContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	seedT(t, path)
	holdReserved(t, path)
	db := ctxTestDB(t, path, "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := db.ExecContext(ctx, `INSERT INTO t VALUES (5)`)
	assertCtxEnded(t, "ExecContext under busy_timeout", start, err, context.DeadlineExceeded)
}

func TestCommitWaitEndsWithBeginTxContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	seedT(t, path)
	holdShared(t, path)
	db := ctxTestDB(t, path, "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (10)`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = tx.Commit()
	assertCtxEnded(t, "Commit waiting for a reader", start, err, context.DeadlineExceeded)

	// The connection is left clean: the transaction was rolled back.
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t WHERE x = 10`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("after the failed commit, rows with x=10 = %d (err %v), want 0", n, err)
	}
}

func TestRowsWaitEndsWithContext(t *testing.T) {
	for _, mode := range []string{"drain", "close"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			seedT(t, path)
			holdShared(t, path)
			db := ctxTestDB(t, path, "")
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			// An autocommit INSERT … RETURNING commits as its rows finish.
			rows, err := db.QueryContext(ctx, `INSERT INTO t VALUES (20),(21),(22) RETURNING x`)
			if err != nil {
				assertCtxEnded(t, "QueryContext", start, err, context.DeadlineExceeded)
				return
			}
			rows.Next()
			if mode == "close" {
				err = rows.Close()
			} else {
				for rows.Next() {
				}
				err = rows.Err()
				rows.Close()
			}
			assertCtxEnded(t, "Rows "+mode, start, err, context.DeadlineExceeded)
		})
	}
}

func TestDoneContextFailsFast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	seedT(t, path)
	holdReserved(t, path) // so BEGIN IMMEDIATE would otherwise wait 5 s
	db := ctxTestDB(t, path, "&_txlock=immediate")
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	if st, err := c.PrepareContext(ctx, `SELECT 1`); err == nil {
		st.Close()
		t.Fatal("PrepareContext with a done context succeeded, want context.Canceled")
	} else {
		assertCtxEnded(t, "PrepareContext(done ctx)", start, err, context.Canceled)
	}

	start = time.Now()
	if tx, err := c.BeginTx(ctx, nil); err == nil {
		_ = tx.Rollback()
		t.Fatal("BeginTx with a done context succeeded, want context.Canceled")
	} else {
		assertCtxEnded(t, "BeginTx(done ctx)", start, err, context.Canceled)
	}
}

// TestSharedCacheWaitEndsWithContext: with a shared cache, a statement waits
// for another connection's table lock (busy_timeout does not apply); that
// wait ends with the context, and a BEGIN waits for the lock rather than
// failing at once with SQLITE_LOCKED_SHAREDCACHE.
func TestSharedCacheWaitEndsWithContext(t *testing.T) {
	dsn := "file:ctxsc" + t.Name() + "?mode=memory&cache=shared&_txlock=immediate"
	open := func() *sql.DB {
		db, err := sql.Open(DriverName, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		return db
	}
	a, b := open(), open()
	if _, err := a.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	ca, err := a.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	if _, err := ca.ExecContext(context.Background(), `BEGIN IMMEDIATE; INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = b.ExecContext(ctx, `INSERT INTO t VALUES (2)`)
	assertCtxEnded(t, "shared-cache wait", start, err, context.DeadlineExceeded)

	// BEGIN waits for the other writer instead of failing with 262.
	released := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = ca.ExecContext(context.Background(), `COMMIT`)
		close(released)
	}()
	tx, err := b.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx on a shared cache with another writer = %v, want it to wait and succeed", err)
	}
	_ = tx.Rollback()
	<-released
}

// TestCanceledStopsStatementViaProgress pins the mechanism behind stopping a
// statement whose context is canceled before its VM starts (an interrupt
// SQLite would discard): while a cancelable call is in progress the progress
// handler checks the canceled flag and stops the statement.
func TestCanceledStopsStatementViaProgress(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	const long = `WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 50000000) SELECT count(*) FROM n`

	c.registerWaitConn()
	c.armCancelProgress()
	c.canceled.Store(1) // as the interrupt goroutine or busy callback would
	start := time.Now()
	_, err := c.QueryContext(context.Background(), long, nil)
	c.canceled.Store(0)
	c.disarmCancelProgress()
	if err == nil {
		t.Fatal("statement ran to completion with the call marked canceled")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("canceled statement took %v to stop", d)
	}

	// Disarmed, with no user handler, the slot is cleared: the flag no
	// longer matters.
	c.canceled.Store(1)
	defer c.canceled.Store(0)
	if _, err := c.ExecContext(context.Background(), `SELECT 1`, nil); err != nil {
		t.Fatalf("statement after disarm = %v, want nil", err)
	}
}

// TestUserProgressHandlerSharesSlot checks that a handler installed with
// SetProgressHandler keeps working across calls with a cancelable context,
// which share the same SQLite progress-handler slot.
func TestUserProgressHandlerSharesSlot(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	const q = `WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 200000) SELECT count(*) FROM n`
	calls := 0
	c.SetProgressHandler(100, func() bool { calls++; return false })

	run := func(ctx context.Context) {
		t.Helper()
		rows, err := c.QueryContext(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		dest := make([]driver.Value, 1)
		for rows.Next(dest) == nil {
		}
		rows.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run(ctx) // a cancelable call arms and disarms the shared slot
	afterCtx := calls
	if afterCtx == 0 {
		t.Fatal("user progress handler not called during a cancelable call")
	}
	run(context.Background()) // and the user's handler is still installed after
	if calls == afterCtx {
		t.Fatal("user progress handler was removed by a cancelable call")
	}

	c.SetProgressHandler(0, nil)
	before := calls
	run(context.Background())
	if calls != before {
		t.Fatal("progress handler still called after removal")
	}
}

// TestCancelDoesNotLeakIntoNextCall: with a user progress handler installed
// (so the progress slot stays set between calls), a call that ends because
// its context is done must not leave the next call — one without a cancelable
// context — interrupted.
func TestCancelDoesNotLeakIntoNextCall(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	c.SetProgressHandler(1, func() bool { return false })
	defer c.SetProgressHandler(0, nil)
	const long = `WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 50000000) SELECT count(*) FROM n`

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.ExecContext(ctx, long, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("long statement = %v, want DeadlineExceeded", err)
	}
	if _, err := c.ExecContext(context.Background(), `CREATE TABLE z(x)`, nil); err != nil {
		t.Fatalf("statement after a canceled call = %v, want nil", err)
	}
}

// TestCommitAfterCanceledStatementCommits: a statement in a transaction that
// ends with its context must not make the transaction's COMMIT report failure
// for a transaction it committed.
func TestCommitAfterCanceledStatementCommits(t *testing.T) {
	db := ctxTestDB(t, filepath.Join(t.TempDir(), "x.db"), "")
	if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	sc, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	if err := sc.Raw(func(dc any) error {
		c, _ := AsConn(dc)
		c.SetProgressHandler(1, func() bool { return false })
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	tx, err := sc.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES (77)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _ = tx.ExecContext(ctx, `WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 50000000) SELECT count(*) FROM n`)
	commitErr := tx.Commit()

	var n int
	if err := sc.QueryRowContext(context.Background(), `SELECT count(*) FROM t WHERE x = 77`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if commitErr != nil && n == 1 {
		t.Fatalf("Commit = %v, but the row was committed", commitErr)
	}
	if commitErr != nil {
		t.Fatalf("Commit = %v, want nil", commitErr)
	}
}

// TestQueryPrepareWaitEndsWithContext: QueryContext's prepare waits for a
// shared-cache schema lock under the call's context, as ExecContext does.
func TestQueryPrepareWaitEndsWithContext(t *testing.T) {
	dsn := "file:ctxqp" + t.Name() + "?mode=memory&cache=shared"
	open := func() *sql.DB {
		db, err := sql.Open(DriverName, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		return db
	}
	a, b := open(), open()
	if _, err := a.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	ca, err := a.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	// An uncommitted schema change holds the shared cache's schema lock, so
	// preparing any statement on b waits.
	if _, err := ca.ExecContext(context.Background(), `BEGIN; CREATE TABLE u(y)`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = ca.ExecContext(context.Background(), `ROLLBACK`) }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	rows, err := b.QueryContext(ctx, `SELECT * FROM t`)
	if err == nil {
		rows.Close()
	}
	assertCtxEnded(t, "QueryContext prepare wait", start, err, context.DeadlineExceeded)
}
