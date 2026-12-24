// Copyright 2017 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

//go:generate go run generator.go -full-path-comments

package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"net/url"
	"runtime"
	"sort"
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

var (
	_ driver.Conn   = (*conn)(nil)
	_ driver.Driver = (*Driver)(nil)
	//lint:ignore SA1019 kept alongside ExecerContext for database/sql back-compat (staticcheck CLI)
	_ driver.Execer = (*conn)(nil) //nolint:staticcheck // golangci-lint
	//lint:ignore SA1019 kept alongside QueryerContext for database/sql back-compat (staticcheck CLI)
	_ driver.Queryer                        = (*conn)(nil) //nolint:staticcheck // golangci-lint
	_ driver.Result                         = (*result)(nil)
	_ driver.Rows                           = (*rows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*rows)(nil)
	_ driver.RowsColumnTypeLength           = (*rows)(nil)
	_ driver.RowsColumnTypeNullable         = (*rows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*rows)(nil)
	_ driver.RowsColumnTypeScanType         = (*rows)(nil)
	_ driver.Stmt                           = (*stmt)(nil)
	_ driver.Tx                             = (*tx)(nil)
	_ error                                 = (*Error)(nil)
)

// Driver names registered with the database/sql package.
const (
	// DriverName is the primary registration name: "sqlite".
	DriverName = "sqlite"
	// DriverNameSQLite3 is the compatibility registration: "sqlite3".
	// Registered so existing code that opens with sql.Open("sqlite3", ...)
	// keeps working unchanged — historically that name was claimed by the
	// cgo-based sqlite3 driver, and downstream code that targets it can
	// switch by swapping its import for this package without touching DSNs.
	DriverNameSQLite3 = "sqlite3"
)

const (
	driverName              = DriverName
	ptrSize                 = unsafe.Sizeof(uintptr(0))
	sqliteLockedSharedcache = sqlite3.SQLITE_LOCKED | (1 << 8)
)

func init() {
	drv := newDriver()
	sql.Register(DriverName, drv)
	sql.Register(DriverNameSQLite3, drv)
	sqlite3.PatchIssue199() // https://gitlab.com/cznic/sqlite/-/issues/199
}

// Inspired by mattn/go-sqlite3: https://github.com/mattn/go-sqlite3/blob/ab91e934/sqlite3.go#L210-L226
//
// These time.Parse formats handle formats 1 through 7 listed at https://www.sqlite.org/lang_datefunc.html.
var parseTimeFormats = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	"2006-01-02",
}

// interruptOnDone sets up a goroutine to interrupt the provided db when the
// context is canceled, and returns a function the caller must defer so it
// doesn't interrupt after the caller finishes.
func interruptOnDone(
	ctx context.Context,
	c *conn,
	done *int32,
) func() {
	if done == nil {
		var d int32
		done = &d
	}
	// A nested call (SQL run from a Go function inside an outer statement on
	// this connection) must not clear the outer call's cancel.
	if c.cancelDepth == 0 {
		c.canceled.Store(0)
	}
	c.registerWaitConn()
	// SQLite clears an interrupt delivered before the statement's VM starts
	// (for instance while its arguments are being bound), so the progress
	// handler also checks canceled — see installProgress. A statement shorter
	// than one progress interval can still finish after such a lost interrupt.
	c.armCancelProgress()

	// A wait for a lock during the call — under busy_timeout, or for a
	// shared-cache lock — ends once ctx is done (see ctxwait.go and retry);
	// the outer call's context is restored afterwards.
	prevWaitCtx := c.waitCtx
	c.waitCtx = ctx
	c.ensureBusyHandler()

	// donemu prevents a TOCTOU logical race between checking the done flag and
	// calling interrupt in the select statement below.
	var donemu sync.Mutex
	var fired bool // set under donemu by the goroutine below

	donech := make(chan struct{})

	go func() {
		select {
		case <-ctx.Done():
			// don't call interrupt if we were already done: it indicates that this
			// call to exec is no longer running and we would be interrupting
			// nothing, or even possibly an unrelated later call to exec.
			donemu.Lock()
			if atomic.CompareAndSwapInt32(done, 0, 1) {
				c.canceled.Store(1)
				c.interrupt(c.db)
				fired = true
			}
			donemu.Unlock()
		case <-donech:
		}
	}()

	// the caller is expected to defer this function
	return func() {
		// set the done flag so that a context cancellation right after the caller
		// returns doesn't trigger a call to interrupt for some other statement.
		donemu.Lock()
		atomic.StoreInt32(done, 1)
		donemu.Unlock()
		close(donech)
		c.disarmCancelProgress()
		c.waitCtx = prevWaitCtx
		// SQLite clears an interrupt only once no statement is active, so with
		// another statement still open — a Rows being iterated — the one fired
		// for this call would stop every later statement, and that Rows too.
		// This call has ended and the goroutine can no longer fire (done is
		// set under donemu), so take back the interrupt it delivered. The
		// driver is the only caller of sqlite3_interrupt, so no other
		// interrupt is lost; an outer call still being canceled keeps its
		// canceled flag, which the progress handler honors.
		if fired && c.db != 0 {
			db := (*sqlite3.Tsqlite3)(unsafe.Pointer(c.db))
			atomic.StoreInt32(&db.Fu1.FisInterrupted, 0)
		}
		// done is set, so the goroutine above can no longer set canceled.
		c.settleCanceled(prevWaitCtx)
	}
}

func getVFSName(query string) (r string, err error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", err
	}

	for _, v := range q["vfs"] {
		if r != "" && r != v {
			return "", fmt.Errorf("conflicting vfs query parameters: %v", q["vfs"])
		}

		r = v
	}

	return r, nil
}

