// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"

	"gosqlite.org/internal/cabi"
)

// errBindValueTooLarge is returned by the text/blob bind paths when the
// payload exceeds math.MaxInt32 bytes. SQLite's bind APIs take an int32
// length; without this guard, callers passing a >2 GiB string or blob on
// 64-bit hosts would silently truncate to a negative length, which
// sqlite3_bind_* interprets as "use strlen" / "until null" and
// produces corrupted data instead of an error.
var errBindValueTooLarge = errors.New("sqlite: bind value larger than 2 GiB; SQLite's int32 length field can't represent it")

// errConnClosed is the error of a Conn method called after the connection
// closed (a *Conn kept past (*sql.Conn).Raw, say). It wraps
// driver.ErrBadConn, so database/sql discards the connection.
var errConnClosed = fmt.Errorf("sqlite: connection is closed: %w", driver.ErrBadConn)

type conn struct {
	db  uintptr // *sqlite3.Xsqlite3
	tls *libc.TLS

	// inMemory records whether the underlying database lives only in memory
	// (DSN like ":memory:", "file::memory:", or a shared-cache memory URI).
	// For such databases the connection IS the database, so usable() must
	// not report it unusable just because an in-flight query was interrupted
	// — discarding the sole handle destroys the data. Ported from
	// modernc.org/sqlite #196 (regressed there by the #198 is_interrupted
	// check); set once at open via sqlite3_db_filename.
	inMemory bool

	// Context handling can cause conn.Close and conn.interrupt to be invoked
	// concurrently.
	sync.Mutex

	// waitCtx is the context of the call in progress on this connection, if
	// it has one, so that a wait for a lock — under busy_timeout (see
	// ctxBusyCallback) or for a shared-cache lock (see retry) — ends once it
	// is done. Calls on a connection do not overlap, but they nest (preparing
	// inside an exec), so each restores the outer call's.
	waitCtx context.Context

	// canceled is set once the context of the call in progress is done: by
	// the interrupt goroutine or by ctxBusyCallback. The progress handler
	// reads it, so a cancel that lands before the statement's VM starts —
	// which SQLite would discard as an interrupt — still stops it. It counts
	// only while cancelDepth is positive, and is reset as each cancelable
	// call (or wait-only scope) ends — see settleCanceled — so it never
	// reaches a later call or an outer one that was not canceled.
	canceled atomic.Int32

	// waitRegistered records that waitConns holds this conn (see ctxwait.go).
	waitRegistered bool

	// vfsUser is the name of the VFS this conn counts as a user of (see
	// cabi.AcquireVFS): the DSN's vfs parameter until the open, then the VFS
	// the connection actually opened on (see cabi.AcquireRegisteredVFS). The VFS refuses to close while the
	// conn is open, even with no file of its own (:memory:).
	vfsUser string

	// cancelDepth counts nested calls with a cancelable context in progress;
	// while positive the progress handler checks canceled (see control.go).
	cancelDepth int

	writeTimeFormat string
	beginMode       string
	loc             *time.Location
	intToTime       bool
	// readOnlyTx is set during a transaction begun with TxOptions.ReadOnly
	// (see newTx and checkReadOnly).
	readOnlyTx        bool
	textToTime        bool
	integerTimeFormat string

	// stmts caches prepared statements by trimmed SQL text. nil-safe (a nil
	// *stmtCache reports "disabled"); parseQueryParams installs a populated
	// one when _stmt_cache_size > 0. database/sql pins one goroutine per
	// conn at a time so no locking is needed around the cache itself.
	stmts *stmtCache

	// prepared holds the statements prepareV3 made that finalize has not
	// finalized yet, the newest last, so Close can finalize the ones still
	// open (see Close). Only the driver's own: a virtual table such as FTS5
	// keeps statements of its own on the handle and finalizes them itself
	// when sqlite3_close_v2 disconnects it. A connection has few statements
	// open at a time and finalizes the newest most often, so finalize
	// searches from the end.
	prepared []uintptr

	// fnIDs, collIDs, aggIDs hold the ids this conn minted in the three
	// process-global UDF/collation/aggregate maps so (*conn).Close can
	// drain them. Without this drain the closures (and their captured
	// state) would live for the process lifetime, even after the
	// connection that owned them closed.
	fnIDs   []uintptr
	collIDs []uintptr
	aggIDs  []uintptr

	// rtreeGeomIDs / rtreeQueryIDs hold the ids this conn minted in the
	// process-global rtree geometry/query registries, drained the same way.
	rtreeGeomIDs  []uintptr
	rtreeQueryIDs []uintptr

	// collationNeededIDs holds the ids this conn minted in the process-global
	// collation-needed registry (one per CollationNeeded call), drained on close.
	collationNeededIDs []uintptr

	// ftsTokFactoryIDs holds the ids this conn minted in the process-global
	// FTS5 tokenizer-factory registry (one per RegisterFTS5Tokenizer), drained
	// on close.
	ftsTokFactoryIDs []uintptr
}

// defaultStmtCacheSize matches mattn's _stmt_cache_size default. A cache that
// retains at most this many prepared statements per connection covers the
// common ORM-driven hot loops (a few-dozen distinct queries reused millions
// of times) while bounding the per-conn memory footprint.
const defaultStmtCacheSize = 100

// connByDB maps sqlite3* (the C-side db uintptr) back to the *conn that
// owns it. UDF / vtab trampolines reach back via
// sqlite3_context_db_handle to fetch per-conn settings (e.g. the
// integer-time format that should be applied to a UDF's return value).
var (
	connByDBMu sync.RWMutex
	connByDB   = map[uintptr]*conn{}
)

func registerConn(c *conn) {
	connByDBMu.Lock()
	connByDB[c.db] = c
	connByDBMu.Unlock()
}

func unregisterConn(db uintptr) {
	connByDBMu.Lock()
	delete(connByDB, db)
	connByDBMu.Unlock()
}

func connForDB(db uintptr) *conn {
	connByDBMu.RLock()
	c := connByDB[db]
	connByDBMu.RUnlock()
	return c
}

