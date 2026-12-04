package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	sqlite3 "modernc.org/sqlite/lib"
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
	if _, err := tx.ExecContext(ctx, `WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 50000000) SELECT count(*) FROM n`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("long statement = %v, want DeadlineExceeded (the setup this test needs)", err)
	}
	commitErr := tx.Commit()

	var n int
	if err := sc.QueryRowContext(context.Background(), `SELECT count(*) FROM t WHERE x = 77`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if commitErr != nil || n != 1 {
		t.Fatalf("Commit = %v with %d committed rows, want nil and 1", commitErr, n)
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
	// Run the query aside so a regression — a wait that ignores ctx — fails
	// the test instead of hanging it: the lock is only released by the
	// deferred ROLLBACK above.
	done := make(chan error, 1)
	go func() {
		rows, err := b.QueryContext(ctx, `SELECT * FROM t`)
		if err == nil {
			rows.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		assertCtxEnded(t, "QueryContext prepare wait", start, err, context.DeadlineExceeded)
	case <-time.After(waitBound):
		_, _ = ca.ExecContext(context.Background(), `ROLLBACK`) // unblock the query
		<-done
		t.Fatalf("QueryContext prepare wait ran past its context (%v)", waitBound)
	}
}

// TestAutocommitWriteNotReportedCanceledAfterCommit: an autocommit write (or a
// COMMIT sent as SQL) whose context ends just as it commits must not report
// the context's error for a write that is durable. The commit hook cancels the
// context and waits for the interrupt to be delivered, so it lands after the
// commit decision.
func TestAutocommitWriteNotReportedCanceledAfterCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(c *conn, ctx context.Context) error
	}{
		{"autocommit INSERT", func(c *conn, ctx context.Context) error {
			_, err := c.ExecContext(ctx, `INSERT INTO t VALUES (1)`, nil)
			return err
		}},
		{"COMMIT as SQL", func(c *conn, ctx context.Context) error {
			if _, err := c.ExecContext(context.Background(), `BEGIN; INSERT INTO t VALUES (1)`, nil); err != nil {
				return err
			}
			_, err := c.ExecContext(ctx, `COMMIT`, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, c := withSQLite3Conn(t, filepath.Join(t.TempDir(), "x.db"))
			if _, err := c.ExecContext(context.Background(), `CREATE TABLE t(x)`, nil); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.RegisterCommitHook(func() int32 {
				cancel()
				waitInterrupted(c)
				return 0
			})
			err := tc.run(c, ctx)
			c.RegisterCommitHook(nil)

			var n int64
			rows, qerr := c.QueryContext(context.Background(), `SELECT count(*) FROM t`, nil)
			if qerr != nil {
				t.Fatal(qerr)
			}
			dest := []driver.Value{nil}
			if err := rows.Next(dest); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			n = dest[0].(int64)
			if n == 1 && err != nil {
				t.Fatalf("write is durable but reported %v", err)
			}
			if n != 1 {
				t.Fatalf("row count %d (err %v), want the write committed", n, err)
			}
		})
	}
}

// TestCanceledCallDoesNotInterruptOpenRows: a streaming export iterates rows
// on one connection and enriches each with a lookup bounded by its own
// timeout. One lookup times out. SQLite clears an interrupt only once no
// statement is active, so unless the driver takes back the interrupt it fired
// for the lookup, the open Rows and every later lookup fail with it too.
func TestCanceledCallDoesNotInterruptOpenRows(t *testing.T) {
	db := ctxTestDB(t, filepath.Join(t.TempDir(), "x.db"), "")
	if _, err := db.Exec(`CREATE TABLE orders(id INTEGER PRIMARY KEY);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 10) INSERT INTO orders SELECT i FROM n`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sc, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	rows, err := sc.QueryContext(ctx, `SELECT id FROM orders ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen, timedOut := 0, 0
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		seen++
		q := `SELECT ? * 2`
		if id == 3 {
			q = `SELECT ? + (WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 50000000) SELECT count(*) FROM n)`
		}
		timeout := time.Minute // only order 3's lookup is meant to time out
		if id == 3 {
			timeout = 50 * time.Millisecond
		}
		lctx, cancel := context.WithTimeout(ctx, timeout)
		var v int
		err := sc.QueryRowContext(lctx, q, id).Scan(&v)
		cancel()
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded) && id == 3:
			timedOut++
		default:
			t.Fatalf("lookup for order %d = %v; only order 3's lookup should time out", id, err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("outer rows failed after another call's timeout: %v", err)
	}
	if seen != 10 || timedOut != 1 {
		t.Fatalf("saw %d orders (%d timed out), want 10 with 1 timeout", seen, timedOut)
	}
}

// waitInterrupted waits, for up to a few seconds, until the interrupt fired
// for c's canceled call has reached SQLite. It runs inside a callback, so it
// cannot fail the test itself; the caller's assertions do.
func waitInterrupted(c *conn) {
	db := (*sqlite3.Tsqlite3)(unsafe.Pointer(c.db))
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if atomic.LoadInt32(&db.Fu1.FisInterrupted) != 0 {
			return
		}
	}
}

func countT(t *testing.T, c *Conn) int64 {
	t.Helper()
	rows, err := c.QueryContext(context.Background(), `SELECT count(*) FROM t`, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	dest := []driver.Value{nil}
	if err := rows.Next(dest); err != nil {
		t.Fatal(err)
	}
	return dest[0].(int64)
}

// TestScriptCutShortReportsCancel: a multi-statement Exec whose context ends
// after its first statement commits must not report success — the rest of
// the script never ran.
func TestScriptCutShortReportsCancel(t *testing.T) {
	_, _, c := withSQLite3Conn(t, filepath.Join(t.TempDir(), "x.db"))
	if _, err := c.ExecContext(context.Background(), `CREATE TABLE t(x)`, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.RegisterCommitHook(func() int32 {
		cancel()
		waitInterrupted(c)
		return 0
	})
	_, err := c.ExecContext(ctx, `INSERT INTO t VALUES (1); INSERT INTO t VALUES (2); INSERT INTO t VALUES (3)`, nil)
	c.RegisterCommitHook(nil)
	n := countT(t, c)
	if n == 3 {
		t.Fatalf("the whole script ran (err %v); the cancel did not stop it", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("script stopped after %d of 3 statements but reported %v, want context.Canceled", n, err)
	}
}

// TestCanceledWriteReportsWhatHappened: a write with RETURNING whose context
// ends while it runs is either rolled back and reported as canceled, or saved
// and reported as a success — never saved and reported as canceled. Both the
// Exec path (which drains the RETURNING rows) and the Query path are covered.
func TestCanceledWriteReportsWhatHappened(t *testing.T) {
	for _, q := range []string{
		`INSERT INTO t VALUES (cancel_now(1)) RETURNING x`,
		`INSERT INTO t VALUES (1) RETURNING cancel_now(x)`,
		`INSERT INTO t SELECT cancel_now(v) FROM (SELECT 1 v UNION ALL SELECT 2 UNION ALL SELECT 3) RETURNING x`,
		`INSERT INTO t SELECT v FROM (SELECT 1 v UNION ALL SELECT 2 UNION ALL SELECT 3) RETURNING cancel_now(x)`,
	} {
		for _, path := range []string{"exec", "query"} {
			t.Run(path+"/"+q, func(t *testing.T) {
				_, _, c := withSQLite3Conn(t, filepath.Join(t.TempDir(), "x.db"))
				if _, err := c.ExecContext(context.Background(), `CREATE TABLE t(x)`, nil); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if err := c.RegisterFunc("cancel_now", func(v int64) int64 {
					cancel()
					waitInterrupted(c)
					return v
				}, false); err != nil {
					t.Fatal(err)
				}
				var err error
				if path == "exec" {
					_, err = c.ExecContext(ctx, q, nil)
				} else {
					var r driver.Rows
					if r, err = c.QueryContext(ctx, q, nil); err == nil {
						if cerr := r.Close(); cerr != nil {
							t.Fatalf("closing the rows: %v", cerr)
						}
					}
				}
				n := countT(t, c)
				switch {
				case err == nil && n == 0:
					t.Fatal("reported success but nothing was saved")
				case err != nil && n != 0:
					t.Fatalf("saved %d rows but reported %v", n, err)
				case err != nil && !errors.Is(err, context.Canceled):
					t.Fatalf("err = %v, want context.Canceled", err)
				}
			})
		}
	}
}

// TestNestedCancelDoesNotStopOuter: SQL run from a Go function on the same
// connection, with its own context that ends, must not stop the outer
// statement, whose context is still live.
func TestNestedCancelDoesNotStopOuter(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	if err := c.RegisterFunc("inner_times_out", func(v int64) int64 {
		if v != 1 {
			return v
		}
		ictx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := c.RegisterFunc("cancel_inner", func() int64 {
			cancel()
			waitInterrupted(c)
			return 0
		}, false); err != nil {
			panic(err)
		}
		r, err := c.QueryContext(ictx, `SELECT cancel_inner()`, nil)
		if err == nil {
			r.Close()
		}
		return v
	}, false); err != nil {
		t.Fatal(err)
	}
	outer, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows, err := c.QueryContext(outer,
		`WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v < 20000) SELECT sum(inner_times_out(v)) FROM n`, nil)
	if err != nil {
		t.Fatalf("outer statement: %v", err)
	}
	defer rows.Close()
	dest := []driver.Value{nil}
	if err := rows.Next(dest); err != nil {
		t.Fatalf("outer statement stopped by the inner call's cancel: %v", err)
	}
	if got := dest[0].(int64); got != 20000*20001/2 {
		t.Fatalf("sum = %d", got)
	}
}