// parseQueryParams validates every connection parameter in query and returns
// a function that applies them to c once its database is open. newConn calls
// it before opening the file, so a rejected parameter leaves the file as it
// found it — not even created. A PRAGMA such as journal_mode=WAL persists in
// the database file the moment it runs, so applying as we go would let a DSN
// rejected for a later parameter still change the file. The returned apply
// runs the PRAGMAs and then the connection-field updates; only a PRAGMA SQLite
// itself rejects while running can still fail midway.
func parseQueryParams(c *conn, query string) (apply func() error, err error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return nil, err
	}

	a := append([]string(nil), q["_pragma"]...)
	for _, v := range a {
		if err := validatePragma(v); err != nil {
			return nil, err
		}
		if err := openSchemaOK(v); err != nil {
			return nil, err
		}
	}

	var setters []func()

	if v := q.Get("_time_format"); v != "" {
		f, ok := writeTimeFormats[v]
		if !ok {
			return nil, fmt.Errorf("unknown _time_format %q", v)
		}
		setters = append(setters, func() { c.writeTimeFormat = f })
	}
	if v := q.Get("_time_integer_format"); v != "" {
		switch v {
		case "unix":
		case "unix_milli":
		case "unix_micro":
		case "unix_nano":
		default:
			return nil, fmt.Errorf("unknown _time_integer_format %q", v)
		}
		setters = append(setters, func() { c.integerTimeFormat = v })
	}

	if v := q.Get("_timezone"); v != "" {
		loc, err := time.LoadLocation(v)
		if err != nil {
			return nil, fmt.Errorf("unknown _timezone %q: %w", v, err)
		}
		setters = append(setters, func() { c.loc = loc })
	}

	if v := q.Get("_txlock"); v != "" {
		lower := strings.ToLower(v)
		if lower != "deferred" && lower != "immediate" && lower != "exclusive" {
			return nil, fmt.Errorf("unknown _txlock %q", v)
		}
		setters = append(setters, func() { c.beginMode = v })
	}

	if v := q.Get("_inttotime"); v != "" {
		onoff, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("unknown _inttotime %q, must be 1, t, T, TRUE, true, True, 0, f, F, FALSE, false, False",
				v)
		}
		setters = append(setters, func() { c.intToTime = onoff })
	}

	if v := q.Get("_texttotime"); v != "" {
		onoff, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("unknown _texttotime %q, must be 1, t, T, TRUE, true, True, 0, f, F, FALSE, false, False",
				v)
		}
		setters = append(setters, func() { c.textToTime = onoff })
	}

	// _stmt_cache_size overrides the default cache capacity. 0 disables the
	// cache for this connection; negative values are rejected. The default
	// was already installed in newConn so we only have to swap if the user
	// opted in explicitly.
	if v := q.Get("_stmt_cache_size"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("_stmt_cache_size: %w", err)
		}
		if n < 0 {
			return nil, fmt.Errorf("_stmt_cache_size: must be >= 0, got %d", n)
		}
		setters = append(setters, func() {
			// drainAll before swap so the previously installed default
			// cache's retained entries (there shouldn't be any yet, but be
			// safe) are returned to the caller for finalization.
			if c.stmts != nil {
				for _, e := range c.stmts.drainAll() {
					_ = c.finalize(e.pstmt)
					c.free(e.psql)
				}
			}
			c.stmts = newStmtCache(n)
		})
	}

	// Run busy_timeout first (see
	// https://gitlab.com/cznic/sqlite/-/issues/198#note_2233423463), then
	// page_size and auto_vacuum, then the rest in lexicographic order, case
	// insensitive. Both only take hold before the database header is first
	// written, and other pragmas — application_id, encoding, journal_mode=WAL —
	// write it, so they must run ahead of those.
	sort.SliceStable(a, func(i, j int) bool {
		x, y := strings.TrimSpace(strings.ToLower(a[i])), strings.TrimSpace(strings.ToLower(a[j]))
		if rx, ry := pragmaRank(x), pragmaRank(y); rx != ry {
			return rx < ry
		}
		return x < y
	})
	return func() error {
		for _, v := range a {
			if _, err := c.exec(context.Background(), "pragma "+v, nil); err != nil {
				return err
			}
		}
		for _, set := range setters {
			set()
		}
		return nil
	}, nil
}

func unlockNotify(t *libc.TLS, ppArg uintptr, nArg int32) {
	for range int(nArg) {
		mu := *(*uintptr)(unsafe.Pointer(ppArg))
		(*mutex)(unsafe.Pointer(mu)).wake()
		ppArg += ptrSize
	}
}

