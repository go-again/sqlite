package sqlite

import (
	"database/sql/driver"
	"errors"
	"fmt"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
	"modernc.org/sqlite/vtab"
)

// Value is the value type ferried between SQLite and Go-implemented
// virtual table cursors (and the [Conn.RegisterFunc] surface). It aliases
// [database/sql/driver.Value] so consumers don't need a separate import.
type Value = driver.Value

// VTab is the interface a Go virtual table must implement. The minimum set
// is BestIndex + Open + Disconnect + Destroy; modules that also need writes
// implement [VTabUpdater], xRename implements [VTabRenamer], and per-table
// transaction state implements [VTabTransactional].
//
// Implementations declare their schema by calling [Conn.DeclareVTab] from
// inside the [VTabCtor].
type VTab = vtab.Table

// VTabCursor walks the rows a Filter call selected. EOF reports whether the
// cursor is past the last row (note: lowercase Eof per modernc upstream).
//
// An error from Filter, Next, Column or Rowid fails the statement with the
// error's message. A panic in a cursor or table method fails the statement
// too, with an error naming the method, rather than crashing the process. Eof
// has no error result: when it panics, the cursor reports a row and the next
// Column, Rowid or Next call fails the statement with the panic. A query that
// makes none of those calls for that row (SELECT 1 ... LIMIT 1, EXISTS) sees
// one extra row and no error.
type VTabCursor = vtab.Cursor

// VTabUpdater is the optional interface a [VTab] implementation can satisfy
// to support INSERT / UPDATE / DELETE through xUpdate. Modules that do not
// implement it are read-only; SQLite returns SQLITE_READONLY on writes.
type VTabUpdater = vtab.Updater

// VTabRenamer is optional; modules that implement it handle xRename.
type VTabRenamer = vtab.Renamer

// VTabTransactional is optional; modules with per-table transaction state
// implement it to receive Begin / Sync / Commit / Rollback callbacks.
type VTabTransactional = vtab.Transactional

// VTabVolatileArgs is the optional interface a [VTab] (or the module behind
// it) implements to opt into zero-copy TEXT and BLOB arguments for
// [VTabCursor].Filter and [VTabUpdater].Insert / Update: when VolatileArgs
// returns true, string and []byte values in those calls are views into
// SQLite's memory instead of Go-allocated copies, saving one allocation per
// TEXT or BLOB argument per call. It is read once, when the table is created
// or connected.
//
// The contract is [FunctionImpl.VolatileArgs]'s: the values are valid only for
// the duration of the call — a Filter that keeps a constraint value for its
// cursor's later Next/Column calls, or an Insert that stores a column value,
// must copy it (strings.Clone, append([]byte(nil), b...)) — and the call must
// not re-enter SQLite on the same connection while one is in scope.
type VTabVolatileArgs = vtab.VolatileArgsOpter

// VTabFunctionFinder is the optional interface a [VTab] implements to override a
// SQL function applied to the table's columns — SQLite's xFindFunction hook, and
// the mechanism behind operators like MATCH. During prepare, for a function
// named name with nArg arguments used against the table, SQLite calls
// FindFunction; return the Go implementation to run (same shape as a scalar UDF)
// plus op:
//
//   - op <= 0 overrides the function's ordinary call — `f(col)` runs fn.
//   - op >= SQLITE_INDEX_CONSTRAINT_FUNCTION (150) additionally makes
//     `column op arg` an indexable constraint the module can consume in
//     BestIndex — how a MATCH-style operator becomes a query constraint.
//
// Return ok=false to decline (SQLite falls back to any built-in function).
// Declare the name first with [Conn.OverloadFunction] so it is accepted at
// prepare time before the table is consulted.
type VTabFunctionFinder interface {
	FindFunction(nArg int, name string) (fn func(*FunctionContext, []Value) (Value, error), op int, ok bool)
}

// IndexInfo, Constraint, OrderBy, ConstraintOp are re-exported so a [VTab]
// implementation of BestIndex doesn't need a second import.
type (
	IndexInfo    = vtab.IndexInfo
	Constraint   = vtab.Constraint
	OrderBy      = vtab.OrderBy
	ConstraintOp = vtab.ConstraintOp
)