func newConn(dsn string) (*conn, error) {
	var query, vfsName string

	// Parse the query parameters from the dsn and them from the dsn if not prefixed by file:
	// https://github.com/mattn/go-sqlite3/blob/3392062c729d77820afc1f5cae3427f0de39e954/sqlite3.go#L1046
	// https://github.com/mattn/go-sqlite3/blob/3392062c729d77820afc1f5cae3427f0de39e954/sqlite3.go#L1383
	pos := strings.IndexRune(dsn, '?')
	if pos >= 1 {
		query = dsn[pos+1:]
		var err error
		query, err = translateMattnDSN(query)
		if err != nil {
			return nil, err
		}
		vfsName, err = getVFSName(query)
		if err != nil {
			return nil, err
		}

		if !strings.HasPrefix(dsn, "file:") {
			// SQLite reads its own parameters only in a file: URI; mattn
			// drops them from a plain path silently, which turns mode=ro
			// into a writable open. The driver's (_…) and vfs it reads
			// itself.
			if k := plainPathURIParam(query); k != "" {
				return nil, fmt.Errorf("sqlite: %s is a SQLite URI parameter, which SQLite reads only in a file: URI; write the DSN as file:%s?%s", k, dsn[:pos], dsn[pos+1:])
			}
			dsn = dsn[:pos]
		} else {
			// Rewrite the file: URI's query string to the normalized form so
			// the URI parser inside SQLite sees the mattn-translated flags too
			// (necessary for things like cache=shared and mode=memory).
			dsn = dsn[:pos+1] + query
		}
	}

	c := &conn{
		tls:   libc.NewTLS(),
		stmts: newStmtCache(defaultStmtCacheSize),
	}
	// Validate every connection parameter before the file is opened (and
	// possibly created); apply them once it is.
	applyParams, err := parseQueryParams(c, query)
	if err != nil {
		c.tls.Close()
		return nil, err
	}
	// NOMUTEX: SQLite's per-connection mutex never kept two goroutines on
	// one connection apart here — libc's recursive mutex identifies its owner
	// by TLS, and every call on a connection runs on that connection's c.tls,
	// so all goroutines count as the same owner — while it cost a lock and
	// unlock on every column read. database/sql already hands a connection to
	// one goroutine at a time; the one cross-goroutine call, the context
	// interrupt, uses sqlite3_interrupt, which is safe without it (see
	// interrupt).
	// Count as a user of a named VFS before opening, so it cannot close
	// between sqlite3_open_v2 finding it and the conn being recorded.
	if vfsName != "" {
		cabi.AcquireVFS(vfsName)
		c.vfsUser = vfsName
	}
	db, err := c.openV2(
		dsn,
		vfsName,
		sqlite3.SQLITE_OPEN_READWRITE|sqlite3.SQLITE_OPEN_CREATE|
			sqlite3.SQLITE_OPEN_NOMUTEX|
			sqlite3.SQLITE_OPEN_URI,
	)
	if err != nil {
		c.releaseVFS()
		c.tls.Close()
		return nil, err
	}

	c.db = db
	// Count the VFS the connection actually opened on: SQLite parses a file:
	// URI's vfs parameter itself (decoding differs from url.ParseQuery's, as
	// for '+'), and with no vfs parameter it uses the default VFS, which
	// vfs.Register can replace.
	// That VFS was not counted before the open, so it may have closed since
	// SQLite found it: it is counted only if still registered, and otherwise
	// the open fails rather than leave a connection on a closed VFS.
	if p := (*sqlite3.Tsqlite3)(unsafe.Pointer(db)).FpVfs; p != 0 {
		if actual := libc.GoString((*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(p)).FzName); actual != c.vfsUser {
			if q, _ := cabi.AcquireRegisteredVFS(c.tls, p); q == 0 {
				c.Close()
				return nil, fmt.Errorf("sqlite: open: VFS %q was closed while the connection opened", actual)
			}
			c.releaseVFS()
			c.vfsUser = actual
		}
	}
	// Cache whether this is a memory-only database (sqlite3_db_filename
	// returns "" for any non-file-backed DB) so usable() can keep an
	// interrupted in-memory conn in the pool instead of dropping the sole
	// handle to its data. See the inMemory field.
	zMain, mainErr := libc.CString("main")
	if mainErr != nil {
		c.Close()
		return nil, mainErr
	}
	c.inMemory = libc.GoString(sqlite3.Xsqlite3_db_filename(c.tls, c.db, zMain)) == ""
	libc.Xfree(c.tls, zMain)
	registerConn(c)
	if err = c.extendedResultCodes(true); err != nil {
		c.Close()
		return nil, err
	}

	if err = applyParams(); err != nil {
		c.Close()
		return nil, err
	}

	return c, nil
}

// Attempt to parse s as a time. Return (s, false) if s is not
// recognized as a valid time encoding.
func (c *conn) parseTime(s string) (any, bool) {
	if t, ok := parseStringLayout(s); ok {
		return c.applyTimezone(t), true
	}

	ts, hadZ := strings.CutSuffix(s, "Z")

	for _, f := range parseTimeFormats {
		var t time.Time
		var err error
		if c.loc != nil && !hadZ {
			t, err = time.ParseInLocation(f, ts, c.loc)
		} else {
			t, err = time.Parse(f, ts)
		}
		if err == nil {
			return c.applyTimezone(t), true
		}
	}

	return s, false
}

// parseStringLayout parses s as text in the default write layout, that of
// time.Time.String: "2006-01-02 15:04:05.999999999 -0700 MST", optionally
// followed by a " m=±…" monotonic clock reading. It uses time.Parse, not
// time.ParseInLocation, because the text carries its own offset.
func parseStringLayout(s string) (time.Time, bool) {
	if x := strings.Index(s, "m="); x > 0 {
		s = s[:x] // "… -0700 MST m=+9999" -> "… -0700 MST "
	}
	// String() prints the zone name as one field, but Go's MST element
	// accepts only abbreviation-shaped names: "plus2", or the repeated
	// offset String() prints for an unnamed zone ("+0200 +0200"), fail it.
	// The numeric offset alone fixes the instant, so parse by it and treat
	// the name as informational. Exactly four fields keeps free text that
	// merely starts with a timestamp from reading as a time.
	f := strings.Split(strings.TrimSpace(s), " ")
	if len(f) != 4 || f[3] == "" || !isNumericZoneOffset(f[2]) {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", f[0]+" "+f[1]+" "+f[2])
	if err != nil {
		return time.Time{}, false
	}
	// Keep the zone name when Go accepts it, but only for the same instant:
	// Go reads a "UTC" name as UTC whatever offset precedes it.
	if named, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", strings.Join(f, " ")); err == nil && named.Equal(t) {
		return named, true
	}
	return t, true
}

// isNumericZoneOffset reports whether s is a ±hhmm offset, the form
// time.Time.String prints before the zone name.
func isNumericZoneOffset(s string) bool {
	if len(s) != 5 || (s[0] != '+' && s[0] != '-') {
		return false
	}
	for _, b := range []byte(s[1:]) {
		if b < '0' || b > '9' {
			return false
		}
	}
	return true
}

func (c *conn) applyTimezone(t time.Time) time.Time {
	if c.loc == nil {
		return t
	}
	return t.In(c.loc)
}

// writeTimeFormats are the names and formats supported
// by the `_time_format` DSN query param.
var writeTimeFormats = map[string]string{
	"sqlite":   parseTimeFormats[0],
	"datetime": "2006-01-02 15:04:05",
}

func (c *conn) formatTime(t time.Time) string {
	t = c.applyTimezone(t)
	// The default layout is time.Time.String's, minus Go's monotonic clock
	// reading: t.String() of a time.Now() value ends in " m=+0.0074…", which
	// is process-local, so the stored text would never equal the same
	// instant bound again (a scanned time would match no row in
	// `WHERE col = ?`). Round(0) strips it and nothing else.
	if c.writeTimeFormat == "" {
		return t.Round(0).String()
	}
	return t.Format(c.writeTimeFormat)
}

// C documentation
//
//	const void *sqlite3_column_blob(sqlite3_stmt*, int iCol);
func (c *conn) columnBlob(pstmt uintptr, iCol int) (v []byte, err error) {
	p := sqlite3.Xsqlite3_column_blob(c.tls, pstmt, int32(iCol))
	len, err := c.columnBytes(pstmt, iCol)
	if err != nil {
		return nil, err
	}

	if len == 0 {
		// An empty BLOB, which SQLite reports with a NULL pointer. Return an
		// empty, non-nil slice: nil would scan like SQL NULL, and written
		// back it would fail a BLOB NOT NULL constraint or become NULL.
		return []byte{}, nil
	}
	if p == 0 {
		return nil, c.errstr(sqlite3.SQLITE_NOMEM) // a length but no data: out of memory
	}

	v = make([]byte, len)
	copy(v, (*libc.RawMem)(unsafe.Pointer(p))[:len:len])
	return v, nil
}

// C documentation
//
//	int sqlite3_column_bytes(sqlite3_stmt*, int iCol);
func (c *conn) columnBytes(pstmt uintptr, iCol int) (_ int, err error) {
	v := sqlite3.Xsqlite3_column_bytes(c.tls, pstmt, int32(iCol))
	return int(v), nil
}

// C documentation
//
//	const unsigned char *sqlite3_column_text(sqlite3_stmt*, int iCol);
func (c *conn) columnText(pstmt uintptr, iCol int) (v string, err error) {
	p := sqlite3.Xsqlite3_column_text(c.tls, pstmt, int32(iCol))
	len, err := c.columnBytes(pstmt, iCol)
	if err != nil {
		return "", err
	}

	if p == 0 || len == 0 {
		return "", nil
	}

	b := make([]byte, len)
	copy(b, (*libc.RawMem)(unsafe.Pointer(p))[:len:len])
	return string(b), nil
}