// FunctionImpl describes an [application-defined SQL function]. If Scalar is
// set, it is treated as a scalar function; otherwise, it is treated as an
// aggregate function using MakeAggregate.
//
// [application-defined SQL function]: https://sqlite.org/appfunc.html
type FunctionImpl struct {
	// NArgs is the required number of arguments that the function accepts.
	// If NArgs is negative, then the function is variadic.
	NArgs int32

	// If Deterministic is true, the function must always give the same
	// output when the input parameters are the same. This enables functions
	// to be used in additional contexts like the WHERE clause of partial
	// indexes and enables additional optimizations.
	//
	// See https://sqlite.org/c3ref/c_deterministic.html#sqlitedeterministic
	// for more details.
	Deterministic bool

	// Innocuous marks the function as harmless — no side effects, no access to
	// the filesystem or environment, output depends only on its arguments. Such
	// functions remain usable from triggers, views, and partial indexes when
	// SetDBConfig(DBConfigDefensive, true) or trusted_schema=OFF is in effect,
	// where non-innocuous application functions are rejected.
	Innocuous bool

	// DirectOnly forbids the function from being invoked indirectly via
	// triggers, views, or schema-embedded SQL — only from top-level SQL the
	// application submits. The conservative default for functions with side
	// effects, blocking a malicious schema from invoking them. Mutually
	// exclusive in spirit with Innocuous.
	DirectOnly bool

	// Subtype declares that the function reads the subtype of one or more of its
	// arguments via FunctionContext.ValueSubtype. SQLite uses this to keep the
	// subtype information flowing through the expression.
	Subtype bool

	// Scalar is called when a scalar function is invoked in SQL. The
	// argument Values are not valid past the return of the function.
	Scalar func(ctx *FunctionContext, args []driver.Value) (driver.Value, error)

	// MakeAggregate is called at the beginning of each evaluation of an
	// aggregate function.
	MakeAggregate func(ctx FunctionContext) (AggregateFunction, error)

	// VolatileArgs is an opt-in performance flag: when true, TEXT and BLOB
	// arguments reach Scalar, Step and WindowInverse as zero-copy views into
	// SQLite's own memory (a string or []byte over SQLite's buffer) instead of
	// Go-allocated copies, saving one allocation per TEXT or BLOB argument per
	// call.
	//
	// It is unsafe unless the callbacks treat string and []byte arguments as
	// strictly transient: they must not be retained past the return of the
	// call, neither directly (stored in a struct field, map, channel or outer
	// variable) nor indirectly (passed to something that keeps them). SQLite
	// reuses the buffer for the next row, so a retained value silently takes
	// on the contents of a later row — deterministic corruption the race
	// detector cannot see. A callback that must keep a value copies it:
	//
	//	saved := append([]byte(nil), args[0].([]byte)...)
	//	savedStr := strings.Clone(args[1].(string))
	//
	// Nor may a callback re-enter SQLite on the same connection while a
	// volatile argument is in scope: a nested query can reuse the buffers, so
	// a value read before it may alias different bytes after it.
	//
	// It has no effect on INTEGER, FLOAT and NULL arguments, nor on [Pointer]
	// values. When in doubt leave it false: the argument slice is pooled
	// already, so the default costs one copy per TEXT or BLOB argument.
	VolatileArgs bool
}

// An AggregateFunction is an invocation of an aggregate or window function. See
// the documentation for [aggregate function callbacks] and [application-defined
// window functions] for an overview.
//
// [aggregate function callbacks]: https://www.sqlite.org/appfunc.html#the_aggregate_function_callbacks
// [application-defined window functions]: https://www.sqlite.org/windowfunctions.html#user_defined_aggregate_window_functions
type AggregateFunction interface {
	// Step is called for each row of an aggregate function's SQL
	// invocation. The argument Values are not valid past the return of the
	// function; with [FunctionImpl.VolatileArgs] set, retaining a string or
	// []byte argument corrupts it silently (see there).
	Step(ctx *FunctionContext, rowArgs []driver.Value) error

	// WindowInverse is called to remove the oldest presently aggregated
	// result of Step from the current window. The arguments are those
	// passed to Step for the row being removed. The argument Values are not
	// valid past the return of the function; the [FunctionImpl.VolatileArgs]
	// caveat applies as for Step.
	WindowInverse(ctx *FunctionContext, rowArgs []driver.Value) error

	// WindowValue is called to get the current value of an aggregate
	// function. This is used to return the final value of the function,
	// whether it is used as a window function or not.
	WindowValue(ctx *FunctionContext) (driver.Value, error)

	// Final is called after all of the aggregate function's input rows have
	// been stepped through. No other methods will be called on the
	// AggregateFunction after calling Final. WindowValue returns the value
	// from the function.
	Final(ctx *FunctionContext)
}

type collation struct {
	zName uintptr
	pApp  uintptr
	enc   int32
}

// RegisterCollationUtf8 makes a Go function available as a collation named zName.
// impl receives two UTF-8 strings: left and right.
// The result needs to be:
//
// - 0 if left == right
// - 1 if left < right
// - +1 if left > right
//
// impl must always return the same result given the same inputs.
// Additionally, it must have the following properties for all strings A, B and C:
// - if A==B, then B==A
// - if A==B and B==C, then A==C
// - if A<B, then B>A
// - if A<B and B<C, then A<C.
//
// A panic in impl is recovered, since a collation has no way to report an
// error: the two strings then compare equal, and the statement goes on. An
// index that uses the collation can then be left out of order, which
// PRAGMA integrity_check reports and REINDEX repairs. Write a collation that
// cannot panic.
//
// The new collation will be available to all new connections opened after
// executing RegisterCollationUtf8.
func RegisterCollationUtf8(
	zName string,
	impl func(left, right string) int,
) error {
	return registerCollation(zName, impl, sqlite3.SQLITE_UTF8)
}

// MustRegisterCollationUtf8 is like RegisterCollationUtf8 but panics on error.
func MustRegisterCollationUtf8(
	zName string,
	impl func(left, right string) int,
) {
	if err := RegisterCollationUtf8(zName, impl); err != nil {
		panic(err)
	}
}

func registerCollation(
	zName string,
	impl func(left, right string) int,
	enc int32,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.collations[zName]; ok {
		return fmt.Errorf("a collation %q is already registered", zName)
	}

	// dont free, collations registered on the driver live as long as the program
	name, err := libc.CString(zName)
	if err != nil {
		return err
	}

	xCollations.mu.Lock()
	id := xCollations.ids.next()
	xCollations.m[id] = impl
	xCollations.mu.Unlock()

	d.collations[zName] = &collation{
		zName: name,
		pApp:  id,
		enc:   enc,
	}

	return nil
}

type ExecQuerierContext interface {
	driver.ExecerContext
	driver.QueryerContext
}

type HookRegisterer interface {
	RegisterPreUpdateHook(PreUpdateHookFn)
	RegisterCommitHook(CommitHookFn)
	RegisterRollbackHook(RollbackHookFn)
}