// ErrVTabConstraint is what a [VTab]'s BestIndex returns, possibly wrapped,
// to say that the plan SQLite proposes is unusable, typically because a
// constraint the table needs is in the list but marked not usable. The driver
// reports it as SQLITE_CONSTRAINT, and the planner drops that plan and tries
// another instead of failing the query.
//
// SQLite proposes such plans as a matter of course. In a join like
//
//	SELECT … FROM org o JOIN tree t ON t.root = o.id
//
// the planner also asks for a plan with t as the outer loop, where t.root = ?
// cannot be fed yet, so a table-valued function that requires root must
// return ErrVTabConstraint there rather than an error, or the whole statement
// fails to prepare. When no usable plan is left, the statement fails with
// "no query solution". Return an ordinary error for a query no plan could
// serve, such as one with no constraint on the required column at all.
//
// See https://sqlite.org/vtab.html#return_value.
var ErrVTabConstraint = errors.New("sqlite: virtual table plan is unusable")

// Constraint operator re-exports for BestIndex.
const (
	OpUnknown   = vtab.OpUnknown
	OpEQ        = vtab.OpEQ
	OpGT        = vtab.OpGT
	OpLE        = vtab.OpLE
	OpLT        = vtab.OpLT
	OpGE        = vtab.OpGE
	OpMATCH     = vtab.OpMATCH
	OpNE        = vtab.OpNE
	OpIS        = vtab.OpIS
	OpISNOT     = vtab.OpISNOT
	OpISNULL    = vtab.OpISNULL
	OpISNOTNULL = vtab.OpISNOTNULL
	OpLIKE      = vtab.OpLIKE
	OpGLOB      = vtab.OpGLOB
	OpREGEXP    = vtab.OpREGEXP
	OpFUNCTION  = vtab.OpFUNCTION
	OpLIMIT     = vtab.OpLIMIT
	OpOFFSET    = vtab.OpOFFSET
)

// VTabCtor builds a [VTab] from CREATE VIRTUAL TABLE arguments. The first
// three positional values are SQLite's module name, database name (typically
// "main"), and table name; args are the user's USING name(args...) arguments.
//
// The constructor MUST call [Conn.DeclareVTab] with the CREATE TABLE statement
// that describes the table's columns before returning, or SQLite will reject
// the CREATE.
type VTabCtor func(c *Conn, module, db, table string, args []string) (VTab, error)

// CreateModule registers a Go-implemented virtual table module on this
// connection under name. ctor builds a [VTab] on each CREATE VIRTUAL TABLE
// (xCreate) and on subsequent opens of an existing virtual table (xConnect);
// callers that need to distinguish the two cases can switch on the table
// argument or stash state in package-level maps.
//
// Registration is per-connection: another connection that registers the same
// name keeps its own ctor, and the registration (with what ctor captures) is
// released when the connection closes or registers the name again. For
// pool-wide application, install via a [Driver.ConnectHook] — the
// `ext/<name>/auto/` blank-import sub-packages do exactly that.
//
// Optional interfaces ([VTabUpdater], [VTabRenamer], [VTabTransactional]) are
// recognized automatically when the returned [VTab] implements them.
func (c *Conn) CreateModule(name string, ctor VTabCtor) error {
	if c.closed() {
		return errConnClosed
	}
	if ctor == nil {
		return fmt.Errorf("sqlite: CreateModule %q: ctor is nil", name)
	}
	if name == "" {
		return fmt.Errorf("sqlite: CreateModule: name is empty")
	}
	return c.registerSingleModule(name, &vtabCtorModule{conn: c, createCtor: ctor, connectCtor: ctor})
}

// CreateEponymousModule registers a Go-implemented eponymous-only virtual
// table module: SQLite forbids CREATE VIRTUAL TABLE for the name, and
// instead instantiates the table via xConnect when the module name appears
// in a SELECT (e.g. `SELECT … FROM array(?)`). See
// https://sqlite.org/vtab.html#eponymous_virtual_tables for the contract.
//
// Use this for table-valued functions whose schema is fully determined by
// the constructor — there's nothing per-instance to persist via CREATE
// VIRTUAL TABLE. ext/array is the canonical example.
//
// Registration is per-connection; for pool-wide application use a
// [Driver.ConnectHook].
func (c *Conn) CreateEponymousModule(name string, ctor VTabCtor) error {
	if c.closed() {
		return errConnClosed
	}
	if ctor == nil {
		return fmt.Errorf("sqlite: CreateEponymousModule %q: ctor is nil", name)
	}
	if name == "" {
		return fmt.Errorf("sqlite: CreateEponymousModule: name is empty")
	}
	return c.registerSingleEponymousModule(name, &vtabCtorModule{conn: c, createCtor: ctor, connectCtor: ctor})
}