// C documentation
//
//	double sqlite3_column_double(sqlite3_stmt*, int iCol);
func (c *conn) columnDouble(pstmt uintptr, iCol int) (v float64, err error) {
	v = sqlite3.Xsqlite3_column_double(c.tls, pstmt, int32(iCol))
	return v, nil
}

// C documentation
//
//	sqlite3_int64 sqlite3_column_int64(sqlite3_stmt*, int iCol);
func (c *conn) columnInt64(pstmt uintptr, iCol int) (v int64, err error) {
	v = sqlite3.Xsqlite3_column_int64(c.tls, pstmt, int32(iCol))
	return v, nil
}

// C documentation
//
//	int sqlite3_column_type(sqlite3_stmt*, int iCol);
func (c *conn) columnType(pstmt uintptr, iCol int) (_ int, err error) {
	v := sqlite3.Xsqlite3_column_type(c.tls, pstmt, int32(iCol))
	return int(v), nil
}

// C documentation
//
//	const char *sqlite3_column_decltype(sqlite3_stmt*,int);
func (c *conn) columnDeclType(pstmt uintptr, iCol int) string {
	return libc.GoString(sqlite3.Xsqlite3_column_decltype(c.tls, pstmt, int32(iCol)))
}

// C documentation
//
//	const char *sqlite3_column_name(sqlite3_stmt*, int N);
func (c *conn) columnName(pstmt uintptr, n int) (string, error) {
	p := sqlite3.Xsqlite3_column_name(c.tls, pstmt, int32(n))
	return libc.GoString(p), nil
}

// ColumnInfo returns column information for query.
// It does not execute query.
//
// For output columns that are expressions, function calls, or constants —
// or otherwise do not resolve to a single column — the DatabaseName,
// TableName, and OriginName fields of the corresponding ColumnInfo are
// empty, per the sqlite3 contract.
//
// Sample usage:
//
//	err := conn.Raw(func(driverConn any) error {
//		c, ok := sqlite.AsConn(driverConn)
//		if !ok {
//			return fmt.Errorf("not a gosqlite connection: %T", driverConn)
//		}
//		info, err := c.ColumnInfo(query)
//		if err != nil {
//			return err
//		}
//		// use info
//		return nil
//	})
func (c *conn) ColumnInfo(query string) (_ []ColumnInfo, err error) {
	if c.closed() {
		return nil, errConnClosed
	}
	p, err := libc.CString(query)
	if err != nil {
		return nil, err
	}
	defer c.free(p)

	psql := p
	pstmt, err := c.prepareV3(&psql, 0)
	if err != nil {
		return nil, err
	}
	if pstmt == 0 {
		// Empty or comment-only query: no columns to describe.
		return nil, nil
	}
	defer func() {
		if e := c.finalize(pstmt); err == nil {
			err = e
		}
	}()

	n, err := c.columnCount(pstmt)
	if err != nil {
		return nil, err
	}
	info := make([]ColumnInfo, n)
	for i := range n {
		name, err := c.columnName(pstmt, i)
		if err != nil {
			return nil, err
		}
		info[i] = ColumnInfo{
			Name:         name,
			DeclType:     c.columnDeclType(pstmt, i),
			DatabaseName: libc.GoString(sqlite3.Xsqlite3_column_database_name(c.tls, pstmt, int32(i))),
			TableName:    libc.GoString(sqlite3.Xsqlite3_column_table_name(c.tls, pstmt, int32(i))),
			OriginName:   libc.GoString(sqlite3.Xsqlite3_column_origin_name(c.tls, pstmt, int32(i))),
		}
	}
	return info, nil
}

// C documentation
//
//	int sqlite3_column_count(sqlite3_stmt *pStmt);
func (c *conn) columnCount(pstmt uintptr) (_ int, err error) {
	v := sqlite3.Xsqlite3_column_count(c.tls, pstmt)
	return int(v), nil
}

// C documentation
//
//	sqlite3_int64 sqlite3_last_insert_rowid(sqlite3*);
func (c *conn) lastInsertRowID() (v int64, _ error) {
	return sqlite3.Xsqlite3_last_insert_rowid(c.tls, c.db), nil
}

// C documentation
//
//	int sqlite3_changes(sqlite3*);
func (c *conn) changes() (int, error) {
	v := sqlite3.Xsqlite3_changes(c.tls, c.db)
	return int(v), nil
}

// C documentation
//
//	int sqlite3_step(sqlite3_stmt*);
func (c *conn) step(pstmt uintptr) (int, error) {
	for {
		switch rc := sqlite3.Xsqlite3_step(c.tls, pstmt); rc {
		case sqliteLockedSharedcache:
			if err := c.retry(pstmt); err != nil {
				return sqlite3.SQLITE_LOCKED, err
			}
		case
			sqlite3.SQLITE_DONE,
			sqlite3.SQLITE_ROW:

			return int(rc), nil
		default:
			return int(rc), c.errstr(rc)
		}
	}
}

// retry waits until the connection holding the shared-cache lock that made
// pstmt — or the statement being prepared, when pstmt is 0 — return
// SQLITE_LOCKED_SHAREDCACHE releases it. busy_timeout does not apply to that
// code, so the wait is not bounded by it; it ends early, with the context's
// error, once the context of the call (waitCtx) is done, also if it is done
// before the wait begins.
func (c *conn) retry(pstmt uintptr) error {
	mu := mutexAlloc(c.tls)
	m := (*mutex)(unsafe.Pointer(mu))
	m.Lock()
	rc := sqlite3.Xsqlite3_unlock_notify(
		c.tls,
		c.db,
		*(*uintptr)(unsafe.Pointer(&struct {
			f func(*libc.TLS, uintptr, int32)
		}{unlockNotify})),
		mu,
	)
	if rc == sqlite3.SQLITE_LOCKED { // Deadlock, see https://www.sqlite.org/c3ref/unlock_notify.html
		m.Unlock()
		mutexFree(c.tls, mu)
		return c.errstr(rc)
	}

	// The unlock-notify callback or, once the context is done, the
	// context's wake unlocks m, which ends the wait (sqlite3_unlock_notify's
	// documented handshake). context.AfterFunc runs the wake at once if the
	// context is already done.
	ctx := c.waitCtx
	var ctxWoke bool
	var ctxWakeDone chan struct{}
	var stop func() bool
	if ctx != nil && ctx.Done() != nil {
		ctxWakeDone = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			ctxWoke = m.wake()
			close(ctxWakeDone)
		})
	}

	m.Lock()

	// A context wake that has started may still use m, so wait for it.
	if stop != nil && !stop() {
		<-ctxWakeDone
	}

	// Cancel the callback if the context ended the wait. SQLite invokes the
	// callback, and handles this call, under the same mutex, so once this
	// returns no callback is running and mu can be freed.
	sqlite3.Xsqlite3_unlock_notify(c.tls, c.db, 0, 0)
	mutexFree(c.tls, mu)

	if ctxWoke {
		return ctx.Err()
	}
	if pstmt != 0 {
		sqlite3.Xsqlite3_reset(c.tls, pstmt)
	}
	return nil
}

// cBinding records one parameter bind left holding state the driver must
// release after the run: p is the C buffer bind allocated for a text or blob
// argument (SQLite binds it without copying, so it must outlive the step and
// be freed after), or 0 for a Pointer argument, whose Go value SQLite releases
// through its destructor when the parameter is unbound. idx is the parameter
// index, so clearBindings can unbind exactly these parameters — see there for
// why the others must stay bound.
type cBinding struct {
	p   uintptr
	idx int32
}

// bind binds args to the n parameters of pstmt, a single statement, and
// returns the C buffers it allocated, appended to buf[:0]. A positional
// argument (one without a name) that no parameter takes is an error: a
// mistake such as an argument meant for a parameter the SQL lacks. A named
// argument no parameter uses is allowed. On error it frees the buffers and
// returns nil.
func (c *conn) bind(pstmt uintptr, n int, args []driver.NamedValue, buf []cBinding) (allocs []cBinding, err error) {
	f := newArgFinder(args)
	f.track = true
	allocs, _, err = c.bindWith(pstmt, n, &f, buf)
	return allocs, err
}