// ConnectionHookFn function type for a connection hook on the Driver. Connection
// hooks are called after the connection has been set up.
type ConnectionHookFn func(
	conn ExecQuerierContext,
	dsn string,
) error

// FunctionContext represents the context user defined functions execute in.
// Fields and/or methods of this type may get addedd in the future.
//
// Beyond identifying the invocation it exposes the SQLite function-context
// substrate: result/argument subtypes ([FunctionContext.ResultSubtype] /
// [FunctionContext.ValueSubtype]) and per-argument auxiliary-data caching
// ([FunctionContext.SetAuxData] / [FunctionContext.GetAuxData]). See
// function_context.go.
type FunctionContext struct {
	tls  *libc.TLS
	ctx  uintptr
	argc int32   // number of arguments (0 for window Value/Final contexts)
	argv uintptr // C array of sqlite3_value* for ValueSubtype; 0 when argc==0

	// resultSubtype is applied by the trampoline after the result value is
	// set, so ResultSubtype may be called anywhere in the function body.
	resultSubtype    uint
	hasResultSubtype bool
}

const sqliteValPtrSize = unsafe.Sizeof(&sqlite3.Sqlite3_value{})

// RegisterFunction registers a function named zFuncName with nArg arguments.
// Passing -1 for nArg indicates the function is variadic. The FunctionImpl
// determines whether the function is deterministic or not, and whether it is a
// scalar function (when Scalar is defined) or an aggregate function (when
// Scalar is not defined and MakeAggregate is defined).
//
// The new function will be available to all new connections opened after
// executing RegisterFunction.
func RegisterFunction(
	zFuncName string,
	impl *FunctionImpl,
) error {
	return registerFunction(zFuncName, impl)
}

// MustRegisterFunction is like RegisterFunction but panics on error.
func MustRegisterFunction(
	zFuncName string,
	impl *FunctionImpl,
) {
	if err := RegisterFunction(zFuncName, impl); err != nil {
		panic(err)
	}
}

// RegisterScalarFunction registers a scalar function named zFuncName with nArg
// arguments. Passing -1 for nArg indicates the function is variadic.
//
// The new function will be available to all new connections opened after
// executing RegisterScalarFunction.
func RegisterScalarFunction(
	zFuncName string,
	nArg int32,
	xFunc func(ctx *FunctionContext, args []driver.Value) (driver.Value, error),
) (err error) {
	if dmesgs {
		defer func() {
			dmesg("zFuncName %q, nArg %v, xFunc %p: err %v", zFuncName, nArg, xFunc, err)
		}()
	}
	return registerFunction(zFuncName, &FunctionImpl{NArgs: nArg, Scalar: xFunc, Deterministic: false})
}

// MustRegisterScalarFunction is like RegisterScalarFunction but panics on
// error.
func MustRegisterScalarFunction(
	zFuncName string,
	nArg int32,
	xFunc func(ctx *FunctionContext, args []driver.Value) (driver.Value, error),
) {
	if dmesgs {
		dmesg("zFuncName %q, nArg %v, xFunc %p", zFuncName, nArg, xFunc)
	}
	if err := RegisterScalarFunction(zFuncName, nArg, xFunc); err != nil {
		panic(err)
	}
}

// MustRegisterDeterministicScalarFunction is like
// RegisterDeterministicScalarFunction but panics on error.
func MustRegisterDeterministicScalarFunction(
	zFuncName string,
	nArg int32,
	xFunc func(ctx *FunctionContext, args []driver.Value) (driver.Value, error),
) {
	if dmesgs {
		dmesg("zFuncName %q, nArg %v, xFunc %p", zFuncName, nArg, xFunc)
	}
	if err := RegisterDeterministicScalarFunction(zFuncName, nArg, xFunc); err != nil {
		panic(err)
	}
}

// RegisterDeterministicScalarFunction registers a deterministic scalar
// function named zFuncName with nArg arguments. Passing -1 for nArg indicates
// the function is variadic. A deterministic function means that the function
// always gives the same output when the input parameters are the same.
//
// The new function will be available to all new connections opened after
// executing RegisterDeterministicScalarFunction.
func RegisterDeterministicScalarFunction(
	zFuncName string,
	nArg int32,
	xFunc func(ctx *FunctionContext, args []driver.Value) (driver.Value, error),
) (err error) {
	if dmesgs {
		defer func() {
			dmesg("zFuncName %q, nArg %v, xFunc %p: err %v", zFuncName, nArg, xFunc, err)
		}()
	}
	return registerFunction(zFuncName, &FunctionImpl{NArgs: nArg, Scalar: xFunc, Deterministic: true})
}

func registerFunction(
	zFuncName string,
	impl *FunctionImpl,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.udfs[zFuncName]; ok {
		return fmt.Errorf("a function named %q is already registered", zFuncName)
	}

	// dont free, functions registered on the driver live as long as the program
	name, err := libc.CString(zFuncName)
	if err != nil {
		return err
	}

	var textrep int32 = sqlite3.SQLITE_UTF8

	if impl.Deterministic {
		textrep |= sqlite3.SQLITE_DETERMINISTIC
	}
	if impl.Innocuous {
		textrep |= sqlite3.SQLITE_INNOCUOUS
	}
	if impl.DirectOnly {
		textrep |= sqlite3.SQLITE_DIRECTONLY
	}
	if impl.Subtype {
		textrep |= sqlite3.SQLITE_SUBTYPE
	}

	udf := &userDefinedFunction{
		zFuncName: name,
		nArg:      impl.NArgs,
		eTextRep:  textrep,
	}

	if impl.Scalar != nil {
		xFuncs.mu.Lock()
		id := xFuncs.ids.next()
		xFuncs.m[id] = xFuncEntry{fn: impl.Scalar, volatile: impl.VolatileArgs}
		xFuncs.mu.Unlock()

		udf.scalar = true
		udf.pApp = id
	} else {
		xAggregateFactories.mu.Lock()
		id := xAggregateFactories.ids.next()
		xAggregateFactories.m[id] = xAggregateFactoryEntry{factory: impl.MakeAggregate, volatile: impl.VolatileArgs}
		xAggregateFactories.mu.Unlock()

		udf.pApp = id
	}

	d.udfs[zFuncName] = udf

	return nil
}

