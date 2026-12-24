// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

type stmt struct {
	c     *conn
	psql  uintptr
	pstmt uintptr // The cached SQLite statement handle

	// cacheKey is set to the normalized SQL when this *stmt is eligible for
	// donation back to c.stmts on Close (single-statement, non-script, with
	// caching enabled). Empty cacheKey means Close should finalize + free.
	cacheKey string

	// bindBuf is reused by exec for the bindings of pstmt it frees after
	// each run.
	bindBuf []cBinding

	// rows are the open rows whose cursor pstmt is. database/sql locks a
	// statement only for the length of a call, so a statement bound to one
	// connection (tx.Prepare, (*sql.Conn).PrepareContext) can run again, or
	// be closed, while rows of an earlier run are still being read; pstmt
	// stays theirs until they close (see exec, query and Close).
	rows *rows
}

// newStmt prepares sql. With persistent set its statement is prepared with
// SQLITE_PREPARE_PERSISTENT, SQLite's flag for a statement kept and run many
// times: callers set it for a statement that is kept after the call — the
// one Prepare returns, which database/sql keeps as a *sql.Stmt, and one Exec
// hands to the statement cache. Without the flag SQLite allocates the
// statement from the connection's lookaside memory, as for one finalized soon
// after it runs, and the statement holds those slots until it is finalized:
// a few dozen kept statements fill the lookaside, and every small allocation
// of the statements the connection runs then goes to malloc. A script's
// statements, prepared again one at a time as it runs, are prepared without
// it.
func newStmt(c *conn, sql string, persistent bool) (*stmt, error) {
	// Fast path: cache hit. Take the cached entry, reset its pstmt, and hand
	// it back wrapped in a *stmt whose Close will donate it back to the cache
	// instead of finalizing.
	if c.stmts != nil && c.stmts.enabled() {
		if entry := c.stmts.take(sql); entry != nil {
			// Reset to a clean state — required before binding new params.
			// We deliberately ignore reset's return value: even if the
			// previous execution finished with SQLITE_ERROR, reset clears
			// the error state, which is what we want. Bindings are left as
			// they are: every run already unbound its text, blob and
			// Pointer parameters, and clearing the rest would make SQLite
			// re-plan the statement (see clearBindings).
			sqlite3.Xsqlite3_reset(c.tls, entry.pstmt)
			return &stmt{
				c:        c,
				psql:     entry.psql,
				pstmt:    entry.pstmt,
				cacheKey: entry.key,
			}, nil
		}
	}

	// Cache miss (or cache disabled). Allocate + prepare the usual way.
	p, err := libc.CString(sql)
	if err != nil {
		return nil, err
	}
	s := &stmt{c: c, psql: p}

	var prepFlags uint32
	if persistent {
		prepFlags = sqlite3.SQLITE_PREPARE_PERSISTENT
	}
	psql := p
	pstmt, err := c.prepareV3(&psql, prepFlags)
	if err != nil {
		c.free(p)
		return nil, err
	}

	// If we consumed all input we have a single statement we can cache.
	// Otherwise this is a script (semicolon-separated) or a comment-only
	// blob; those aren't eligible for caching.
	hasTail := *(*byte)(unsafe.Pointer(psql)) != 0
	if pstmt != 0 && !hasTail {
		s.pstmt = pstmt
		if c.stmts != nil && c.stmts.enabled() {
			s.cacheKey = normalize(sql)
		}
		return s, nil
	}

	// Script or comment-only: discard the partial prepare and let
	// exec/query re-parse iteratively.
	if pstmt != 0 {
		if err := c.finalize(pstmt); err != nil {
			c.free(p)
			return nil, err
		}
	}
	return s, nil
}