// bindWith binds the arguments f finds to the n parameters of pstmt (see
// bind). For a script's statement (f.script set) used is the number of
// positional arguments it consumed.
func (c *conn) bindWith(pstmt uintptr, n int, f *argFinder, buf []cBinding) (allocs []cBinding, used int, err error) {
	allocs = buf[:0]
	defer func() {
		if err == nil {
			return
		}

		// Leave no parameter pointing into the buffers freed next.
		_ = c.clearBindings(pstmt, allocs)
		c.freeAllocs(allocs)
		allocs = nil
	}()

	for i := 1; i <= n; i++ {
		name, err := c.bindParameterName(pstmt, i)
		if err != nil {
			return allocs, used, err
		}

		v, found := f.find(name, i)
		if !found {
			if _, numbered := paramNumber(name); numbered {
				return allocs, used, fmt.Errorf("missing argument for parameter %s", name)
			}
			if name != "" {
				return allocs, used, fmt.Errorf("missing named argument %q", name[1:])
			}

			return allocs, used, fmt.Errorf("missing argument with index %d", i)
		}
		if f.track {
			f.bound(v)
		}

		var p uintptr
		switch x := v.Value.(type) {
		case int64:
			if err := c.bindInt64(pstmt, i, x); err != nil {
				return allocs, used, err
			}
		case float64:
			if err := c.bindDouble(pstmt, i, x); err != nil {
				return allocs, used, err
			}
		case bool:
			v := 0
			if x {
				v = 1
			}
			if err := c.bindInt(pstmt, i, v); err != nil {
				return allocs, used, err
			}
		case []byte:
			if p, err = c.bindBlob(pstmt, i, x); err != nil {
				return allocs, used, err
			}
		case string:
			if p, err = c.bindText(pstmt, i, x); err != nil {
				return allocs, used, err
			}
		case time.Time:
			switch c.integerTimeFormat {
			case "unix":
				if err := c.bindInt64(pstmt, i, x.Unix()); err != nil {
					return allocs, used, err
				}
			case "unix_milli":
				if err := c.bindInt64(pstmt, i, x.UnixMilli()); err != nil {
					return allocs, used, err
				}
			case "unix_micro":
				if err := c.bindInt64(pstmt, i, x.UnixMicro()); err != nil {
					return allocs, used, err
				}
			case "unix_nano":
				if err := c.bindInt64(pstmt, i, x.UnixNano()); err != nil {
					return allocs, used, err
				}
			default:
				if p, err = c.bindText(pstmt, i, c.formatTime(x)); err != nil {
					return allocs, used, err
				}
			}

		case nil:
			if p, err = c.bindNull(pstmt, i); err != nil {
				return allocs, used, err
			}
		case *pointerArg:
			if err := c.bindPointerValue(pstmt, i, x); err != nil {
				return allocs, used, err
			}
			// No buffer to free, but unbind it after the run so SQLite's
			// destructor releases the Go value promptly rather than when a
			// cached statement is next reused or finalized.
			allocs = append(allocs, cBinding{idx: int32(i)})
		default:
			return allocs, used, fmt.Errorf("sqlite: invalid driver.Value type %T", x)
		}
		if p != 0 {
			allocs = append(allocs, cBinding{p: p, idx: int32(i)})
		}
	}
	if f.script != nil {
		used = f.script.used
	}
	if f.track {
		if err := f.unbound(); err != nil {
			return allocs, used, err
		}
	}
	return allocs, used, nil
}

// argFinder finds the argument bound to a statement parameter in O(1) per
// parameter instead of scanning every argument for every parameter, which made
// binding quadratic in the number of parameters (a multi-row INSERT with tens
// of thousands of ? paid hundreds of milliseconds per execution). Its result
// is always the argument scanArgs would return. Ported from modernc.org/sqlite.
type argFinder struct {
	args    []driver.NamedValue
	byName  map[string]int // index of the first argument with a name, built on first use
	ordered bool           // args[j].Ordinal == j+1 for every j
	named   bool           // some argument has a name

	script *scriptArgs // set for a statement of a multi-statement script

	// track has bind record the positional arguments it binds, in mask for
	// ordinals 1 to 64 and in more beyond, to report one it did not.
	track bool
	mask  uint64
	more  map[int]bool
}

// bound records that the argument v was bound.
func (f *argFinder) bound(v driver.NamedValue) {
	switch o := v.Ordinal; {
	case v.Name != "" || o < 1:
	case o <= 64:
		f.mask |= 1 << (o - 1)
	default:
		if f.more == nil {
			f.more = map[int]bool{}
		}
		f.more[o] = true
	}
}

// unbound reports the first positional argument bound did not record. One
// with an ordinal below 1, which no parameter can take, is not judged.
func (f *argFinder) unbound() error {
	for _, a := range f.args {
		if a.Name != "" || a.Ordinal < 1 {
			continue
		}
		if a.Ordinal <= 64 && f.mask&(1<<(a.Ordinal-1)) != 0 || f.more[a.Ordinal] {
			continue
		}
		return fmt.Errorf("sqlite: argument %d has no parameter to bind to", a.Ordinal)
	}
	return nil
}

// scriptArgs is how a statement of a multi-statement script finds its
// arguments: its positional parameters (?, ?NNN, $NNN) number the arguments
// without a name from the first one the statements before it left unused, and
// a named parameter finds its argument by name, in every statement. So
// "INSERT INTO t VALUES (?); INSERT INTO t VALUES (?)" with arguments 1, 2
// inserts 1 and 2, as mattn/go-sqlite3 does. A statement consumes the
// positional arguments up to the last one it binds.
//
// Named arguments take no positional place here, unlike in a single
// statement, where the ordinal of an argument is its place among all of them
// (named ones included) and ?NNN takes the NNNth argument: "SELECT :a, ?2"
// alone with (a, 5) binds 5, and as a script's statement asks for a second
// positional argument. Don't mix ?NNN with named arguments in a script.
type scriptArgs struct {
	unnamed []int // indices in args of the arguments without a name, in order
	start   int   // the positional arguments the statements before consumed
	named   int   // named parameters of the statement found so far
	used    int   // the statement's last positional argument, from start
}

// newScriptArgs returns the scriptArgs of a script's first statement.
func newScriptArgs(args []driver.NamedValue) *scriptArgs {
	s := &scriptArgs{}
	for j := range args {
		// An ordinal below 1 is no argument database/sql passes; as in a
		// single statement no parameter takes it, and it is not reported.
		if args[j].Name == "" && args[j].Ordinal >= 1 {
			s.unnamed = append(s.unnamed, j)
		}
	}
	return s
}

// next readies s for the script's next statement.
func (s *scriptArgs) next() {
	s.start += s.used
	s.named, s.used = 0, 0
}

// unused reports the first positional argument no statement of the script
// took (see bind).
func (s *scriptArgs) unused(args []driver.NamedValue) error {
	if s.start < len(s.unnamed) {
		return fmt.Errorf("sqlite: argument %d has no parameter to bind to (%d positional arguments, %d used)",
			args[s.unnamed[s.start]].Ordinal, len(s.unnamed), s.start)
	}
	return nil
}

// find is argFinder.find for a script's statement; bind asks for the
// parameters in index order, which the count of named ones relies on.
func (s *scriptArgs) find(f *argFinder, name string, i int) (driver.NamedValue, bool) {
	k := i - s.named // an anonymous parameter's place among the positional ones
	if name != "" {
		num, ok := paramNumber(name)
		if !ok {
			s.named++
			if f.named {
				if j, ok := f.nameIndex(name[1:]); ok {
					return f.args[j], true
				}
			}
			return driver.NamedValue{}, false
		}
		k = num
	}
	s.used = max(s.used, k)
	if j := s.start + k - 1; k >= 1 && j < len(s.unnamed) {
		return f.args[s.unnamed[j]], true
	}
	return driver.NamedValue{}, false
}