// RegisterConnectionHook registers a function to be called after each connection
// is opened. This is called after all the connection has been set up.
func RegisterConnectionHook(fn ConnectionHookFn) {
	d.RegisterConnectionHook(fn)
}

// origin formats a stack frame as file:line:func, used by the dmesg.go
// trace logger. dmesg.go is gated by the `sqlite.dmesg` build tag, so when
// that tag isn't set staticcheck sees origin as unused — the lint:ignore
// keeps it findable for debug builds.
//
//lint:ignore U1000 used by dmesg.go under -tags=sqlite.dmesg.
func origin(skip int) string {
	pc, fn, fl, _ := runtime.Caller(skip)
	f := runtime.FuncForPC(pc)
	var fns string
	if f != nil {
		fns = f.Name()
		if x := strings.LastIndex(fns, "."); x > 0 {
			fns = fns[x+1:]
		}
	}
	return fmt.Sprintf("%s:%d:%s", fn, fl, fns)
}

func errorResultFunction(tls *libc.TLS, ctx uintptr) func(error) {
	return func(res error) {
		errmsg, cerr := libc.CString(res.Error())
		if cerr != nil {
			panic(cerr)
		}
		defer libc.Xfree(tls, errmsg)
		sqlite3.Xsqlite3_result_error(tls, ctx, errmsg, -1)
		sqlite3.Xsqlite3_result_error_code(tls, ctx, sqlite3.SQLITE_ERROR)
	}
}

// udfArgsPool reuses []driver.Value slices passed to user-defined functions.
// The driver's contract (documented on FunctionImpl.Scalar and
// AggregateFunction.Step/WindowInverse) states that the args values are not
// valid past the return of the user function, which makes the slice itself
// safe to reuse. See https://gitlab.com/cznic/sqlite/-/issues/226.
var udfArgsPool = sync.Pool{
	New: func() any {
		s := make([]driver.Value, 0, 8)
		return &s
	},
}

// acquireUDFArgs returns a pooled *[]driver.Value with len == n. The caller
// must invoke releaseUDFArgs after the user function has returned.
func acquireUDFArgs(n int) *[]driver.Value {
	sp := udfArgsPool.Get().(*[]driver.Value)
	if cap(*sp) < n {
		*sp = make([]driver.Value, n)
	} else {
		*sp = (*sp)[:n]
	}
	return sp
}

// releaseUDFArgs returns the slice to the pool after clearing each entry so
// any heap references held in the previous invocation can be reclaimed.
func releaseUDFArgs(sp *[]driver.Value) {
	s := *sp
	for i := range s {
		s[i] = nil
	}
	*sp = s[:0]
	udfArgsPool.Put(sp)
}

// functionArgs prepares a []driver.Value for one user-function invocation.
// The returned slice is owned by the driver and must be released via
// releaseUDFArgs once the user function returns.
//
// With volatile set, TEXT and BLOB arguments are zero-copy views into
// SQLite's memory, valid only until the callback returns (see
// [FunctionImpl.VolatileArgs]); otherwise they are Go-owned copies.
func functionArgs(tls *libc.TLS, argc int32, argv uintptr, volatile bool) *[]driver.Value {
	sp := acquireUDFArgs(int(argc))
	args := *sp
	for i := range int(argc) {
		valPtr := *(*uintptr)(unsafe.Pointer(argv + uintptr(i)*sqliteValPtrSize))

		switch valType := sqlite3.Xsqlite3_value_type(tls, valPtr); valType {
		case sqlite3.SQLITE_TEXT:
			// Call the text accessor before value_bytes (the documented-safe
			// order), then copy the explicit byte length so embedded NUL bytes
			// survive — libc.GoString would truncate "foo\x00bar" to "foo".
			textPtr := sqlite3.Xsqlite3_value_text(tls, valPtr)
			n := sqlite3.Xsqlite3_value_bytes(tls, valPtr)
			switch {
			case textPtr == 0 || n == 0:
				args[i] = ""
			case volatile:
				args[i] = unsafe.String((*byte)(unsafe.Pointer(textPtr)), int(n))
			default:
				buf := make([]byte, n)
				copy(buf, (*libc.RawMem)(unsafe.Pointer(textPtr))[:n:n])
				args[i] = string(buf)
			}
		case sqlite3.SQLITE_INTEGER:
			args[i] = sqlite3.Xsqlite3_value_int64(tls, valPtr)
		case sqlite3.SQLITE_FLOAT:
			args[i] = sqlite3.Xsqlite3_value_double(tls, valPtr)
		case sqlite3.SQLITE_NULL:
			args[i] = nil
			// SQLite reports SQLITE_NULL for values bound via
			// sqlite3_bind_pointer. If the value carries OUR type
			// tag, substitute the wrapped Go value so UDF / vtab
			// callbacks see the original payload instead of a nil.
			if v, ok := tryUnwrapPointer(tls, valPtr); ok {
				args[i] = v
			}
		case sqlite3.SQLITE_BLOB:
			// Content accessor before value_bytes (documented-safe order).
			blobPtr := sqlite3.Xsqlite3_value_blob(tls, valPtr)
			size := sqlite3.Xsqlite3_value_bytes(tls, valPtr)
			switch {
			case blobPtr == 0 || size == 0:
				// Empty, never nil: nil would read like NULL.
				args[i] = []byte{}
			case volatile:
				args[i] = unsafe.Slice((*byte)(unsafe.Pointer(blobPtr)), int(size))
			default:
				v := make([]byte, size)
				copy(v, (*libc.RawMem)(unsafe.Pointer(blobPtr))[:size:size])
				args[i] = v
			}
		default:
			// SQLite's value-type enum is documented to be TEXT/INTEGER/
			// FLOAT/NULL/BLOB. A future addition would be an ABI change;
			// surface as NULL rather than panicking inside a C callback,
			// which would tear down the whole process.
			args[i] = nil
		}
	}

	return sp
}