// Close closes the statement. If the *stmt is eligible for caching, the
// underlying prepared-statement handle is reset and donated to c.stmts
// instead of being finalized; the next Prepare with the same SQL will
// pull it back out cheaply.
//
// database/sql closes the driver statement of a *sql.Conn or *sql.Tx
// statement at once, even while rows of it are open; those rows then take the
// prepared-statement handle over and finalize it when they close.
func (s *stmt) Close() (err error) {
	if s.rows != nil {
		s.rows.reuseStmt = false
		s.rows.owner = nil
		s.rows = nil
		s.pstmt = 0
	}
	if s.c.closed() {
		// Close finalized the statement with the connection; only the SQL
		// text is left to free, and free does not need the connection.
		s.pstmt = 0
		s.c.free(s.psql)
		s.psql = 0
		return nil
	}
	if s.pstmt != 0 && s.cacheKey != "" && s.c.stmts != nil && s.c.stmts.enabled() {
		// Donate back. Reset clears any execution state. No clear_bindings:
		// every run already unbound and freed its text, blob and Pointer
		// parameters, so the retained pstmt holds no caller memory, and
		// clearing the remaining integer/float/NULL bindings would make
		// SQLite re-plan the statement on its next use (see clearBindings).
		sqlite3.Xsqlite3_reset(s.c.tls, s.pstmt)
		if evicted := s.c.stmts.put(s.cacheKey, s.psql, s.pstmt); evicted != nil {
			// Cache was full or the same key was re-inserted; finalize the
			// loser. Ignore the finalize error here — the new entry is in
			// the cache and the user already got the success they expected.
			_ = s.c.finalize(evicted.pstmt)
			s.c.free(evicted.psql)
		}
		// Ownership of psql + pstmt has been transferred to the cache.
		s.pstmt = 0
		s.psql = 0
		return nil
	}

	if s.pstmt != 0 {
		if e := s.c.finalize(s.pstmt); e != nil {
			err = e
		}
		s.pstmt = 0
	}
	if s.psql != 0 {
		s.c.free(s.psql)
		s.psql = 0
	}
	return err
}

// Exec executes a query that doesn't return rows, such as an INSERT or UPDATE.
//
// Deprecated: Drivers should implement StmtExecContext instead (or
// additionally).
func (s *stmt) Exec(args []driver.Value) (driver.Result, error) { //TODO StmtExecContext
	return s.exec(context.Background(), toNamedValues(args))
}

// toNamedValues converts []driver.Value to []driver.NamedValue
func toNamedValues(vals []driver.Value) (r []driver.NamedValue) {
	r = make([]driver.NamedValue, len(vals))
	for i, val := range vals {
		r[i] = driver.NamedValue{Value: val, Ordinal: i + 1}
	}
	return r
}