// paramNumber returns NNN of a ?NNN or $NNN parameter name — scanArgs's rule:
// NNN matches strconv.Itoa of an ordinal >= 1, so no sign and no leading zero.
func paramNumber(name string) (int, bool) {
	if len(name) > 1 && (name[0] == '?' || name[0] == '$') && name[1] >= '1' && name[1] <= '9' {
		if k, err := strconv.Atoi(name[1:]); err == nil {
			return k, true
		}
	}
	return 0, false
}

func newArgFinder(args []driver.NamedValue) argFinder {
	f := argFinder{args: args, ordered: true}
	for j := range args {
		f.ordered = f.ordered && args[j].Ordinal == j+1
		f.named = f.named || args[j].Name != ""
	}
	return f
}

// find returns the argument scanArgs(f.args, name, i) returns. database/sql
// passes args ordered by Ordinal from 1, so the argument with ordinal k is
// args[k-1]; out-of-order args fall back to the linear scan.
func (f *argFinder) find(name string, i int) (driver.NamedValue, bool) {
	if f.script != nil {
		return f.script.find(f, name, i)
	}
	if !f.ordered {
		return scanArgs(f.args, name, i)
	}

	ord := i
	if name != "" {
		// scanArgs matches ?NNN and $NNN if NNN == strconv.Itoa(v.Ordinal).
		ord, _ = paramNumber(name)
	}
	j := -1 // index of the first matching argument
	if ord >= 1 && ord <= len(f.args) {
		j = ord - 1
	}
	if name != "" && f.named {
		if k, ok := f.nameIndex(name[1:]); ok && (j < 0 || k < j) {
			j = k
		}
	}
	if j < 0 {
		return driver.NamedValue{}, false
	}
	return f.args[j], true
}

// nameIndex returns the index of the first argument with the given name.
func (f *argFinder) nameIndex(name string) (int, bool) {
	// Up to a few dozen arguments, scanning beats building the map.
	if len(f.args) <= 32 {
		for j := range f.args {
			if f.args[j].Name == name {
				return j, true
			}
		}
		return 0, false
	}
	if f.byName == nil {
		f.byName = make(map[string]int, len(f.args))
		for j := len(f.args) - 1; j >= 0; j-- {
			if f.args[j].Name != "" {
				f.byName[f.args[j].Name] = j
			}
		}
	}
	j, ok := f.byName[name]
	return j, ok
}

// scanArgs returns the first argument in args matching the parameter at index
// i named name ("" for an anonymous parameter). It is linear in len(args) and
// defines the matching rules argFinder must reproduce.
func scanArgs(args []driver.NamedValue, name string, i int) (driver.NamedValue, bool) {
	for _, v := range args {
		if name != "" {
			// For ?NNN and $NNN params, match if NNN == v.Ordinal.
			//
			// Supporting this for $NNN is a special case that makes eg
			// `select $1, $2, $3 ...` work without needing to use
			// sql.Named.
			if (name[0] == '?' || name[0] == '$') && name[1:] == strconv.Itoa(v.Ordinal) {
				return v, true
			}

			// sqlite supports '$', '@' and ':' prefixes for string
			// identifiers and '?' for numeric, so we cannot
			// combine different prefixes with the same name
			// because `database/sql` requires variable names
			// to start with a letter
			if name[1:] == v.Name {
				return v, true
			}
		} else if v.Ordinal == i {
			return v, true
		}
	}
	return driver.NamedValue{}, false
}

// C documentation
//
//	int sqlite3_bind_null(sqlite3_stmt*, int);
func (c *conn) bindNull(pstmt uintptr, idx1 int) (uintptr, error) {
	if rc := sqlite3.Xsqlite3_bind_null(c.tls, pstmt, int32(idx1)); rc != sqlite3.SQLITE_OK {
		return 0, c.errstr(rc)
	}

	return 0, nil
}

// C documentation
//
//	int sqlite3_bind_text(sqlite3_stmt*,int,const char*,int,void(*)(void*));
func (c *conn) bindText(pstmt uintptr, idx1 int, value string) (uintptr, error) {
	if len(value) > math.MaxInt32 {
		return 0, errBindValueTooLarge
	}
	p, err := libc.CString(value)
	if err != nil {
		return 0, err
	}

	if rc := sqlite3.Xsqlite3_bind_text(c.tls, pstmt, int32(idx1), p, int32(len(value)), 0); rc != sqlite3.SQLITE_OK {
		c.free(p)
		return 0, c.errstr(rc)
	}

	return p, nil
}

// C documentation
//
//	int sqlite3_bind_int(sqlite3_stmt*, int, int);
func (c *conn) bindInt(pstmt uintptr, idx1, value int) (err error) {
	if rc := sqlite3.Xsqlite3_bind_int(c.tls, pstmt, int32(idx1), int32(value)); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}

	return nil
}

// C documentation
//
//	int sqlite3_bind_double(sqlite3_stmt*, int, double);
func (c *conn) bindDouble(pstmt uintptr, idx1 int, value float64) (err error) {
	if rc := sqlite3.Xsqlite3_bind_double(c.tls, pstmt, int32(idx1), value); rc != 0 {
		return c.errstr(rc)
	}

	return nil
}

// C documentation
//
//	int sqlite3_bind_int64(sqlite3_stmt*, int, sqlite3_int64);
func (c *conn) bindInt64(pstmt uintptr, idx1 int, value int64) (err error) {
	if rc := sqlite3.Xsqlite3_bind_int64(c.tls, pstmt, int32(idx1), value); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}

	return nil
}

// C documentation
//
//	const char *sqlite3_bind_parameter_name(sqlite3_stmt*, int);
func (c *conn) bindParameterName(pstmt uintptr, i int) (string, error) {
	p := sqlite3.Xsqlite3_bind_parameter_name(c.tls, pstmt, int32(i))
	return libc.GoString(p), nil
}

// C documentation
//
//	int sqlite3_bind_parameter_count(sqlite3_stmt*);
func (c *conn) bindParameterCount(pstmt uintptr) (_ int, err error) {
	r := sqlite3.Xsqlite3_bind_parameter_count(c.tls, pstmt)
	return int(r), nil
}

// C documentation
//
//	int sqlite3_finalize(sqlite3_stmt *pStmt);
func (c *conn) finalize(pstmt uintptr) error {
	for i := len(c.prepared) - 1; i >= 0; i-- {
		if c.prepared[i] == pstmt {
			last := len(c.prepared) - 1
			c.prepared[i] = c.prepared[last]
			c.prepared = c.prepared[:last]
			break
		}
	}
	if rc := sqlite3.Xsqlite3_finalize(c.tls, pstmt); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}

	return nil
}

// C documentation
//
//	int sqlite3_prepare_v3(
//	sqlite3 *db,            /* Database handle */
//	const char *zSql,       /* SQL statement, UTF-8 encoded */
//	int nByte,              /* Maximum length of zSql in bytes. */
//	unsigned int prepFlags, /* Zero or more SQLITE_PREPARE_ flags */
//	sqlite3_stmt **ppStmt,  /* OUT: Statement handle */
//	const char **pzTail     /* OUT: Pointer to unused portion of zSql */
//	);
//
// With prepFlags 0 it is sqlite3_prepare_v2. The statement is recorded in
// c.prepared until finalize.
func (c *conn) prepareV3(zSQL *uintptr, prepFlags uint32) (pstmt uintptr, err error) {
	var ppstmt, pptail uintptr

	defer func() {
		c.free(ppstmt)
		c.free(pptail)
	}()

	if ppstmt, err = c.malloc(int(ptrSize)); err != nil {
		return 0, err
	}

	if pptail, err = c.malloc(int(ptrSize)); err != nil {
		return 0, err
	}

	for {
		// https://gitlab.com/cznic/sqlite/-/issues/236
		switch rc := sqlite3.Xsqlite3_prepare_v3(c.tls, c.db, *zSQL, -1, prepFlags, ppstmt, pptail); rc {
		case sqlite3.SQLITE_OK:
			*zSQL = *(*uintptr)(unsafe.Pointer(pptail))
			pstmt = *(*uintptr)(unsafe.Pointer(ppstmt))
			if pstmt != 0 {
				c.prepared = append(c.prepared, pstmt)
			}
			return pstmt, nil
		case sqliteLockedSharedcache:
			if err := c.retry(0); err != nil {
				return 0, err
			}
		default:
			return 0, c.errstr(rc)
		}
	}
}