// DeclareVTab calls sqlite3_declare_vtab to describe a virtual table's
// columns to SQLite. Only callable from inside a [VTabCtor]; calling it
// elsewhere returns SQLITE_MISUSE wrapped in a Go error.
func (c *Conn) DeclareVTab(schema string) error {
	if c.closed() {
		return errConnClosed
	}
	zSchema, err := libc.CString(schema)
	if err != nil {
		return err
	}
	defer libc.Xfree(c.tls, zSchema)
	if rc := sqlite3.Xsqlite3_declare_vtab(c.tls, c.db, zSchema); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("sqlite: declare_vtab: %w", c.errstr(rc))
	}
	return nil
}

// OverloadFunction declares a stub SQL function named name taking nArg arguments,
// so that a virtual table can give it a table-specific meaning through the
// module's xFindFunction hook — the mechanism behind operators like MATCH. Without
// the overload SQLite would reject an unknown function name at prepare time,
// before any vtab is consulted. It never changes the behavior of a function that
// already exists. Equivalent to sqlite3_overload_function.
func (c *Conn) OverloadFunction(name string, nArg int) error {
	if c.closed() {
		return errConnClosed
	}
	zName, err := libc.CString(name)
	if err != nil {
		return err
	}
	defer libc.Xfree(c.tls, zName)
	if rc := sqlite3.Xsqlite3_overload_function(c.tls, c.db, zName, int32(nArg)); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("sqlite: overload_function %q: %w", name, c.errstr(rc))
	}
	return nil
}

// vtabCtorModule adapts one [VTabCtor] (used for both xCreate and
// xConnect) or a pair of ctors (when distinct create/connect logic is
// required) into the lower-level [vtab.Module] interface that the
// existing trampolines (vtab.go) expect.
type vtabCtorModule struct {
	conn        *Conn
	createCtor  VTabCtor // called by xCreate (fresh CREATE VIRTUAL TABLE)
	connectCtor VTabCtor // called by xConnect (reopen of an existing vtab)
}

// Create / Connect satisfy vtab.Module. They exist so a *vtabCtorModule is a
// valid module, but the vtab trampolines never route through them: they
// resolve the executing connection from the db handle and call
// [vtabCtorModule.invoke] directly (see vtab.go). These fallbacks use m.conn
// only if some future generic path invokes the interface.
func (m *vtabCtorModule) Create(_ vtab.Context, args []string) (vtab.Table, error) {
	return m.invoke(m.conn, m.createCtor, args)
}

func (m *vtabCtorModule) Connect(_ vtab.Context, args []string) (vtab.Table, error) {
	return m.invoke(m.conn, m.connectCtor, args)
}

// invoke runs a [VTabCtor] against the connection c that is executing the
// current xCreate/xConnect — the ctor calls c.DeclareVTab, which must target
// the same db handle SQLite is inside, or sqlite3_declare_vtab returns
// SQLITE_MISUSE.
func (m *vtabCtorModule) invoke(c *Conn, ctor VTabCtor, args []string) (vtab.Table, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("sqlite: vtab ctor called with fewer than 3 args (got %d)", len(args))
	}
	return ctor(c, args[0], args[1], args[2], args[3:])
}

// CreateModuleSplit registers a Go-implemented virtual table module on
// this connection under name, using separate create and connect ctors
// so the module can distinguish "first-time CREATE VIRTUAL TABLE" from
// "subsequent reopen of an existing vtab via the schema cache".
//
// Use this when the module persists state across sessions (e.g. a
// shadow storage table) and needs different logic for the first
// CREATE vs every later open. See [ext/bloom] and [ext/spellfix1] for
// canonical examples — both maintain a `<vtab>_storage` shadow table
// that is created on xCreate and merely opened on xConnect.
//
// Modules whose create and connect logic are identical should use the
// simpler [Conn.CreateModule] instead. Eponymous tables (table-valued
// functions) only ever go through xConnect; use
// [Conn.CreateEponymousModule] for those.
func (c *Conn) CreateModuleSplit(name string, create, connect VTabCtor) error {
	if c.closed() {
		return errConnClosed
	}
	if create == nil {
		return fmt.Errorf("sqlite: CreateModuleSplit %q: create ctor is nil", name)
	}
	if connect == nil {
		return fmt.Errorf("sqlite: CreateModuleSplit %q: connect ctor is nil", name)
	}
	if name == "" {
		return fmt.Errorf("sqlite: CreateModuleSplit: name is empty")
	}
	return c.registerSingleModule(name, &vtabCtorModule{conn: c, createCtor: create, connectCtor: connect})
}