func (s *stmt) exec(ctx context.Context, args []driver.NamedValue) (r driver.Result, err error) {
	if s.c.closed() {
		return nil, driver.ErrBadConn
	}
	if s.rows != nil {
		// pstmt is the cursor of rows still open: run the SQL as a statement
		// of its own rather than step and reset that cursor under them.
		return s.c.exec(ctx, libc.GoString(s.psql), args)
	}
	var pstmt uintptr
	var done int32
	if ctx != nil {
		if ctxDone := ctx.Done(); ctxDone != nil {
			select {
			case <-ctxDone:
				return nil, ctx.Err()
			default:
			}
			defer interruptOnDone(ctx, s.c, &done)()
		}
	}

	defer func() {
		// A failure once ctx is done is reported as ctx.Err(); a success is
		// not: the statement ran — a write is durable — whatever ctx did
		// afterwards.
		if err != nil && ctx != nil && (atomic.LoadInt32(&done) != 0 || (s.c.canceled.Load() != 0 && ctx.Err() != nil)) {
			r, err = nil, ctx.Err()
		}
		if pstmt != 0 {
			// ensure stmt finalized.
			e := s.c.finalize(pstmt)

			if err == nil && e != nil {
				// prioritize original
				// returned error.
				err = e
			}
		}
	}()

	// OPTIMIZED PATH: Single Cached Statement
	if s.pstmt != 0 {
		var allocs []cBinding
		err = func() error {
			// Bind
			n, err := s.c.bindParameterCount(s.pstmt)
			if err != nil {
				return err
			}
			// Bound even with no parameters, to report an argument none takes.
			if allocs, err = s.c.bind(s.pstmt, n, args, s.bindBuf); err != nil {
				return err
			}
			if err := s.c.checkReadOnly(s.pstmt); err != nil {
				return err
			}

			// Step
			rc, err := s.c.step(s.pstmt)
			if err != nil {
				return err
			}

			// Handle Result
			switch rc & 0xff {
			case sqlite3.SQLITE_DONE:
				r, err = newResult(s.c)
			case sqlite3.SQLITE_ROW:
				// Step to completion, matching C sqlite3_exec()
				// semantics. Required for DML RETURNING correctness;
				// also drains SELECT results if passed to Exec.
				// No early return once ctx is done: the interrupt already
				// fired makes the next step fail and roll the statement
				// back, or the statement completes — returning here instead
				// would let the reset commit a write reported as canceled.
				for rc&0xff == sqlite3.SQLITE_ROW {
					rc, err = s.c.step(s.pstmt)
					if err != nil {
						return err
					}
				}
				if rc&0xff != sqlite3.SQLITE_DONE {
					return s.c.errstr(int32(rc))
				}
				r, err = newResult(s.c)
			default:
				return s.c.errstr(int32(rc))
			}
			return err
		}()

		// RESET (Crucial: Do not finalize) so the statement can be reused;
		// unbind and free only the pointer-holding parameters — see
		// clearBindings for why the rest must stay bound.
		if relErr := s.c.releaseBindings(s.pstmt, allocs); relErr != nil && err == nil {
			err = relErr
		}
		s.bindBuf = allocs[:0]
		return r, err
	}

	// FALLBACK PATH: Multi-statement script
	sa := newScriptArgs(args)
	for psql := s.psql; *(*byte)(unsafe.Pointer(psql)) != 0; {
		if pstmt, err = s.c.prepareV3(&psql, 0); err != nil {
			return nil, err
		}

		if pstmt == 0 {
			continue
		}
		if atomic.LoadInt32(&done) != 0 {
			// ctx ended with statements still to run: the script did not
			// complete, so it is not reported as a success.
			return nil, ctx.Err()
		}
		// allocs outlives the closure: SQLite may read the bound buffers
		// until pstmt is finalized below (a profile trace expands the SQL
		// then), so they are freed only after that.
		var allocs []cBinding
		err = func() error {
			if err := s.bindScript(pstmt, args, sa, &allocs, psql); err != nil {
				return err
			}
			if err := s.c.checkReadOnly(pstmt); err != nil {
				return err
			}

			rc, err := s.c.step(pstmt)
			if err != nil {
				return err
			}

			switch rc & 0xff {
			case sqlite3.SQLITE_DONE:
				r, err = newResult(s.c)
			case sqlite3.SQLITE_ROW:
				// Step to completion, matching C sqlite3_exec()
				// semantics. Required for DML RETURNING correctness;
				// also drains SELECT results if passed to Exec.
				for rc&0xff == sqlite3.SQLITE_ROW {
					rc, err = s.c.step(pstmt)
					if err != nil {
						return err
					}
				}
				if rc&0xff != sqlite3.SQLITE_DONE {
					return s.c.errstr(int32(rc))
				}
				r, err = newResult(s.c)
			default:
				return s.c.errstr(int32(rc))
			}

			return err
		}()

		e := s.c.finalize(pstmt)
		pstmt = 0 // done with
		s.c.freeAllocs(allocs)

		if err == nil && e != nil {
			// prioritize original
			// returned error.
			err = e
		}

		if err != nil {
			return nil, err
		}
	}
	if err := sa.unused(args); err != nil {
		// Fails only for a script with no statement at all: bindScript
		// reports one before the last statement runs.
		return nil, err
	}
	return r, err
}

// bindScript binds the arguments of pstmt, a statement of a script that
// ends at tail, as sa finds them, and readies sa for the next statement.
// Before the script's last statement runs it reports an argument no statement
// took.
func (s *stmt) bindScript(pstmt uintptr, args []driver.NamedValue, sa *scriptArgs, allocs *[]cBinding, tail uintptr) error {
	n, err := s.c.bindParameterCount(pstmt)
	if err != nil {
		return err
	}
	if n != 0 {
		f := newArgFinder(args)
		f.script = sa
		if *allocs, _, err = s.c.bindWith(pstmt, n, &f, nil); err != nil {
			return err
		}
	}
	sa.next()
	if lastStatement(tail) {
		return sa.unused(args)
	}
	return nil
}

// lastStatement reports whether tail, the SQL a script has left after a
// statement, holds no other statement: only white space, comments and
// semicolons. SQLite's tail starts right after the statement's semicolon, so
// a script ending in "; -- done\n" has a tail that is not empty.
func lastStatement(tail uintptr) bool {
	p := tail
	at := func(i uintptr) byte { return *(*byte)(unsafe.Pointer(p + i)) }
	for {
		switch c := at(0); {
		case c == 0:
			return true
		case c == ';' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			p++
		case c == '-' && at(1) == '-':
			for p += 2; at(0) != 0 && at(0) != '\n'; p++ {
			}
		case c == '/' && at(1) == '*':
			for p += 2; at(0) != 0 && (at(0) != '*' || at(1) != '/'); p++ {
			}
			if at(0) == 0 {
				return true // an unterminated comment runs to the end
			}
			p += 2
		default:
			return false
		}
	}
}