// C documentation
//
//	void sqlite3_interrupt(sqlite3*);
func (c *conn) interrupt(pdb uintptr) (err error) {
	c.Lock() // Defend against race with .Close invoked by context handling.

	defer c.Unlock()

	if c.tls != nil {
		// Runs on the context watcher's goroutine while the connection's
		// own goroutine may be inside SQLite on c.tls, so use a TLS of its
		// own rather than share one that isn't safe for concurrent use.
		// sqlite3_interrupt itself is a single atomic store, safe to call
		// from another thread on a NOMUTEX connection.
		tls := libc.NewTLS()
		sqlite3.Xsqlite3_interrupt(tls, pdb)
		tls.Close()
	}
	return nil
}

// IsInterrupted reports whether [sqlite3_is_interrupted] returns true
// for this connection — i.e. whether a prior call to [sqlite3_interrupt]
// has set the interrupt flag but the running operation hasn't observed
// it yet.
//
// Use case: virtual-table implementations that loop in Go between
// SQLite calls (BFS walks, full-vocab scans, pivot expansions) won't
// observe an interrupt fired against the parent statement until the
// next SQLite call boundary. Polling IsInterrupted between loop
// iterations lets such vtabs honor cancellation of the enclosing
// QueryContext.
//
// Returns false if the connection is closed.
func (c *conn) IsInterrupted() bool {
	return c.db != 0 && sqlite3.Xsqlite3_is_interrupted(c.tls, c.db) != 0
}

// C documentation
//
//	int sqlite3_extended_result_codes(sqlite3*, int onoff);
func (c *conn) extendedResultCodes(on bool) error {
	if rc := sqlite3.Xsqlite3_extended_result_codes(c.tls, c.db, libc.Bool32(on)); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}

	return nil
}

// C documentation
//
//	int sqlite3_open_v2(
//	const char *filename,   /* Database filename (UTF-8) */
//	sqlite3 **ppDb,         /* OUT: SQLite db handle */
//	int flags,              /* Flags */
//	const char *zVfs        /* Name of VFS module to use */
//	);
func (c *conn) openV2(name, vfsName string, flags int32) (uintptr, error) {
	var p, s, vfs uintptr

	defer func() {
		if p != 0 {
			c.free(p)
		}
		if s != 0 {
			c.free(s)
		}
		if vfs != 0 {
			c.free(vfs)
		}
	}()

	p, err := c.malloc(int(ptrSize))
	if err != nil {
		return 0, err
	}

	if s, err = libc.CString(name); err != nil {
		return 0, err
	}

	if vfsName != "" {
		if vfs, err = libc.CString(vfsName); err != nil {
			return 0, err
		}
	}

	if rc := sqlite3.Xsqlite3_open_v2(c.tls, s, p, flags, vfs); rc != sqlite3.SQLITE_OK {
		dbh := *(*uintptr)(unsafe.Pointer(p))
		// Per SQLite docs, sqlite3_open_v2 may allocate a handle even on
		// failure. The error message is stored on that handle, and it must
		// be closed to avoid leaking resources.
		var err error
		if dbh != 0 {
			// Opening already reads the file header, but extended result codes
			// are not on yet, so rc is only the primary code of a failed read.
			err = errstrForDB(c.tls, sqlite3.Xsqlite3_extended_errcode(c.tls, dbh), dbh)
			sqlite3.Xsqlite3_close_v2(c.tls, dbh)
		} else {
			err = c.errstr(rc)
		}
		return 0, err
	}

	return *(*uintptr)(unsafe.Pointer(p)), nil
}

func (c *conn) malloc(n int) (uintptr, error) {
	if p := libc.Xmalloc(c.tls, types.Size_t(n)); p != 0 || n == 0 {
		return p, nil
	}

	return 0, fmt.Errorf("sqlite: cannot allocate %d bytes of memory", n)
}

func (c *conn) free(p uintptr) {
	if p != 0 {
		libc.Xfree(c.tls, p)
	}
}

// freeAllocs frees the text and blob buffers bind allocated. Unbind them
// first (clearBindings) unless the statement is being finalized.
func (c *conn) freeAllocs(allocs []cBinding) {
	for _, v := range allocs {
		c.free(v.p) // free ignores 0 (Pointer arguments own no buffer)
	}
}

// C documentation
//
//	const char *sqlite3_errstr(int);
func (c *conn) errstr(rc int32) error {
	return errstrForDB(c.tls, rc, c.db)
}

func errstrForDB(tls *libc.TLS, rc int32, db uintptr) error {
	pStr := sqlite3.Xsqlite3_errstr(tls, rc)
	str := libc.GoString(pStr)
	var s string
	if rc&0xff == sqlite3.SQLITE_BUSY { // rc may be an extended code (openV2)
		s = " (SQLITE_BUSY)"
	}
	if db == 0 {
		return &Error{msg: fmt.Sprintf("%s (%v)%s", str, rc, s), code: int(rc)}
	}
	pMsg := sqlite3.Xsqlite3_errmsg(tls, db)
	switch msg := libc.GoString(pMsg); {
	case msg == str:
		return &Error{msg: fmt.Sprintf("%s (%v)%s", str, rc, s), code: int(rc)}
	default:
		return &Error{msg: fmt.Sprintf("%s: %s (%v)%s", str, msg, rc, s), code: int(rc)}
	}
}

// Begin starts a transaction.
//
// Deprecated: Drivers should implement ConnBeginTx instead (or additionally).
func (c *conn) Begin() (dt driver.Tx, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p: (driver.Tx %p, err %v)", c, dt, err)
		}()
	}
	return c.begin(context.Background(), driver.TxOptions{})
}

func (c *conn) begin(ctx context.Context, opts driver.TxOptions) (t driver.Tx, err error) {
	return newTx(ctx, c, opts)
}

// Close invalidates and potentially stops any current prepared statements and
// transactions, marking this connection as no longer in use.
//
// Because the sql package maintains a free pool of connections and only calls
// Close when there's a surplus of idle connections, it shouldn't be necessary
// for drivers to do their own connection caching.
func (c *conn) Close() (err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p: err %v", c, err)
		}()
	}
	c.Lock() // Defend against race with .interrupt invoked by context handling.

	defer c.Unlock()

	if c.db != 0 {
		c.closeOpenSessions()
		closeErr := c.closeV2(c.db)
		// With a statement still open, sqlite3_close_v2 leaves the connection
		// a zombie that keeps the whole database, its file descriptors, its
		// VFS and its transaction with its lock alive until the statement is
		// finalized; finalizing the last one completes the close. So the
		// cached statements and every other statement the driver prepared
		// that is still open are finalized now. database/sql closes its
		// statements before it closes a connection; the others are a
		// statement the driver's user left open. This runs after close_v2,
		// not before, because close_v2 disconnects the virtual tables first,
		// and a Go one (ext/statement) closes a statement of its own then,
		// which may go to the cache. Hooks, functions and the VFS are released
		// only after it, since the zombie's close calls their destructors. A
		// stmt or rows of the connection closed afterwards does nothing, and
		// one used afterwards returns driver.ErrBadConn (see closed).
		if c.stmts != nil {
			for _, e := range c.stmts.drainAll() {
				_ = c.finalize(e.pstmt)
				c.free(e.psql)
			}
		}
		for _, pstmt := range c.prepared {
			sqlite3.Xsqlite3_finalize(c.tls, pstmt)
		}
		c.prepared = nil
		c.dropHookHandlers()
		unregisterConn(c.db)
		c.db = 0
		c.releaseVFS()
		if closeErr != nil {
			return closeErr
		}
	}

	if c.tls != nil {
		c.tls.Close()
		c.tls = nil
	}
	return nil
}