func functionReturnValue(tls *libc.TLS, ctx uintptr, res driver.Value) error {
	switch resTyped := res.(type) {
	case nil:
		sqlite3.Xsqlite3_result_null(tls, ctx)
	case int64:
		sqlite3.Xsqlite3_result_int64(tls, ctx, resTyped)
	case float64:
		sqlite3.Xsqlite3_result_double(tls, ctx, resTyped)
	case bool:
		sqlite3.Xsqlite3_result_int(tls, ctx, libc.Bool32(resTyped))
	case time.Time:
		// Stored as conn.bind stores a bound time.Time, so a function's
		// result reads back as a bound value does: an integer under the
		// connection's _time_integer_format, otherwise text in its
		// _time_format.
		c := connForDB(sqlite3.Xsqlite3_context_db_handle(tls, ctx))
		if c == nil {
			c = &conn{} // the default format
		}
		switch c.integerTimeFormat {
		case "unix":
			sqlite3.Xsqlite3_result_int64(tls, ctx, resTyped.Unix())
		case "unix_milli":
			sqlite3.Xsqlite3_result_int64(tls, ctx, resTyped.UnixMilli())
		case "unix_micro":
			sqlite3.Xsqlite3_result_int64(tls, ctx, resTyped.UnixMicro())
		case "unix_nano":
			sqlite3.Xsqlite3_result_int64(tls, ctx, resTyped.UnixNano())
		default:
			return functionReturnValue(tls, ctx, c.formatTime(resTyped))
		}
	case string:
		// A result longer than int32 max wraps negative when cast for
		// sqlite3_result_text; report it as too-big rather than corrupt.
		if len(resTyped) > math.MaxInt32 {
			sqlite3.Xsqlite3_result_error_toobig(tls, ctx)
			return nil
		}
		size := int32(len(resTyped))
		cstr, err := libc.CString(resTyped)
		if err != nil {
			panic(err)
		}
		defer libc.Xfree(tls, cstr)
		sqlite3.Xsqlite3_result_text(tls, ctx, cstr, size, sqlite3.SQLITE_TRANSIENT)
	case []byte:
		if len(resTyped) > math.MaxInt32 {
			sqlite3.Xsqlite3_result_error_toobig(tls, ctx)
			return nil
		}
		size := int32(len(resTyped))
		if size == 0 {
			sqlite3.Xsqlite3_result_zeroblob(tls, ctx, 0)
			return nil
		}
		p := libc.Xmalloc(tls, types.Size_t(size))
		if p == 0 {
			panic(fmt.Sprintf("unable to allocate space for blob: %d", size))
		}
		defer libc.Xfree(tls, p)
		copy((*libc.RawMem)(unsafe.Pointer(p))[:size:size], resTyped)

		sqlite3.Xsqlite3_result_blob(tls, ctx, p, size, sqlite3.SQLITE_TRANSIENT)
	default:
		return fmt.Errorf("function did not return a valid driver.Value: %T", resTyped)
	}

	return nil
}

// The below is all taken from zombiezen.com/go/sqlite. Aggregate functions need
// to maintain state (for instance, the count of values seen so far). We give
// each aggregate function an ID, generated by idGen, and put that in the pApp
// argument to sqlite3_create_function. We track this on the Go side in
// xAggregateFactories.
//
// When (if) the function is called is called by a query, we call the
// MakeAggregate factory function to set it up, and track that in
// xAggregateContext, retrieving it via sqlite3_aggregate_context.
//
// We also need to ensure that, for both aggregate and scalar functions, the
// function pointer we pass to SQLite meets certain rules on the Go side, so
// that the pointer remains valid.
var (
	xFuncs = struct {
		mu  sync.RWMutex
		m   map[uintptr]xFuncEntry
		ids idGen
	}{
		m: make(map[uintptr]xFuncEntry),
	}

	xAggregateFactories = struct {
		mu  sync.RWMutex
		m   map[uintptr]xAggregateFactoryEntry
		ids idGen
	}{
		m: make(map[uintptr]xAggregateFactoryEntry),
	}

	xAggregateContext = struct {
		mu  sync.RWMutex
		m   map[uintptr]xAggregateContextEntry
		ids idGen
	}{
		m: make(map[uintptr]xAggregateContextEntry),
	}

	xCollations = struct {
		mu  sync.RWMutex
		m   map[uintptr]func(string, string) int
		ids idGen
	}{
		m: make(map[uintptr]func(string, string) int),
	}
)

// xFuncEntry is a registered scalar function with its
// [FunctionImpl.VolatileArgs] flag, read on every call.
type xFuncEntry struct {
	fn       func(*FunctionContext, []driver.Value) (driver.Value, error)
	volatile bool
}

// xAggregateFactoryEntry is a registered aggregate factory with its
// [FunctionImpl.VolatileArgs] flag, which every evaluation inherits.
type xAggregateFactoryEntry struct {
	factory  func(FunctionContext) (AggregateFunction, error)
	volatile bool
}

// xAggregateContextEntry is one in-flight aggregate evaluation with the
// VolatileArgs flag of the factory that made it.
type xAggregateContextEntry struct {
	fn       AggregateFunction
	volatile bool
}