// NumInput returns the number of placeholder parameters.
//
// If NumInput returns >= 0, the sql package will sanity check argument counts
// from callers and return errors to the caller before the statement's Exec or
// Query methods are called.
//
// NumInput may also return -1, if the driver doesn't know its number of
// placeholders. In that case, the sql package will not sanity check Exec or
// Query argument counts.
//
// It returns -1: the driver checks the arguments itself as it binds them, so a
// named argument no parameter uses is allowed, and a positional one is an
// error (see bind).
func (s *stmt) NumInput() (n int) {
	return -1
}

// Query executes a query that may return rows, such as a
// SELECT.
//
// Deprecated: Drivers should implement StmtQueryContext instead (or
// additionally).
func (s *stmt) Query(args []driver.Value) (driver.Rows, error) { //TODO StmtQueryContext
	return s.query(context.Background(), toNamedValues(args))
}

// query backs Stmt.Query / Stmt.QueryContext. The ctx-watcher lifecycle
// note: interruptOnDone spawns a goroutine that fires sqlite3_interrupt
// when ctx is canceled; its cleanup runs when query() returns. Once
// *rows is handed to database/sql, the watcher is gone, and SQL
// interrupt is no longer fired from our side — database/sql owns the
// row-iteration ctx and closes the rows on cancel. Vtab Filter loops
// that need mid-iteration cancellability must poll
// (*Conn).IsInterrupted between SQLite calls.
func (s *stmt) query(ctx context.Context, args []driver.NamedValue) (r driver.Rows, err error) {
	if s.c.closed() {
		return nil, driver.ErrBadConn
	}
	if s.rows != nil {
		// pstmt is the cursor of rows still open (see exec).
		return s.c.query(ctx, libc.GoString(s.psql), args)
	}
	// Registered first so it runs last, once the deferred cleanup below has
	// settled r: the rows keep the query's context, so a lock wait while
	// stepping or closing them ends once it is done (see rows.step).
	defer func() {
		if rr, ok := r.(*rows); ok && rr != nil && err == nil {
			rr.ctx = ctx
		}
	}()
	var pstmt uintptr
	var done int32
	if ctx != nil {
		if ctxDone := ctx.Done(); ctxDone != nil {
			select {
			case <-ctxDone:
				return nil, ctx.Err()
			default:
			}
			defer interruptOnDone(ctx, s.c, &done)()
		}
	}

	defer func() {
		// Once ctx is done the query is reported as ctx.Err() — unless it
		// succeeded and writes: its change is made and is committed when
		// the rows are closed, so a cancel would misreport it.
		if ctx != nil && (atomic.LoadInt32(&done) != 0 || (s.c.canceled.Load() != 0 && ctx.Err() != nil)) && (err != nil || !rowsWrite(r)) {
			if r != nil {
				r.Close()
			}
			r, err = nil, ctx.Err()
		} else if r == nil && err == nil {
			r, err = newRows(s.c, pstmt, nil, true)
		}

		if pstmt != 0 {
			// ensure stmt finalized.
			e := s.c.finalize(pstmt)

			if err == nil && e != nil {
				// prioritize original
				// returned error.
				err = e
			}
		}

	}()

	// OPTIMIZED PATH: Single Cached Statement
	if s.pstmt != 0 {
		var allocs []cBinding
		// Bind
		n, err := s.c.bindParameterCount(s.pstmt)
		if err != nil {
			return nil, err
		}
		// Bound even with no parameters (see exec).
		if allocs, err = s.c.bind(s.pstmt, n, args, nil); err != nil {
			return nil, err
		}
		if err := s.c.checkReadOnly(s.pstmt); err != nil {
			_ = s.c.releaseBindings(s.pstmt, allocs)
			return nil, err
		}

		// Step
		rc, err := s.c.step(s.pstmt)
		if err != nil {
			// On error, release allocs here because newRows won't take ownership.
			_ = s.c.releaseBindings(s.pstmt, allocs)
			return nil, err
		}

		// Handle Result
		switch rc & 0xff {
		case sqlite3.SQLITE_ROW:
			// Pass reuseStmt=true
			if r, err = newRows(s.c, s.pstmt, &allocs, false); err != nil {
				// newRows left pstmt and allocs to us on failure.
				_ = s.c.releaseBindings(s.pstmt, allocs)
				return nil, err
			}
			s.lend(r.(*rows))
			return r, nil

		case sqlite3.SQLITE_DONE:
			// No rows. Reset immediately.
			// We still return a rows object (empty), but we can reset the stmt now
			// because the empty rows object won't call step() again.
			// However, standard newRows behavior expects a valid stmt to get columns.
			// Let's rely on newRows to read columns, then it returns.

			// Actually, if we pass reuseStmt=true to an empty set,
			// rows.Close() will eventually reset it.
			if r, err = newRows(s.c, s.pstmt, &allocs, true); err != nil {
				// newRows left pstmt and allocs to us on failure.
				_ = s.c.releaseBindings(s.pstmt, allocs)
				return nil, err
			}
			s.lend(r.(*rows))
			return r, nil

		default:
			// Error case
			_ = s.c.releaseBindings(s.pstmt, allocs)
			return nil, s.c.errstr(int32(rc))
		}
	}

	// FALLBACK PATH: Multi-statement script
	sa := newScriptArgs(args)
	for psql := s.psql; *(*byte)(unsafe.Pointer(psql)) != 0; {
		if pstmt, err = s.c.prepareV3(&psql, 0); err != nil {
			if r != nil {
				r.Close()
			}
			return nil, err
		}

		if pstmt == 0 {
			continue
		}
		if atomic.LoadInt32(&done) != 0 {
			// ctx ended with statements still to run (see exec).
			if r != nil {
				r.Close()
			}
			return nil, ctx.Err()
		}

		// allocs outlives the closure and is freed only after pstmt is
		// finalized below: the bound buffers must not be freed while the
		// statement can still read them. (Here a statement that produced a
		// row is handed to newRows, which takes the buffers over, so this is
		// the same rule as the exec loop's rather than a fix of its own.)
		var allocs []cBinding
		// setRows replaces r with a new rows for pstmt; on failure r is left
		// nil, not a typed-nil *rows a later r.Close() would call.
		setRows := func(empty bool) error {
			if r != nil {
				r.Close()
				r = nil
			}
			nr, err := newRows(s.c, pstmt, &allocs, empty)
			if err != nil {
				return err
			}
			r, pstmt = nr, 0
			return nil
		}
		err = func() (err error) {
			if err := s.bindScript(pstmt, args, sa, &allocs, psql); err != nil {
				return err
			}
			if err := s.c.checkReadOnly(pstmt); err != nil {
				return err
			}

			rc, err := s.c.step(pstmt)
			if err != nil {
				return err
			}

			switch rc & 0xff {
			case sqlite3.SQLITE_ROW:
				return setRows(false)
			case sqlite3.SQLITE_DONE:
				if r == nil {
					return setRows(true)
				}

				// nop
			default:
				return s.c.errstr(int32(rc))
			}

			if *(*byte)(unsafe.Pointer(psql)) == 0 {
				return setRows(true)
			}
			return nil
		}()

		e := s.c.finalize(pstmt)
		pstmt = 0 // done with
		s.c.freeAllocs(allocs)
		allocs = nil

		if err == nil && e != nil {
			// prioritize original
			// returned error.
			err = e
		}

		if err != nil {
			if r != nil {
				r.Close() // r is from a previous iteration; clean up since we won't return it
			}
			return nil, err
		}
	}
	if err := sa.unused(args); err != nil {
		// A script with no statement (see exec).
		if r != nil {
			r.Close()
		}
		return nil, err
	}
	return r, err
}