// cacheEnabled reports whether the statement cache keeps statements.
func (c *conn) cacheEnabled() bool { return c.stmts != nil && c.stmts.enabled() }

// closed reports whether Close has released the database handle. The
// statements prepared on it were finalized then, so the pstmt of a stmt or rows
// of this connection must not be touched any more.
func (c *conn) closed() bool { return c.db == 0 }

// releaseVFS ends the conn's use of its VFS (see vfsUser), once.
func (c *conn) releaseVFS() {
	if c.vfsUser != "" {
		cabi.ReleaseVFS(c.vfsUser)
		c.vfsUser = ""
	}
}

// C documentation
//
//	int sqlite3_close_v2(sqlite3*);
func (c *conn) closeV2(db uintptr) error {
	if rc := sqlite3.Xsqlite3_close_v2(c.tls, db); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}

	return nil
}

// ResetSession is called prior to executing a query on the connection if the
// connection has been used before. If the driver returns ErrBadConn the
// connection is discarded.
func (c *conn) ResetSession(ctx context.Context) error {
	if !c.usable() {
		return driver.ErrBadConn
	}

	return nil
}

// IsValid is called prior to placing the connection into the connection pool.
// The connection will be discarded if false is returned.
func (c *conn) IsValid() bool {
	return c.usable()
}

func (c *conn) usable() bool {
	if c.db == 0 {
		return false
	}
	// In-memory databases live only in this connection; discarding it
	// because the previous query was interrupted (e.g. a canceled
	// QueryContext) destroys the database. Keep it usable so database/sql
	// returns it to the pool rather than dropping it. See the inMemory field.
	if c.inMemory {
		return true
	}
	return sqlite3.Xsqlite3_is_interrupted(c.tls, c.db) == 0
}

type userDefinedFunction struct {
	zFuncName uintptr
	nArg      int32
	eTextRep  int32
	pApp      uintptr

	scalar bool
}

func (c *conn) createFunctionInternal(fun *userDefinedFunction) error {
	var rc int32

	if fun.scalar {
		rc = sqlite3.Xsqlite3_create_function(
			c.tls,
			c.db,
			fun.zFuncName,
			fun.nArg,
			fun.eTextRep,
			fun.pApp,
			cFuncPointer(funcTrampoline),
			0,
			0,
		)
	} else {
		rc = sqlite3.Xsqlite3_create_window_function(
			c.tls,
			c.db,
			fun.zFuncName,
			fun.nArg,
			fun.eTextRep,
			fun.pApp,
			cFuncPointer(stepTrampoline),
			cFuncPointer(finalTrampoline),
			cFuncPointer(valueTrampoline),
			cFuncPointer(inverseTrampoline),
			0,
		)
	}

	if rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}
	return nil
}

func (c *conn) createCollationInternal(coll *collation) error {
	rc := sqlite3.Xsqlite3_create_collation_v2(
		c.tls,
		c.db,
		coll.zName,
		coll.enc,
		coll.pApp,
		cFuncPointer(collationTrampoline),
		0,
	)
	if rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}
	return nil
}

// Execer is an optional interface that may be implemented by a Conn.
//
// If a Conn does not implement Execer, the sql package's DB.Exec will first
// prepare a query, execute the statement, and then close the statement.
//
// Exec may return ErrSkip.
//
// Deprecated: Drivers should implement ExecerContext instead.
func (c *conn) Exec(query string, args []driver.Value) (dr driver.Result, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, query %q, args %v: (driver.Result %p, err %v)", c, query, args, dr, err)
		}()
	}
	return c.exec(context.Background(), query, toNamedValues(args))
}

func (c *conn) exec(ctx context.Context, query string, args []driver.NamedValue) (r driver.Result, err error) {
	// Not c.prepare: the statement is closed before exec returns, so it is
	// kept, and persistent, only if the statement cache takes it (see
	// newStmt).
	s, err := c.newStmtContext(ctx, query, c.cacheEnabled())
	if err != nil {
		return nil, err
	}

	defer func() {
		if err2 := s.Close(); err2 != nil && err == nil {
			err = err2
		}
	}()

	return s.exec(ctx, args)
}

// Prepare returns a prepared statement, bound to this connection.
func (c *conn) Prepare(query string) (ds driver.Stmt, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, query %q: (driver.Stmt %p, err %v)", c, query, ds, err)
		}()
	}
	return c.prepare(context.Background(), query)
}

