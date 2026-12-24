package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"

	sqlite3 "modernc.org/sqlite/lib"
)

type tx struct {
	c *conn
	// ctx is the context given to BeginTx. database/sql documents it as in
	// use until the transaction is committed or rolled back, so Commit's
	// wait for a lock ends once it is done.
	ctx context.Context
}

// errReadOnlyTx is the error of a statement that writes, run in a ReadOnly
// transaction.
var errReadOnlyTx = &Error{msg: "sqlite: attempt to write in a read-only transaction (TxOptions.ReadOnly)", code: sqlite3.SQLITE_READONLY}

// newTx begins a transaction. Every SQLite transaction is serializable, which
// satisfies every isolation level database/sql names up to
// sql.LevelSerializable; a stronger one (sql.LevelLinearizable) is an error.
// In a ReadOnly transaction a statement that writes (one sqlite3_stmt_readonly
// does not report read-only, CREATE TEMP TABLE included) fails before it runs,
// with an error whose Code is SQLITE_READONLY; it also begins DEFERRED,
// whatever _txlock says. The check is the driver's, made on the statements it
// runs: it costs no PRAGMA, so it leaves every prepared statement as it is.
// SQLite counts PRAGMA journal_mode and PRAGMA wal_checkpoint as writing even
// when they only read, so both are refused too; an EXPLAIN never runs its
// statement and is allowed. Deserialize and NewRestore are refused as well.
// Writes that are not statements, through an incremental Blob or
// ApplyChangeset, are not checked.
func newTx(ctx context.Context, c *conn, opts driver.TxOptions) (*tx, error) {
	// An already-done context fails at once, as ExecContext does, rather
	// than running BEGIN — which with _txlock=immediate could wait out the
	// whole busy_timeout first.
	if err := ctxDone(ctx); err != nil {
		return nil, err
	}
	if level := sql.IsolationLevel(opts.Isolation); level < sql.LevelDefault || level > sql.LevelSerializable {
		return nil, fmt.Errorf("sqlite: isolation level %v is not supported; SQLite transactions are serializable", level)
	}
	r := &tx{c: c, ctx: ctx}

	begin := "begin"
	if !opts.ReadOnly && c.beginMode != "" {
		begin = "begin " + c.beginMode
	}

	if err := r.exec(ctx, begin); err != nil {
		return nil, err
	}
	c.readOnlyTx = opts.ReadOnly
	return r, nil
}

// checkReadOnly refuses pstmt, about to run, if it writes and c is in a
// ReadOnly transaction.
func (c *conn) checkReadOnly(pstmt uintptr) error {
	if c.readOnlyTx && sqlite3.Xsqlite3_stmt_readonly(c.tls, pstmt) == 0 && sqlite3.Xsqlite3_stmt_isexplain(c.tls, pstmt) == 0 {
		return errReadOnlyTx
	}
	return nil
}

// Commit implements driver.Tx.
//
// A COMMIT can wait, under busy_timeout, for a lock another connection holds,
// such as a reader's SHARED lock in rollback-journal mode. The wait ends once
// the context given to BeginTx is done, with the context's error, and the
// transaction is rolled back, as database/sql rolls it back when that context
// ends before Commit.
func (t *tx) Commit() (err error) {
	t.c.readOnlyTx = false
	err = t.exec(t.ctx, "commit")
	if err == nil {
		return nil
	}

	// If Commit fails (e.g., SQLITE_BUSY), the connection might still be inside
	// the transaction. database/sql expects the connection to be clean (no active
	// transaction) after Commit returns.
	//
	// We check the low-level autocommit state.  0 means autocommit is disabled =>
	// we are inside a transaction.
	if t.c.db != 0 && sqlite3.Xsqlite3_get_autocommit(t.c.tls, t.c.db) == 0 {
		// Force a rollback to clean up the connection.  We ignore the rollback error
		// because we must return the original Commit error to the user.
		_ = t.exec(context.Background(), "rollback")
	}

	return err
}

// Rollback implements driver.Tx.
//
// Unlike Commit it does not watch the context given to BeginTx: database/sql
// calls Rollback to clean up once that context is done, and the ROLLBACK must
// run then. It takes no lock another connection could hold.
func (t *tx) Rollback() (err error) {
	t.c.readOnlyTx = false
	return t.exec(context.Background(), "rollback")
}

// exec runs sql — a BEGIN, COMMIT or ROLLBACK — through the statement path, so
// that with a shared cache it waits for the lock another connection holds, as
// any statement does, rather than failing at once with
// SQLITE_LOCKED_SHAREDCACHE, and ends that wait (and a busy_timeout wait) once
// ctx is done. Only those waits watch ctx: the statement is never interrupted,
// because SQLite checks for an interrupt after a COMMIT or BEGIN has taken
// effect, and an interrupted-but-committed COMMIT would report a failure for a
// transaction that is durable. A statement that has run is therefore reported
// as a success even if ctx is done by then: a BEGIN that took effect reaches
// database/sql as a transaction, which it then rolls back for the done context.
func (t *tx) exec(ctx context.Context, sql string) (err error) {
	s, err := t.c.newStmtContext(ctx, sql, t.c.cacheEnabled()) // kept by the cache, see newStmt
	if err != nil {
		return err
	}
	defer func() {
		if err2 := s.Close(); err2 != nil && err == nil {
			err = err2
		}
	}()

	if s.pstmt == 0 {
		// Defensive: BEGIN, COMMIT and ROLLBACK always prepare as a single
		// statement, so this script path is not reached today. Same rule as
		// below: ctx bounds the waits, never interrupts.
		return t.c.withWaitCtx(ctx, func() error {
			_, err := s.exec(context.Background(), nil)
			return err
		})
	}

	return t.c.withWaitCtx(ctx, func() error {
		_, err := t.c.step(s.pstmt)
		return err
	})
}