// lend makes pstmt the cursor of r, which resets it when it closes rather
// than finalize it, and records that r holds it until then.
func (s *stmt) lend(r *rows) {
	r.reuseStmt = true
	r.owner = s
	s.rows = r
}

// live reports whether s has a statement that is not finalized: a script has
// none, and Close of the connection finalized it.
func (s *stmt) live() bool { return s.pstmt != 0 && !s.c.closed() }

// rowsWrite reports whether r is the rows of a statement that writes.
func rowsWrite(r driver.Rows) bool {
	rr, ok := r.(*rows)
	return ok && rr != nil && rr.pstmt != 0 && sqlite3.Xsqlite3_stmt_readonly(rr.c.tls, rr.pstmt) == 0
}

// ExecContext implements driver.StmtExecContext
func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (dr driver.Result, err error) {
	if dmesgs {
		defer func() {
			dmesg("stmt %p, ctx %p, args %v: (driver.Result %p, err %v)", s, ctx, args, dr, err)
		}()
	}
	return s.exec(ctx, args)
}

// QueryContext implements driver.StmtQueryContext
func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (dr driver.Rows, err error) {
	if dmesgs {
		defer func() {
			dmesg("stmt %p, ctx %p, args %v: (driver.Rows %p, err %v)", s, ctx, args, dr, err)
		}()
	}
	return s.query(ctx, args)
}