type idGen struct {
	bitset []uint64
}

func (gen *idGen) next() uintptr {
	for i := range len(gen.bitset) {
		b := gen.bitset[i]
		if b != 1<<64-1 {
			base := uintptr(1) + uintptr(i)*64
			n := uintptr(bits.TrailingZeros64(^b))
			gen.bitset[i] |= 1 << n
			return base + n
		}
	}
	// No free bit in any existing word — append a fresh word with bit 0
	// set and return the corresponding ID. base for the new word is
	// 1 + 64 * len_before_append.
	base := uintptr(1) + uintptr(len(gen.bitset))*64
	gen.bitset = append(gen.bitset, 1)
	return base
}

func (gen *idGen) reclaim(id uintptr) {
	if id == 0 {
		// IDs are 1-based; reclaiming 0 would underflow `id - 1` and
		// index into the bitset with a wrap-around value. Defensive
		// no-op so a future regression can't corrupt the live free-bit
		// map without anyone noticing.
		return
	}
	bit := id - 1
	word := bit / 64
	if int(word) >= len(gen.bitset) {
		// An id minted by a different idGen instance (cleanup-path bug)
		// would index past our bitset and crash the process. Same
		// "defensive no-op" rationale as the `id == 0` guard above.
		return
	}
	gen.bitset[word] &^= 1 << (bit % 64)
}

func makeAggregate(tls *libc.TLS, ctx uintptr) (AggregateFunction, bool, uintptr) {
	goCtx := FunctionContext{tls: tls, ctx: ctx}
	aggCtx := (*uintptr)(unsafe.Pointer(sqlite3.Xsqlite3_aggregate_context(tls, ctx, int32(ptrSize))))
	setErrorResult := errorResultFunction(tls, ctx)
	if aggCtx == nil {
		setErrorResult(errors.New("insufficient memory for aggregate"))
		return nil, false, 0
	}
	if *aggCtx != 0 {
		// Already created.
		xAggregateContext.mu.RLock()
		e := xAggregateContext.m[*aggCtx]
		xAggregateContext.mu.RUnlock()
		return e.fn, e.volatile, *aggCtx
	}

	factoryID := sqlite3.Xsqlite3_user_data(tls, ctx)
	xAggregateFactories.mu.RLock()
	fe := xAggregateFactories.m[factoryID]
	xAggregateFactories.mu.RUnlock()

	f, err := fe.factory(goCtx)
	if err != nil {
		setErrorResult(err)
		return nil, false, 0
	}
	if f == nil {
		setErrorResult(errors.New("MakeAggregate function returned nil"))
		return nil, false, 0
	}

	xAggregateContext.mu.Lock()
	*aggCtx = xAggregateContext.ids.next()
	xAggregateContext.m[*aggCtx] = xAggregateContextEntry{fn: f, volatile: fe.volatile}
	xAggregateContext.mu.Unlock()
	return f, fe.volatile, *aggCtx
}

// cFuncPointer is a local alias for internal/cabi.FuncPointer kept so
// existing call sites in this package don't have to change. Both root
// and vfs/crypto share the implementation through that internal
// package; touching either should touch the other.
func cFuncPointer[T any](f T) uintptr { return cabi.FuncPointer(f) }

func funcTrampoline(tls *libc.TLS, ctx uintptr, argc int32, argv uintptr) {
	defer recoverResultPanic(tls, ctx, "function", nil)
	id := sqlite3.Xsqlite3_user_data(tls, ctx)
	xFuncs.mu.RLock()
	entry := xFuncs.m[id]
	xFuncs.mu.RUnlock()
	xFunc := entry.fn

	setErrorResult := errorResultFunction(tls, ctx)
	if xFunc == nil {
		// The registration was released — e.g. a vtab-overloaded function
		// (VTabFunctionFinder) whose table has been disconnected. SQLite's
		// schema-expiry contract should keep this from being reached; guard
		// against a nil call rather than panic.
		setErrorResult(errors.New("sqlite: function is no longer registered"))
		return
	}
	sp := functionArgs(tls, argc, argv, entry.volatile)
	defer releaseUDFArgs(sp)
	fc := &FunctionContext{tls: tls, ctx: ctx, argc: argc, argv: argv}
	res, err := xFunc(fc, *sp)

	if err != nil {
		setErrorResult(err)
		return
	}

	err = functionReturnValue(tls, ctx, res)
	if err != nil {
		setErrorResult(err)
		return
	}
	fc.applyResultSubtype()
}

// sqlite3AllocCString allocates a NUL-terminated copy of s using SQLite's
// memory allocator (sqlite3_malloc). The caller must arrange for SQLite to
// free the returned pointer via sqlite3_free.
func sqlite3AllocCString(tls *libc.TLS, s string) uintptr {
	n := len(s) + 1
	p := sqlite3.Xsqlite3_malloc(tls, int32(n))
	if p == 0 {
		return 0
	}
	mem := (*libc.RawMem)(unsafe.Pointer(p))[:n:n]
	copy(mem, []byte(s))
	mem[n-1] = 0
	return p
}

func stepTrampoline(tls *libc.TLS, ctx uintptr, argc int32, argv uintptr) {
	defer recoverResultPanic(tls, ctx, "aggregate step", nil)
	impl, volatile, _ := makeAggregate(tls, ctx)
	if impl == nil {
		return
	}

	setErrorResult := errorResultFunction(tls, ctx)
	sp := functionArgs(tls, argc, argv, volatile)
	defer releaseUDFArgs(sp)
	err := impl.Step(&FunctionContext{tls: tls, ctx: ctx, argc: argc, argv: argv}, *sp)
	if err != nil {
		setErrorResult(err)
	}
}