// prepare prepares query as the statement Prepare and PrepareContext return,
// which database/sql keeps for reuse (*sql.Stmt), so it is prepared with
// SQLITE_PREPARE_PERSISTENT (see newStmt).
func (c *conn) prepare(ctx context.Context, query string) (driver.Stmt, error) {
	s, err := c.newStmtContext(ctx, query, true)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// newStmtContext is newStmt for a call with a context: an already-done ctx
// fails at once with ctx.Err(), and preparing — which can wait for a lock
// under busy_timeout, or for a shared-cache lock — ends that wait once ctx is
// done, reporting ctx.Err(). Only the waits watch ctx. On a closed connection
// it returns driver.ErrBadConn.
func (c *conn) newStmtContext(ctx context.Context, query string, persistent bool) (*stmt, error) {
	if c.closed() {
		return nil, driver.ErrBadConn
	}
	if err := ctxDone(ctx); err != nil {
		return nil, err
	}
	var s *stmt
	err := c.withWaitCtx(ctx, func() (err error) {
		s, err = newStmt(c, query, persistent)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Queryer is an optional interface that may be implemented by a Conn.
//
// If a Conn does not implement Queryer, the sql package's DB.Query will first
// prepare a query, execute the statement, and then close the statement.
//
// Query may return ErrSkip.
//
// Deprecated: Drivers should implement QueryerContext instead.
func (c *conn) Query(query string, args []driver.Value) (dr driver.Rows, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, query %q, args %v: (driver.Rows %p, err %v)", c, query, args, dr, err)
		}()
	}
	return c.query(context.Background(), query, toNamedValues(args))
}

func (c *conn) query(ctx context.Context, query string, args []driver.NamedValue) (r driver.Rows, err error) {
	// Use newStmtContext directly, not c.prepare: the statement is closed
	// below with its rows open, which hands them its handle. The prepare's lock waits end
	// with ctx, as ExecContext's do. The rows finalize the statement when
	// they close, so it is not persistent (see newStmt).
	s, err := c.newStmtContext(ctx, query, false)
	if err != nil {
		return nil, err
	}

	r, err = s.query(ctx, args)
	if err != nil {
		s.Close()
		return nil, err
	}

	// The statement is closed now, with the rows still open: they take its
	// prepared-statement handle over and finalize it when they close (see
	// stmt.Close), so a one-shot query's statement is not kept.
	if err := s.Close(); err != nil {
		r.Close()
		return nil, err
	}

	return r, nil
}

// Serialize returns a serialization of the main database. For an ordinary on-disk
// database file, the serialization is just a copy of the disk file. For an in-memory
// database or a "TEMP" database, the serialization is the same sequence of bytes
// which would be written to disk if that database where backed up to disk.
func (c *conn) Serialize() (v []byte, err error) {
	if c.closed() {
		return nil, errConnClosed
	}
	pLen := c.tls.Alloc(8)
	defer c.tls.Free(8)

	zSchema := sqlite3.Xsqlite3_db_name(c.tls, c.db, 0)
	if zSchema == 0 {
		return nil, fmt.Errorf("failed to get main db name")
	}

	pBuf := sqlite3.Xsqlite3_serialize(c.tls, c.db, zSchema, pLen, 0)
	bufLen := *(*sqlite3.Sqlite3_int64)(unsafe.Pointer(pLen))
	if pBuf != 0 {
		defer sqlite3.Xsqlite3_free(c.tls, pBuf)
	}
	if bufLen <= 0 {
		return nil, fmt.Errorf("invalid length returned: %d", bufLen)
	} else if pBuf == 0 || bufLen == 0 {
		return nil, nil
	}

	v = make([]byte, bufLen)
	copy(v, (*libc.RawMem)(unsafe.Pointer(pBuf))[:bufLen:bufLen])
	return v, nil
}

// Deserialize restores a database from the content returned by Serialize.
func (c *conn) Deserialize(buf []byte) (err error) {
	if c.closed() {
		return errConnClosed
	}
	if c.readOnlyTx {
		return errReadOnlyTx
	}
	bufLen := len(buf)
	if bufLen == 0 {
		return fmt.Errorf("sqlite: empty buffer passed to Deserialize")
	}
	pBuf := sqlite3.Xsqlite3_malloc64(c.tls, uint64(bufLen))
	if pBuf == 0 {
		return fmt.Errorf("sqlite: cannot allocate %d bytes for deserialize", bufLen)
	}

	copy((*libc.RawMem)(unsafe.Pointer(pBuf))[:bufLen:bufLen], buf)

	zSchema := sqlite3.Xsqlite3_db_name(c.tls, c.db, 0)
	if zSchema == 0 {
		sqlite3.Xsqlite3_free(c.tls, pBuf)
		return fmt.Errorf("failed to get main db name")
	}

	rc := sqlite3.Xsqlite3_deserialize(c.tls, c.db, zSchema, pBuf, int64(bufLen), int64(bufLen), sqlite3.SQLITE_DESERIALIZE_RESIZEABLE|sqlite3.SQLITE_DESERIALIZE_FREEONCLOSE)
	if rc != sqlite3.SQLITE_OK {
		// FREEONCLOSE only transfers ownership of pBuf to SQLite on
		// success; on failure we still own it.
		sqlite3.Xsqlite3_free(c.tls, pBuf)
		return c.errstr(rc)
	}
	return nil
}

// NewBackup returns a Backup object that will create an online backup of
// current database to the databased pointed by the passed URI.
func (c *conn) NewBackup(dstUri string) (*Backup, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	dstConn, err := newConn(dstUri)
	if err != nil {
		return nil, err
	}
	backup, err := c.backup(dstConn, false)
	if err != nil {
		dstConn.Close()
	}
	return backup, err
}

// NewRestore returns a Backup object that will restore a backup to current
// database from the databased pointed by the passed URI.
func (c *conn) NewRestore(srcUri string) (*Backup, error) {
	if c.closed() {
		return nil, errConnClosed
	}
	if c.readOnlyTx {
		return nil, errReadOnlyTx
	}
	srcConn, err := newConn(srcUri)
	if err != nil {
		return nil, err
	}
	backup, err := c.backup(srcConn, true)
	if err != nil {
		srcConn.Close()
	}
	return backup, err
}

func (c *conn) backup(remoteConn *conn, restore bool) (_ *Backup, finalErr error) {
	srcSchema := sqlite3.Xsqlite3_db_name(c.tls, c.db, 0)
	if srcSchema == 0 {
		return nil, fmt.Errorf("failed to get main source db name")
	}

	dstSchema := sqlite3.Xsqlite3_db_name(remoteConn.tls, remoteConn.db, 0)
	if dstSchema == 0 {
		return nil, fmt.Errorf("failed to get main destination db name")
	}

	var pBackup uintptr
	if restore {
		pBackup = sqlite3.Xsqlite3_backup_init(c.tls, c.db, srcSchema, remoteConn.db, dstSchema)
	} else {
		pBackup = sqlite3.Xsqlite3_backup_init(c.tls, remoteConn.db, dstSchema, c.db, srcSchema)
	}
	if pBackup <= 0 {
		destDb := remoteConn.db
		if restore {
			destDb = c.db
		}
		rc := sqlite3.Xsqlite3_errcode(c.tls, destDb)
		return nil, errstrForDB(c.tls, rc, destDb)
	}

	return &Backup{srcConn: c, dstConn: remoteConn, pBackup: pBackup}, nil
}

// C documentation
//
//	int sqlite3_limit(sqlite3*, int id, int newVal);
func (c *conn) limit(id int, newVal int) int {
	return c.SetLimit(id, newVal)
}

// C documentation
//
//	int sqlite3_bind_blob(sqlite3_stmt*, int, const void*, int n, void(*)(void*));
func (c *conn) bindBlob(pstmt uintptr, idx1 int, value []byte) (uintptr, error) {
	if value == nil {
		if rc := sqlite3.Xsqlite3_bind_null(c.tls, pstmt, int32(idx1)); rc != sqlite3.SQLITE_OK {
			return 0, c.errstr(rc)
		}
		return 0, nil
	}
	if len(value) > math.MaxInt32 {
		return 0, errBindValueTooLarge
	}

	p, err := c.malloc(len(value))
	if err != nil {
		return 0, err
	}
	if len(value) != 0 {
		copy((*libc.RawMem)(unsafe.Pointer(p))[:len(value):len(value)], value)
	}
	if rc := sqlite3.Xsqlite3_bind_blob(c.tls, pstmt, int32(idx1), p, int32(len(value)), 0); rc != sqlite3.SQLITE_OK {
		c.free(p)
		return 0, c.errstr(rc)
	}

	return p, nil
}

// Ping implements driver.Pinger
func (c *conn) Ping(ctx context.Context) (err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, ctx %p: err %v", c, ctx, err)
		}()
	}
	_, err = c.ExecContext(ctx, "select 1", nil)
	return err
}

// BeginTx implements driver.ConnBeginTx
func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (dt driver.Tx, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, ctx %p, opts %+v: (driver.Tx %v, err %v)", c, ctx, opts, dt, err)
		}()
	}
	return c.begin(ctx, opts)
}

// PrepareContext implements driver.ConnPrepareContext
func (c *conn) PrepareContext(ctx context.Context, query string) (ds driver.Stmt, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, ctx %p, query %q: (driver.Stmt %v, err %v)", c, ctx, query, ds, err)
		}()
	}
	return c.prepare(ctx, query)
}

// ExecContext implements driver.ExecerContext
func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (dr driver.Result, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, ctx %p, query %q, args %v: (driver.Result %p, err %v)", c, ctx, query, args, dr, err)
		}()
	}
	return c.exec(ctx, query, args)
}

// QueryContext implements driver.QueryerContext
func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (dr driver.Rows, err error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p, ctx %p, query %q, args %v: (driver.Rows %p, err %v)", c, ctx, query, args, dr, err)
		}()
	}
	return c.query(ctx, query, args)
}

// IsReadOnly reports whether the database schema specified by dbName is read-only.
//
// dbName is the internal name of the attached database, not the filename.
// Use "main" for the primary database, "temp" for the temporary database,
// or the name used in an ATTACH statement.
func (c *conn) IsReadOnly(schema string) (bool, error) {
	if dmesgs {
		defer func() {
			dmesg("conn %p", c)
		}()
	}
	if c.closed() {
		return false, errConnClosed
	}
	cs, err := libc.CString(schema)
	if err != nil {
		return false, err
	}

	defer libc.Xfree(c.tls, cs)

	switch r := sqlite3.Xsqlite3_db_readonly(c.tls, c.db, cs); r {
	case 1:
		return true, nil
	case 0:
		return false, nil
	case -1:
		return false, fmt.Errorf("not a name of a database on connection: '%s'", schema)
	default:
		return false, fmt.Errorf("unexpected sqlite3_db_readonly(%q) return value: %v", schema, r)
	}
}

// CheckNamedValue lets database/sql know which Go types this driver
// accepts as parameter values without conversion. The default
// converter (driver.DefaultParameterConverter) handles primitives;
// we additionally accept [*pointerArg] (the wrapper [Pointer] returns)
// and pass it through verbatim so bind() can route it via
// sqlite3_bind_pointer. Everything else falls back to the default.
func (c *conn) CheckNamedValue(nv *driver.NamedValue) error {
	if _, ok := nv.Value.(*pointerArg); ok {
		return nil
	}
	converted, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = converted
	return nil
}