// clearBindings unbinds the parameters of pstmt recorded in allocs — the
// text and blob arguments bound to buffers the caller frees next, and Pointer
// arguments, whose destructor this runs — leaving the rest bound. pstmt must
// be reset, as sqlite3_bind_null requires. An integer, float or NULL holds no
// memory the driver owns, and the next execution rebinds every parameter
// anyway, since bind refuses to run with an argument missing.
//
// Deliberately not sqlite3_clear_bindings, nor sqlite3_bind_null on every
// parameter: since SQLite 3.54 a "col = ?" term of a join or of an ORDER BY
// query makes the plan depend on whether the value is 0 or 1, so
// sqlite3_clear_bindings expires such a statement outright, and unbinding the
// parameter to NULL makes the next binding of 0 or 1 expire it — either way
// the next step parses and plans the statement again, defeating both
// db.Prepare reuse and the statement cache. Left in place, the value expires
// the statement only when it changes to or from 0 or 1, as SQLite intends.
// Unbinding every parameter would also cost a call per parameter per
// execution, which a multi-row INSERT with thousands of parameters pays in
// full. (Same fix as modernc.org/sqlite; see
// https://gitlab.com/cznic/sqlite/-/issues/264.)
func (c *conn) clearBindings(pstmt uintptr, allocs []cBinding) error {
	for _, a := range allocs {
		if rc := sqlite3.Xsqlite3_bind_null(c.tls, pstmt, a.idx); rc != sqlite3.SQLITE_OK {
			return c.errstr(rc)
		}
	}
	return nil
}

// releaseBindings ends an execution of a statement that will be reused: it
// resets pstmt, unbinds the parameters recorded in allocs and frees their
// buffers, in that order (bind_null needs a reset statement; the buffers must
// outlive their binding). It returns the first error, but always frees.
func (c *conn) releaseBindings(pstmt uintptr, allocs []cBinding) error {
	resetErr := c.reset(pstmt)
	clearErr := c.clearBindings(pstmt, allocs)
	c.freeAllocs(allocs)
	if resetErr != nil {
		return resetErr
	}
	return clearErr
}

// ColumnCount returns the number of result columns the statement
// produces, equivalent to sqlite3_column_count. Useful from inside
// vtab xCreate callbacks (ext/statement, ext/pivot) where the schema
// has to be discovered before any row is stepped.
func (s *stmt) ColumnCount() int {
	if !s.live() {
		return 0
	}
	return int(sqlite3.Xsqlite3_column_count(s.c.tls, s.pstmt))
}

// ColumnName returns the result column name at the given 0-based
// index, equivalent to sqlite3_column_name. Returns "" for out-of-
// range indices.
func (s *stmt) ColumnName(i int) string {
	if !s.live() {
		return ""
	}
	p := sqlite3.Xsqlite3_column_name(s.c.tls, s.pstmt, int32(i))
	if p == 0 {
		return ""
	}
	return libc.GoString(p)
}

// ColumnDeclType returns the declared SQL type of the result column at
// the given 0-based index, equivalent to sqlite3_column_decltype.
// Returns "" for expression columns (no underlying declared type) or
// out-of-range indices.
func (s *stmt) ColumnDeclType(i int) string {
	if !s.live() {
		return ""
	}
	p := sqlite3.Xsqlite3_column_decltype(s.c.tls, s.pstmt, int32(i))
	if p == 0 {
		return ""
	}
	return libc.GoString(p)
}

// BindCount returns the number of bound parameters in the statement,
// equivalent to sqlite3_bind_parameter_count.
func (s *stmt) BindCount() int {
	if !s.live() {
		return 0
	}
	return int(sqlite3.Xsqlite3_bind_parameter_count(s.c.tls, s.pstmt))
}