func inverseTrampoline(tls *libc.TLS, ctx uintptr, argc int32, argv uintptr) {
	defer recoverResultPanic(tls, ctx, "window inverse", nil)
	impl, volatile, _ := makeAggregate(tls, ctx)
	if impl == nil {
		return
	}

	setErrorResult := errorResultFunction(tls, ctx)
	sp := functionArgs(tls, argc, argv, volatile)
	defer releaseUDFArgs(sp)
	err := impl.WindowInverse(&FunctionContext{tls: tls, ctx: ctx, argc: argc, argv: argv}, *sp)
	if err != nil {
		setErrorResult(err)
	}
}

func valueTrampoline(tls *libc.TLS, ctx uintptr) {
	defer recoverResultPanic(tls, ctx, "window value", nil)
	impl, _, _ := makeAggregate(tls, ctx)
	if impl == nil {
		return
	}

	setErrorResult := errorResultFunction(tls, ctx)
	fc := &FunctionContext{tls: tls, ctx: ctx}
	res, err := impl.WindowValue(fc)
	if err != nil {
		setErrorResult(err)
	} else if err = functionReturnValue(tls, ctx, res); err != nil {
		setErrorResult(err)
	} else {
		fc.applyResultSubtype()
	}
}

func finalTrampoline(tls *libc.TLS, ctx uintptr) {
	defer recoverResultPanic(tls, ctx, "aggregate final", nil)
	impl, _, id := makeAggregate(tls, ctx)
	if impl == nil {
		return
	}
	// Release the aggregate's state even when WindowValue or Final panics.
	// Deferred calls run last-in first-out: this runs, then the recover.
	defer func() {
		xAggregateContext.mu.Lock()
		defer xAggregateContext.mu.Unlock()
		delete(xAggregateContext.m, id)
		xAggregateContext.ids.reclaim(id)
	}()

	setErrorResult := errorResultFunction(tls, ctx)
	fc := &FunctionContext{tls: tls, ctx: ctx}
	res, err := impl.WindowValue(fc)
	if err != nil {
		setErrorResult(err)
	} else if err = functionReturnValue(tls, ctx, res); err != nil {
		setErrorResult(err)
	} else {
		fc.applyResultSubtype()
	}
	impl.Final(&FunctionContext{tls: tls, ctx: ctx})
}

func collationTrampoline(tls *libc.TLS, pApp uintptr, nLeft int32, zLeft uintptr, nRight int32, zRight uintptr) (cmp int32) {
	// A collation has no error channel. A panic in it must not unwind into
	// SQLite, so it is recovered and the two strings compare equal. The
	// statement goes on: SQLite gives a collation no way to fail it, and
	// checks an interrupt only between loop steps, after a one-row write
	// has placed its index entry. See RegisterCollationUtf8.
	defer func() {
		if recover() != nil {
			cmp = 0
		}
	}()
	xCollations.mu.RLock()
	xCollation := xCollations.m[pApp]
	xCollations.mu.RUnlock()
	if xCollation == nil {
		// pApp was reclaimed (registration failure, race during teardown)
		// — degrade to byte-wise comparison rather than nil-deref. Caller
		// will see deterministic but no-op ordering.
		return 0
	}

	left := string(libc.GoBytes(zLeft, int(nLeft)))
	right := string(libc.GoBytes(zRight, int(nRight)))

	// res is of type int, which can be 64-bit wide
	// Since we just need to know if the value is positive, negative, or zero, we can ensure it's -1, 0, +1
	res := xCollation(left, right)
	switch {
	case res < 0:
		return -1
	case res == 0:
		return 0
	case res > 0:
		return 1
	default:
		// Should never hit here, make the compiler happy
		return 0
	}
}

// Limit calls sqlite3_limit, see the docs at
// https://www.sqlite.org/c3ref/limit.html for details.
//
// To get a sql.Conn from a *sql.DB, use (*sql.DB).Conn().  Limits are bound to
// the particular instance of 'c', so getting a new connection only to pass it
// to Limit is possibly not useful above querying what are the various
// configured default values.
func Limit(c *sql.Conn, id int, newVal int) (r int, err error) {
	err = c.Raw(func(driverConn any) error {
		dc, ok := AsConn(driverConn) // sees through Unwrap()-ing wrappers
		if !ok {
			return fmt.Errorf("unexpected driverConn type: %T", driverConn)
		}
		r = dc.limit(id, newVal)
		return nil
	})
	return r, err
}

// ColumnInfo describes one output column of a prepared SQL statement.
//
// See https://www.sqlite.org/c3ref/column_database_name.html for more details.
type ColumnInfo struct {
	// Name is the column's name, from sqlite3_column_name.
	Name string
	// DeclType is the declared column type, from sqlite3_column_decltype.
	DeclType string
	// DatabaseName is the name of the source database, from sqlite3_column_database_name.
	// Empty if the column does not resolve to an unambiguous reference to a single database column,
	// such as expressions, function calls, or constants.
	DatabaseName string
	// TableName is the name of the source table, from sqlite3_column_table_name.
	// Empty if the column does not resolve to an unambiguous reference to a single database column,
	// such as expressions, function calls, or constants.
	TableName string
	// OriginName is the name of the source column name, from sqlite3_column_origin_name.
	// Empty if the column does not resolve to an unambiguous reference to a single database column,
	// such as expressions, function calls, or constants.
	OriginName string
}

// pragmaRank orders a lower-cased _pragma value for parseQueryParams:
// busy_timeout, then page_size, then auto_vacuum, then everything else.
func pragmaRank(v string) int {
	name, _, ok := splitPragma(v)
	if !ok {
		return 3
	}
	switch pragmaKey(name) {
	case "busy_timeout":
		return 0
	case "page_size":
		return 1
	case "auto_vacuum":
		return 2
	}
	return 3
}
