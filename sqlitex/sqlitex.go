package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

// Execer is implemented by *sql.DB, *sql.Conn, and *sql.Tx.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Querier is implemented by *sql.DB, *sql.Conn, and *sql.Tx.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var savepointCounter atomic.Uint64

// Save opens a SAVEPOINT on conn and returns a release function for the
// deferred-cleanup idiom:
//
//	release, err := sqlitex.Save(ctx, conn)
//	if err != nil { return err }
//	defer release(&err)
//
// release rolls back to the savepoint when *errp is non-nil or a panic is in
// flight, and always releases it. A nil errp always releases (commit). Nesting
// is safe: each call uses a distinct savepoint name. Use a *sql.Conn (not a
// pooled *sql.DB) so every statement lands on the same connection.
//
// The rollback and release run even when ctx is already canceled, as it is
// when the work failed with ctx.Err(); otherwise the savepoint, with the work
// it was meant to undo, would stay open for the connection's next COMMIT to
// save. A rollback or release that fails is reported through *errp, joined to
// the error already there (which is otherwise returned unchanged). When the
// rollback fails the savepoint is not released, since that would keep the
// work. During a panic, which release re-raises, a cleanup failure is lost.
func Save(ctx context.Context, conn *sql.Conn) (release func(errp *error), err error) {
	name := "sqlitex_sp_" + strconv.FormatUint(savepointCounter.Add(1), 10)
	if _, err := conn.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return nil, err
	}
	return func(errp *error) {
		recovered := recover()
		cctx := context.WithoutCancel(ctx)
		var cleanupErr error
		rolledBack := recovered != nil || (errp != nil && *errp != nil)
		if rolledBack {
			cleanupErr = rollback(cctx, conn, "ROLLBACK TO "+name)
		}
		if cleanupErr == nil {
			// A savepoint already gone is harmless after a rollback, but when
			// the work was to be kept it means the work was lost.
			if _, relErr := conn.ExecContext(cctx, "RELEASE "+name); relErr != nil && !(rolledBack && alreadyGone(relErr)) {
				cleanupErr = fmt.Errorf("sqlitex: release savepoint: %w", relErr)
			}
		}
		if errp != nil && recovered == nil && cleanupErr != nil {
			*errp = errors.Join(*errp, cleanupErr)
		}
		if recovered != nil {
			panic(recovered)
		}
	}, nil
}

// rollback runs a ROLLBACK or ROLLBACK TO and returns its failure, if any.
func rollback(ctx context.Context, conn *sql.Conn, stmt string) error {
	if _, err := conn.ExecContext(ctx, stmt); err != nil && !alreadyGone(err) {
		return fmt.Errorf("sqlitex: %s: %w", strings.ToLower(strings.Fields(stmt)[0]), err)
	}
	return nil
}

// alreadyGone reports whether err is SQLite saying there is no transaction or
// savepoint left to roll back or release: SQLite already rolled the whole
// transaction back by itself, as it does when certain errors end a statement
// in it (https://sqlite.org/lang_transaction.html#response_to_errors_within_a_transaction).
// The state the cleanup wanted holds, so it is not a cleanup failure.
func alreadyGone(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no transaction is active") || strings.Contains(msg, "no such savepoint")
}

// Transaction runs fn inside a transaction: it commits when fn returns nil and
// rolls back on a non-nil error or a panic (which is re-raised).
func Transaction(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
			return
		}
		err = tx.Commit()
	}()
	err = fn(tx)
	return err
}

// ImmediateTransaction runs fn inside a BEGIN IMMEDIATE transaction on conn —
// SQLite acquires the write lock up front, avoiding a deadlock-prone
// upgrade-from-read under concurrency. It commits when fn returns nil and
// rolls back on error or panic. fn must run its statements on the same conn.
//
// The transaction never stays open on conn. A ROLLBACK runs even when ctx is
// already canceled, and when ctx is canceled by the time fn returns nil the
// transaction is rolled back and ctx's error returned, as [Transaction] does.
// A COMMIT that fails is rolled back and its error returned; a ROLLBACK that
// fails is joined to the error being returned, which is otherwise returned
// unchanged.
func ImmediateTransaction(ctx context.Context, conn *sql.Conn, fn func(conn *sql.Conn) error) (err error) {
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		err = endTransaction(ctx, conn, recover(), err)
	}()
	err = fn(conn)
	return err
}

// endTransaction ends the transaction open on conn: it rolls back when a
// panic is in flight (re-raising it), err is non-nil or ctx is canceled, and
// commits otherwise, rolling back if the COMMIT fails. The cleanup statements
// run under context.WithoutCancel(ctx). It returns err, or ctx's error, with
// any rollback failure joined.
func endTransaction(ctx context.Context, conn *sql.Conn, recovered any, err error) error {
	cctx := context.WithoutCancel(ctx)
	rollbackWith := func(err error) error {
		if rbErr := rollback(cctx, conn, "ROLLBACK"); rbErr != nil {
			return errors.Join(err, rbErr)
		}
		return err
	}
	if recovered != nil {
		_ = rollback(cctx, conn, "ROLLBACK")
		panic(recovered)
	}
	if err != nil {
		return rollbackWith(err)
	}
	if err := ctx.Err(); err != nil {
		return rollbackWith(err)
	}
	if _, err := conn.ExecContext(cctx, "COMMIT"); err != nil {
		return rollbackWith(err)
	}
	return nil
}

// ExecScript runs a multi-statement SQL script (statements separated by ';')
// in a single ExecContext on e.
func ExecScript(ctx context.Context, e Execer, script string) error {
	_, err := e.ExecContext(ctx, script)
	return err
}

// ResultInt runs query (which must return a single row, single column) and
// returns the value as an int64. sql.ErrNoRows is returned for no rows.
func ResultInt(ctx context.Context, q Querier, query string, args ...any) (int64, error) {
	var v int64
	err := q.QueryRowContext(ctx, query, args...).Scan(&v)
	return v, err
}

// ResultText runs a single-row, single-column query and returns the value as
// a string.
func ResultText(ctx context.Context, q Querier, query string, args ...any) (string, error) {
	var v string
	err := q.QueryRowContext(ctx, query, args...).Scan(&v)
	return v, err
}

// ResultFloat runs a single-row, single-column query and returns the value as
// a float64.
func ResultFloat(ctx context.Context, q Querier, query string, args ...any) (float64, error) {
	var v float64
	err := q.QueryRowContext(ctx, query, args...).Scan(&v)
	return v, err
}

// ResultBool runs a single-row, single-column query and returns the value as a
// bool (non-zero / non-empty is true).
func ResultBool(ctx context.Context, q Querier, query string, args ...any) (bool, error) {
	var v bool
	err := q.QueryRowContext(ctx, query, args...).Scan(&v)
	return v, err
}