// BindName returns the name of the bound parameter at the given
// 1-based index (matching SQLite's convention), or "" for anonymous
// `?` parameters. Equivalent to sqlite3_bind_parameter_name.
func (s *stmt) BindName(i int) string {
	if !s.live() {
		return ""
	}
	p := sqlite3.Xsqlite3_bind_parameter_name(s.c.tls, s.pstmt, int32(i))
	if p == 0 {
		return ""
	}
	return libc.GoString(p)
}

// Readonly reports whether the prepared statement makes no direct changes to
// the database file — useful for routing reads vs writes. Equivalent to
// sqlite3_stmt_readonly; a finalized statement is reported read-only.
func (s *stmt) Readonly() bool {
	if !s.live() {
		return true
	}
	return sqlite3.Xsqlite3_stmt_readonly(s.c.tls, s.pstmt) != 0
}

// StmtStatus selects a per-statement counter for [Stmt.Status].
type StmtStatus int32

// Per-prepared-statement counters (sqlite3_stmt_status).
const (
	StmtStatusFullscanStep StmtStatus = sqlite3.SQLITE_STMTSTATUS_FULLSCAN_STEP
	StmtStatusSort         StmtStatus = sqlite3.SQLITE_STMTSTATUS_SORT
	StmtStatusAutoindex    StmtStatus = sqlite3.SQLITE_STMTSTATUS_AUTOINDEX
	StmtStatusVMStep       StmtStatus = sqlite3.SQLITE_STMTSTATUS_VM_STEP
	StmtStatusReprepare    StmtStatus = sqlite3.SQLITE_STMTSTATUS_REPREPARE
	StmtStatusRun          StmtStatus = sqlite3.SQLITE_STMTSTATUS_RUN
	StmtStatusFilterMiss   StmtStatus = sqlite3.SQLITE_STMTSTATUS_FILTER_MISS
	StmtStatusFilterHit    StmtStatus = sqlite3.SQLITE_STMTSTATUS_FILTER_HIT
	StmtStatusMemUsed      StmtStatus = sqlite3.SQLITE_STMTSTATUS_MEMUSED
)

// Status returns a per-statement counter (full-scan steps, sorts, autoindex
// rows, VM steps, …) from sqlite3_stmt_status. Pass reset=true to zero the
// counter after reading. Returns 0 for a finalized statement.
func (s *stmt) Status(op StmtStatus, reset bool) int {
	if !s.live() {
		return 0
	}
	return int(sqlite3.Xsqlite3_stmt_status(s.c.tls, s.pstmt, int32(op), libc.Bool32(reset)))
}

// ExplainMode is a prepared statement's EXPLAIN mode, read or set via
// [Stmt.IsExplain] / [Stmt.Explain] (sqlite3_stmt_isexplain / _explain).
type ExplainMode int32

const (
	// ExplainOff runs the statement normally (produces its own results).
	ExplainOff ExplainMode = 0
	// ExplainFull turns the statement into EXPLAIN — stepping it yields the
	// virtual-machine bytecode program instead of the query's rows.
	ExplainFull ExplainMode = 1
	// ExplainQueryPlan turns the statement into EXPLAIN QUERY PLAN — stepping it
	// yields the high-level query plan.
	ExplainQueryPlan ExplainMode = 2
)

// IsExplain reports the statement's current EXPLAIN mode (sqlite3_stmt_isexplain).
func (s *stmt) IsExplain() ExplainMode {
	if !s.live() {
		return ExplainOff
	}
	return ExplainMode(sqlite3.Xsqlite3_stmt_isexplain(s.c.tls, s.pstmt))
}

// Explain changes a prepared statement between normal, EXPLAIN, and EXPLAIN
// QUERY PLAN mode at runtime (sqlite3_stmt_explain), so the same statement can
// be inspected as a plan and then run — no re-preparing. Parameters still bound
// stay bound across the switch, but the driver unbinds text, blob and [Pointer]
// parameters after every execution, so pass the arguments again when running
// it in the new mode. It must be called when the statement is reset / not
// mid-run; SQLite returns an error otherwise.
func (s *stmt) Explain(mode ExplainMode) error {
	if !s.live() {
		return errors.New("sqlite: Explain on a finalized statement")
	}
	if rc := sqlite3.Xsqlite3_stmt_explain(s.c.tls, s.pstmt, int32(mode)); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("sqlite: stmt_explain: %w", s.c.errstr(rc))
	}
	return nil
}
