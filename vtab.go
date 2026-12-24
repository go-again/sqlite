// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

package sqlite // import "gosqlite.org"

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"unsafe"

	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"
	"modernc.org/sqlite/vtab"
)

func init() {
	vtab.SetRegisterFunc(registerModule)
}

var (
	// vtabModules maps the id minted for one module registration (one
	// CreateModule-family call on one connection) to its Go module. The id is
	// the pAux handed to sqlite3_create_module_v2 together with
	// vtabModuleDestroy as the xDestroy, so SQLite drops the entry itself once
	// it lets go of that registration: when the connection closes, or when the
	// name is registered again on it and no table still uses the old one.
	// A registration is per-connection: two connections that register the
	// same name each keep their own constructor.
	vtabModules = newCallbackTable[*goModule]()

	// nativeModules holds sqlite3_module instances for registered modules,
	// allocated via libc so that transpiled C code can access them without
	// tripping Go's checkptr instrumentation.
	nativeModules = struct {
		mu sync.RWMutex
		m  map[string]uintptr
	}{
		m: make(map[string]uintptr),
	}

	// vtabTables maps sqlite3_vtab* (pVtab) to the corresponding Go Table.
	vtabTables = struct {
		mu sync.RWMutex
		m  map[uintptr]*goTable
	}{
		m: make(map[uintptr]*goTable),
	}

	// vtabCursors maps sqlite3_vtab_cursor* (pCursor) to the corresponding Go
	// Cursor.
	vtabCursors = struct {
		mu sync.RWMutex
		m  map[uintptr]*goCursor
	}{
		m: make(map[uintptr]*goCursor),
	}
)

// goModule wraps a vtab.Module implementation with its name.
type goModule struct {
	name string
	impl vtab.Module

	// volatile is the module's opt-in to zero-copy TEXT/BLOB arguments for
	// Filter and Insert/Update ([vtab.VolatileArgsOpter]), read once at
	// registration.
	volatile bool
}

// goTable wraps a vtab.Table implementation and remembers its module.
type goTable struct {
	mod  *goModule
	impl vtab.Table

	// volatile: Filter and Insert/Update of this table get zero-copy
	// TEXT/BLOB arguments — the module opted in, or the table implements
	// [VTabVolatileArgs] and returned true. Read once when the table is made.
	volatile bool

	// findFuncs caches the scalar-UDF ids registered for this table's overloaded
	// functions (see [VTabFunctionFinder]), keyed by (name, nArg). xFindFunction
	// runs per prepare, so caching keeps repeated prepares from leaking a fresh
	// id each time; the ids are freed when the table disconnects or is destroyed.
	findFuncs map[funcKey]uintptr
}

type funcKey struct {
	name string
	nArg int32
}

// goCursor wraps a vtab.Cursor implementation and remembers its table.
type goCursor struct {
	table *goTable
	impl  vtab.Cursor

	// eofErr is a panic recovered from Eof, which has no error result. Eof
	// then reports a row, and the xColumn, xRowid or xNext call SQLite makes
	// for it returns this error instead. A query that makes none of those
	// calls for the row (LIMIT, EXISTS) never sees the error.
	eofErr error
}

// Use aliases of the underlying lib types so field layouts remain correct.
type cIndexConstraint = sqlite3.Tsqlite3_index_constraint
type cIndexOrderBy = sqlite3.Tsqlite3_index_orderby
type cConstraintUsage = sqlite3.Tsqlite3_index_constraint_usage

// registerModule is installed as the hook for vtab.RegisterModule.
func registerModule(name string, m vtab.Module) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.modules[name]; exists {
		return fmt.Errorf("sqlite: module %q already registered", name)
	}
	d.modules[name] = m
	return nil
}

func (c *conn) registerSingleModule(name string, m vtab.Module) error {
	return c.registerSingleModuleOpts(name, m, false)
}

// registerSingleEponymousModule registers an eponymous-only virtual table
// module: xCreate is NULL so SQLite forbids CREATE VIRTUAL TABLE and instead
// instantiates the table via xConnect when the module name is queried
// directly (e.g. `SELECT … FROM array(?)`). See
// https://sqlite.org/vtab.html#eponymous_virtual_tables for the contract.
func (c *conn) registerSingleEponymousModule(name string, m vtab.Module) error {
	return c.registerSingleModuleOpts(name, m, true)
}

func (c *conn) registerSingleModuleOpts(name string, m vtab.Module, eponymous bool) error {
	gm := &goModule{name: name, impl: m}
	if v, ok := m.(vtab.VolatileArgsOpter); ok {
		gm.volatile = v.VolatileArgs()
	}

	modPtr, err := c.nativeModule(name, eponymous)
	if err != nil {
		return err
	}
	zName, err := libc.CString(name)
	if err != nil {
		return err
	}
	defer libc.Xfree(c.tls, zName)

	// From here SQLite owns the id: it calls vtabModuleDestroy for it when it
	// releases the registration, and also when create_module_v2 fails.
	modID := vtabModules.register(gm)
	if rc := sqlite3.Xsqlite3_create_module_v2(c.tls, c.db, zName, modPtr, modID, cFuncPointer(vtabModuleDestroy)); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("create_module %q: %w", name, c.errstr(rc))
	}
	return nil
}

// vtabModuleDestroy is the xDestroy of a module registration; pAux is the id
// registerSingleModuleOpts minted.
func vtabModuleDestroy(tls *libc.TLS, pAux uintptr) {
	vtabModules.drop(pAux)
}

// nativeModule returns the sqlite3_module for a module name, allocating it on
// first use. It holds only the trampolines, which find the Go module through
// the registration's pAux, so it is shared by every registration of the name
// and never freed.
func (c *conn) nativeModule(name string, eponymous bool) (uintptr, error) {
	// Cache key disambiguates eponymous and non-eponymous registrations of
	// the same module name (different FxCreate wiring → separate native
	// structs).
	cacheKey := name
	if eponymous {
		cacheKey = name + "\x00eponymous"
	}

	nativeModules.mu.Lock()
	defer nativeModules.mu.Unlock()
	if existing, exists := nativeModules.m[cacheKey]; exists {
		return existing, nil
	}
	// Allocate with the C allocator so the transpiled SQLite code can
	// access the struct without tripping Go's checkptr.
	modPtr := libc.Xcalloc(c.tls, 1, types.Size_t(unsafe.Sizeof(sqlite3.Sqlite3_module{})))
	if modPtr == 0 {
		return 0, fmt.Errorf("sqlite: failed to allocate module %q", name)
	}
	mod := (*sqlite3.Sqlite3_module)(unsafe.Pointer(modPtr))
	mod.FiVersion = 2
	if !eponymous {
		mod.FxCreate = cFuncPointer(vtabCreateTrampoline)
	} // eponymous: FxCreate stays 0 (zeroed by Xcalloc)
	mod.FxConnect = cFuncPointer(vtabConnectTrampoline)
	mod.FxBestIndex = cFuncPointer(vtabBestIndexTrampoline)
	mod.FxDisconnect = cFuncPointer(vtabDisconnectTrampoline)
	mod.FxDestroy = cFuncPointer(vtabDestroyTrampoline)
	mod.FxOpen = cFuncPointer(vtabOpenTrampoline)
	mod.FxClose = cFuncPointer(vtabCloseTrampoline)
	mod.FxFilter = cFuncPointer(vtabFilterTrampoline)
	mod.FxNext = cFuncPointer(vtabNextTrampoline)
	mod.FxEof = cFuncPointer(vtabEofTrampoline)
	mod.FxColumn = cFuncPointer(vtabColumnTrampoline)
	mod.FxRowid = cFuncPointer(vtabRowidTrampoline)
	mod.FxFindFunction = cFuncPointer(vtabFindFunctionTrampoline)
	mod.FxRename = cFuncPointer(vtabRenameTrampoline)
	mod.FxUpdate = cFuncPointer(vtabUpdateTrampoline)
	mod.FxBegin = cFuncPointer(vtabBeginTrampoline)
	mod.FxSync = cFuncPointer(vtabSyncTrampoline)
	mod.FxCommit = cFuncPointer(vtabCommitTrampoline)
	mod.FxRollback = cFuncPointer(vtabRollbackTrampoline)
	mod.FxSavepoint = cFuncPointer(vtabSavepointTrampoline)
	mod.FxRelease = cFuncPointer(vtabReleaseTrampoline)
	mod.FxRollbackTo = cFuncPointer(vtabRollbackToTrampoline)
	nativeModules.m[cacheKey] = modPtr
	return modPtr, nil
}

func vtabConfig(tls *libc.TLS, db uintptr, op int32, args ...int32) error {
	var va uintptr
	if len(args) > 1 {
		return fmt.Errorf("vtab_config: too many args (%d)", len(args))
	}
	if len(args) == 1 {
		const vaSize = 8
		p := sqlite3.Xsqlite3_malloc(tls, vaSize)
		if p == 0 {
			return fmt.Errorf("vtab: out of memory")
		}
		defer sqlite3.Xsqlite3_free(tls, p)
		libc.VaList(p, args[0])
		va = p
	}
	if rc := sqlite3.Xsqlite3_vtab_config(tls, db, op, va); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("vtab_config op=%d: rc=%d", op, rc)
	}
	return nil
}

// vtabCreateTrampoline is the xCreate callback: it instantiates a table for a
// fresh CREATE VIRTUAL TABLE via the module's create ctor.
func vtabCreateTrampoline(tls *libc.TLS, db uintptr, pAux uintptr, argc int32, argv uintptr, ppVtab uintptr, pzErr uintptr) int32 {
	return vtabInstantiate(tls, db, pAux, argc, argv, ppVtab, pzErr, true)
}

// vtabConnectTrampoline is the xConnect callback: it mirrors
// vtabCreateTrampoline but uses the module's connect ctor — a reopen of an
// existing vtab, or the sole entry point for an eponymous table-valued
// function.
func vtabConnectTrampoline(tls *libc.TLS, db uintptr, pAux uintptr, argc int32, argv uintptr, ppVtab uintptr, pzErr uintptr) int32 {
	return vtabInstantiate(tls, db, pAux, argc, argv, ppVtab, pzErr, false)
}

// vtabInstantiate is the shared body of xCreate/xConnect: look up the Go
// module by pAux, build the table via the appropriate ctor, allocate the
// sqlite3_vtab, and record the Go table.
//
// The [VTabCtor] adapter's ctor gets the connection resolved from the db
// handle SQLite passed in, the one it is driving right now: the ctor's
// sqlite3_declare_vtab (and any nested prepare) must target that handle or it
// returns SQLITE_MISUSE. Each registration is per-connection (see
// vtabModules), so this is also the connection that registered the module.
func vtabInstantiate(tls *libc.TLS, db uintptr, pAux uintptr, argc int32, argv uintptr, ppVtab uintptr, pzErr uintptr, isCreate bool) (rc int32) {
	defer func() {
		if v := recover(); v != nil {
			setVtabError(tls, pzErr, callbackPanicError("vtab constructor", v).Error())
			rc = sqlite3.SQLITE_ERROR
		}
	}()
	gm := lookupGoModule(pAux)
	if gm == nil {
		setVtabError(tls, pzErr, fmt.Sprintf("vtab: unknown module id %d", pAux))
		return sqlite3.SQLITE_ERROR
	}
	args := extractVtabArgs(tls, argc, argv)

	var tbl vtab.Table
	var err error
	if cm, ok := gm.impl.(*vtabCtorModule); ok {
		c := connForDB(db)
		if c == nil {
			setVtabError(tls, pzErr, "vtab: no connection for db handle")
			return sqlite3.SQLITE_ERROR
		}
		ctor := cm.connectCtor
		if isCreate {
			ctor = cm.createCtor
		}
		tbl, err = cm.invoke(c, ctor, args)
	} else {
		ctx := vtab.NewContextWithConfig(func(schema string) error {
			zSchema, err := libc.CString(schema)
			if err != nil {
				return err
			}
			defer libc.Xfree(tls, zSchema)
			if rc := sqlite3.Xsqlite3_declare_vtab(tls, db, zSchema); rc != sqlite3.SQLITE_OK {
				return fmt.Errorf("declare_vtab failed: rc=%d", rc)
			}
			return nil
		}, func() error {
			return vtabConfig(tls, db, sqlite3.SQLITE_VTAB_CONSTRAINT_SUPPORT, 1)
		}, func(op int32, args ...int32) error {
			return vtabConfig(tls, db, op, args...)
		})
		if isCreate {
			tbl, err = gm.impl.Create(ctx, args)
		} else {
			tbl, err = gm.impl.Connect(ctx, args)
		}
	}
	if err != nil {
		setVtabError(tls, pzErr, err.Error())
		return sqlite3.SQLITE_ERROR
	}

	sz := unsafe.Sizeof(sqlite3.Sqlite3_vtab{})
	p := sqlite3.Xsqlite3_malloc(tls, int32(sz))
	if p == 0 {
		// The ctor succeeded and may have allocated shadow tables / handles; on
		// the NOMEM bail SQLite never gets a vtab to drive teardown against, so
		// release the Go Table here — Create pairs with xDestroy, Connect with
		// xDisconnect — rather than leak it.
		if isCreate {
			_ = recoverAsError("vtab Destroy", tbl.Destroy)
		} else {
			_ = recoverAsError("vtab Disconnect", tbl.Disconnect)
		}
		setVtabError(tls, pzErr, "vtab: out of memory")
		return sqlite3.SQLITE_NOMEM
	}
	mem := (*libc.RawMem)(unsafe.Pointer(p))[:sz:sz]
	for i := range mem {
		mem[i] = 0
	}
	*(*uintptr)(unsafe.Pointer(ppVtab)) = p

	gt := &goTable{mod: gm, impl: tbl, volatile: gm != nil && gm.volatile}
	if v, ok := tbl.(vtab.VolatileArgsOpter); ok && v.VolatileArgs() {
		gt.volatile = true
	}
	vtabTables.mu.Lock()
	vtabTables.m[p] = gt
	vtabTables.mu.Unlock()
	return sqlite3.SQLITE_OK
}

// bestIndexRawCtx holds the raw sqlite3_index_info* + tls for the BestIndex
// call currently in flight, keyed by the Go *IndexInfo handed to the module.
// The advanced BestIndex helpers (VTabDistinct, …) need the C pointer that the
// abstracted IndexInfo doesn't carry; an entry lives only for the one call, and
// each concurrent call has a distinct *IndexInfo, so keys never collide.
var bestIndexRawCtx = struct {
	mu sync.Mutex
	m  map[*IndexInfo]bestIndexRaw
}{m: map[*IndexInfo]bestIndexRaw{}}

type bestIndexRaw struct {
	tls   *libc.TLS
	pInfo uintptr
}

func setBestIndexRaw(info *IndexInfo, tls *libc.TLS, pInfo uintptr) {
	bestIndexRawCtx.mu.Lock()
	bestIndexRawCtx.m[info] = bestIndexRaw{tls: tls, pInfo: pInfo}
	bestIndexRawCtx.mu.Unlock()
}

func clearBestIndexRaw(info *IndexInfo) {
	bestIndexRawCtx.mu.Lock()
	delete(bestIndexRawCtx.m, info)
	bestIndexRawCtx.mu.Unlock()
}

func bestIndexRawFor(info *IndexInfo) (bestIndexRaw, bool) {
	bestIndexRawCtx.mu.Lock()
	r, ok := bestIndexRawCtx.m[info]
	bestIndexRawCtx.mu.Unlock()
	return r, ok
}

// VTabDistinctMode is how much a query relaxes the ordering/duplication of the
// rows a virtual table returns; the result of [VTabDistinct].
type VTabDistinctMode int

const (
	// VTabDistinctOrdered — rows must come back ordered by the ORDER BY terms
	// (the always-safe default).
	VTabDistinctOrdered VTabDistinctMode = 0
	// VTabDistinctGrouped — rows may be in any order, but rows equal across the
	// ORDER BY columns must be adjacent (grouped).
	VTabDistinctGrouped VTabDistinctMode = 1
	// VTabDistinctDistinct — like grouped, and the table need not return two rows
	// that are equal across all ORDER BY columns.
	VTabDistinctDistinct VTabDistinctMode = 2
	// VTabDistinctUnordered — only the set of distinct values of the used columns
	// is needed, in any order (the most freedom).
	VTabDistinctUnordered VTabDistinctMode = 3
)

// VTabDistinct reports how much the current query lets the virtual table relax
// row ordering and skip duplicates — so a module can, for example, return only
// distinct values or stop sorting. Call it from a module's BestIndex.
// Equivalent to sqlite3_vtab_distinct. It returns VTabDistinctOrdered (the safe
// default) if called outside a BestIndex invocation. See
// https://sqlite.org/c3ref/vtab_distinct.html for the exact contract.
func VTabDistinct(info *IndexInfo) VTabDistinctMode {
	r, ok := bestIndexRawFor(info)
	if !ok {
		return VTabDistinctOrdered
	}
	return VTabDistinctMode(sqlite3.Xsqlite3_vtab_distinct(r.tls, r.pInfo))
}

// vtabBestIndexTrampoline maps sqlite3_index_info to vtab.IndexInfo and
// delegates to Table.BestIndex. It also mirrors constraint and ORDER BY
// information into the Go structure.
func vtabBestIndexTrampoline(tls *libc.TLS, pVtab uintptr, pInfo uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab BestIndex", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}

	idx := (*sqlite3.Sqlite3_index_info)(unsafe.Pointer(pInfo))
	info := &vtab.IndexInfo{}

	// Populate Constraints from sqlite3_index_info.aConstraint.
	if idx.FnConstraint > 0 && idx.FaConstraint != 0 {
		n := int(idx.FnConstraint)
		cs := make([]vtab.Constraint, 0, n)
		base := idx.FaConstraint
		sz := unsafe.Sizeof(cIndexConstraint{})
		for i := range n {
			c := (*cIndexConstraint)(unsafe.Pointer(base + uintptr(i)*sz))
			op := vtab.OpUnknown
			switch int32(c.Fop) {
			case sqlite3.SQLITE_INDEX_CONSTRAINT_EQ:
				op = vtab.OpEQ
			case sqlite3.SQLITE_INDEX_CONSTRAINT_GT:
				op = vtab.OpGT
			case sqlite3.SQLITE_INDEX_CONSTRAINT_LE:
				op = vtab.OpLE
			case sqlite3.SQLITE_INDEX_CONSTRAINT_LT:
				op = vtab.OpLT
			case sqlite3.SQLITE_INDEX_CONSTRAINT_GE:
				op = vtab.OpGE
			case sqlite3.SQLITE_INDEX_CONSTRAINT_MATCH:
				op = vtab.OpMATCH
			case sqlite3.SQLITE_INDEX_CONSTRAINT_NE:
				op = vtab.OpNE
			case sqlite3.SQLITE_INDEX_CONSTRAINT_IS:
				op = vtab.OpIS
			case sqlite3.SQLITE_INDEX_CONSTRAINT_ISNOT:
				op = vtab.OpISNOT
			case sqlite3.SQLITE_INDEX_CONSTRAINT_ISNULL:
				op = vtab.OpISNULL
			case sqlite3.SQLITE_INDEX_CONSTRAINT_ISNOTNULL:
				op = vtab.OpISNOTNULL
			case sqlite3.SQLITE_INDEX_CONSTRAINT_LIKE:
				op = vtab.OpLIKE
			case sqlite3.SQLITE_INDEX_CONSTRAINT_GLOB:
				op = vtab.OpGLOB
			case sqlite3.SQLITE_INDEX_CONSTRAINT_REGEXP:
				op = vtab.OpREGEXP
			case sqlite3.SQLITE_INDEX_CONSTRAINT_FUNCTION:
				op = vtab.OpFUNCTION
			case sqlite3.SQLITE_INDEX_CONSTRAINT_LIMIT:
				op = vtab.OpLIMIT
			case sqlite3.SQLITE_INDEX_CONSTRAINT_OFFSET:
				op = vtab.OpOFFSET
			}
			cs = append(cs, vtab.Constraint{
				Column:   int(c.FiColumn),
				Op:       op,
				Usable:   c.Fusable != 0,
				ArgIndex: -1, // 0-based; -1 means ignore
				Omit:     false,
			})
		}
		info.Constraints = cs
	}

	// Populate OrderBy from sqlite3_index_info.aOrderBy.
	if idx.FnOrderBy > 0 && idx.FaOrderBy != 0 {
		n := int(idx.FnOrderBy)
		obs := make([]vtab.OrderBy, 0, n)
		base := idx.FaOrderBy
		sz := unsafe.Sizeof(cIndexOrderBy{})
		for i := range n {
			ob := (*cIndexOrderBy)(unsafe.Pointer(base + uintptr(i)*sz))
			obs = append(obs, vtab.OrderBy{
				Column: int(ob.FiColumn),
				Desc:   ob.Fdesc != 0,
			})
		}
		info.OrderBy = obs
	}

	// Populate ColUsed and idxFlags for module visibility.
	if idx.FcolUsed != 0 {
		info.ColUsed = uint64(idx.FcolUsed)
	}
	if idx.FidxFlags != 0 {
		info.IdxFlags = int(idx.FidxFlags)
	}

	// Expose the raw sqlite3_index_info to the advanced BestIndex helpers
	// (VTabDistinct, …) for the duration of this call — the Go IndexInfo hides it.
	setBestIndexRaw(info, tls, pInfo)
	defer clearBestIndexRaw(info)

	if err := gt.impl.BestIndex(info); err != nil {
		if errors.Is(err, ErrVTabConstraint) {
			// The plan is unusable, not the query: the planner drops it and
			// tries another, such as one that feeds the constraint from an
			// outer loop of a join.
			return sqlite3.SQLITE_CONSTRAINT
		}
		// Report error via zErrMsg on pVtab.
		setVtabZErrMsg(tls, pVtab, err.Error())
		return sqlite3.SQLITE_ERROR
	}

	// Propagate any ArgIndex assignments back into aConstraintUsage so that
	// SQLite will populate xFilter's argv[] accordingly.
	if idx.FnConstraint > 0 && idx.FaConstraintUsage != 0 && len(info.Constraints) > 0 {
		n := int(idx.FnConstraint)
		base := idx.FaConstraintUsage
		sz := unsafe.Sizeof(cConstraintUsage{})
		for i := 0; i < n && i < len(info.Constraints); i++ {
			cu := (*cConstraintUsage)(unsafe.Pointer(base + uintptr(i)*sz))
			argIndex := info.Constraints[i].ArgIndex
			if argIndex >= 0 {
				// Go ArgIndex is 0-based; SQLite wants 1-based.
				cu.FargvIndex = int32(argIndex + 1)
			}
			if info.Constraints[i].Omit {
				cu.Fomit = 1
			}
		}
	}
	// Guard against int32 overflow: SQLite expects idxNum as int32.
	if info.IdxNum < math.MinInt32 || info.IdxNum > math.MaxInt32 {
		setVtabZErrMsg(tls, pVtab, fmt.Sprintf("vtab: IdxNum %d out of int32 range", info.IdxNum))
		return sqlite3.SQLITE_ERROR
	}
	idx.FidxNum = int32(info.IdxNum)
	if info.IdxStr != "" {
		// Allocate using SQLite allocator because needToFreeIdxStr=1 instructs
		// SQLite to free the string with sqlite3_free.
		z := sqlite3AllocCString(tls, info.IdxStr)
		if z != 0 {
			idx.FidxStr = z
			idx.FneedToFreeIdxStr = 1
		}
	}
	if info.OrderByConsumed {
		idx.ForderByConsumed = 1
	}
	if info.IdxFlags != 0 {
		idx.FidxFlags = int32(info.IdxFlags)
	}
	if info.EstimatedCost != 0 {
		idx.FestimatedCost = info.EstimatedCost
	}
	if info.EstimatedRows != 0 {
		idx.FestimatedRows = sqlite3.Sqlite3_int64(info.EstimatedRows)
	}
	return sqlite3.SQLITE_OK
}

// vtabDisconnectTrampoline is xDisconnect. It frees the sqlite3_vtab and
// calls Table.Disconnect.
func vtabDisconnectTrampoline(tls *libc.TLS, pVtab uintptr) int32 {
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt != nil {
		_ = recoverAsError("vtab Disconnect", gt.impl.Disconnect)
	}
	releaseVtab(tls, pVtab, gt)
	return sqlite3.SQLITE_OK
}

// vtabDestroyTrampoline is xDestroy: Table.Destroy, then the same release as
// xDisconnect. When Destroy fails, SQLite keeps the table (DROP TABLE fails
// with SQLITE_ERROR, though SQLite does not report xDestroy's message, and
// the sqlite3_vtab stays in use, to be disconnected later), so nothing is
// released.
func vtabDestroyTrampoline(tls *libc.TLS, pVtab uintptr) int32 {
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt != nil {
		if err := recoverAsError("vtab Destroy", gt.impl.Destroy); err != nil {
			return sqlite3.SQLITE_ERROR
		}
	}
	releaseVtab(tls, pVtab, gt)
	return sqlite3.SQLITE_OK
}

// releaseVtab drops the Go table for pVtab and frees the sqlite3_vtab, with an
// error message SQLite never took.
func releaseVtab(tls *libc.TLS, pVtab uintptr, gt *goTable) {
	if gt != nil {
		freeTableFindFuncs(gt)
		vtabTables.mu.Lock()
		delete(vtabTables.m, pVtab)
		vtabTables.mu.Unlock()
	}
	if vt := (*sqlite3.Sqlite3_vtab)(unsafe.Pointer(pVtab)); vt.FzErrMsg != 0 {
		sqlite3.Xsqlite3_free(tls, vt.FzErrMsg)
	}
	sqlite3.Xsqlite3_free(tls, pVtab)
}

// vtabOpenTrampoline is xOpen. It allocates an empty sqlite3_vtab_cursor and
// creates a Go Cursor via Table.Open.
func vtabOpenTrampoline(tls *libc.TLS, pVtab uintptr, ppCursor uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Open", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}

	curImpl, err := gt.impl.Open()
	if err != nil {
		setVtabZErrMsg(tls, pVtab, err.Error())
		return sqlite3.SQLITE_ERROR
	}

	sz := unsafe.Sizeof(sqlite3.Sqlite3_vtab_cursor{})
	p := sqlite3.Xsqlite3_malloc(tls, int32(sz))
	if p == 0 {
		// SQLite never gets the cursor, so it will never xClose it.
		_ = recoverAsError("vtab cursor Close", curImpl.Close)
		return sqlite3.SQLITE_NOMEM
	}
	mem := (*libc.RawMem)(unsafe.Pointer(p))[:sz:sz]
	for i := range mem {
		mem[i] = 0
	}
	*(*uintptr)(unsafe.Pointer(ppCursor)) = p

	// Link cursor back to its vtab so error reporting can set zErrMsg.
	cur := (*sqlite3.Sqlite3_vtab_cursor)(unsafe.Pointer(p))
	cur.FpVtab = pVtab

	gc := &goCursor{table: gt, impl: curImpl}
	vtabCursors.mu.Lock()
	vtabCursors.m[p] = gc
	vtabCursors.mu.Unlock()
	return sqlite3.SQLITE_OK
}

// vtabCloseTrampoline is xClose. It frees the sqlite3_vtab_cursor and calls
// Cursor.Close.
func vtabCloseTrampoline(tls *libc.TLS, pCursor uintptr) int32 {
	vtabCursors.mu.RLock()
	gc := vtabCursors.m[pCursor]
	vtabCursors.mu.RUnlock()
	if gc != nil {
		_ = recoverAsError("vtab cursor Close", gc.impl.Close)
		vtabCursors.mu.Lock()
		delete(vtabCursors.m, pCursor)
		vtabCursors.mu.Unlock()
	}
	sqlite3.Xsqlite3_free(tls, pCursor)
	return sqlite3.SQLITE_OK
}

// vtabFilterTrampoline is xFilter.
func vtabFilterTrampoline(tls *libc.TLS, pCursor uintptr, idxNum int32, idxStr uintptr, argc int32, argv uintptr) (rc int32) {
	defer recoverVTabPanic(tls, cursorVtab(pCursor), "vtab cursor Filter", &rc)
	vtabCursors.mu.RLock()
	gc := vtabCursors.m[pCursor]
	vtabCursors.mu.RUnlock()
	if gc == nil {
		return sqlite3.SQLITE_ERROR
	}

	var idxStrGo string
	if idxStr != 0 {
		idxStrGo = libc.GoString(idxStr)
	}
	sp := functionArgs(tls, argc, argv, gc.table != nil && gc.table.volatile)
	defer releaseUDFArgs(sp)
	gc.eofErr = nil
	err := gc.impl.Filter(int(idxNum), idxStrGo, *sp)
	if err != nil {
		setVtabZErrMsg(tls, cursorVtab(pCursor), err.Error())
		return sqlite3.SQLITE_ERROR
	}
	return sqlite3.SQLITE_OK
}

// cursorVtab returns the sqlite3_vtab a cursor belongs to (linked by xOpen),
// where its errors are reported, or 0.
func cursorVtab(pCursor uintptr) uintptr {
	if pCursor == 0 {
		return 0
	}
	return (*sqlite3.Sqlite3_vtab_cursor)(unsafe.Pointer(pCursor)).FpVtab
}

// vtabNextTrampoline is xNext.
func vtabNextTrampoline(tls *libc.TLS, pCursor uintptr) (rc int32) {
	defer recoverVTabPanic(tls, cursorVtab(pCursor), "vtab cursor Next", &rc)
	vtabCursors.mu.RLock()
	gc := vtabCursors.m[pCursor]
	vtabCursors.mu.RUnlock()
	if gc == nil {
		return sqlite3.SQLITE_ERROR
	}
	err := gc.eofErr
	if err == nil {
		err = gc.impl.Next()
	}
	if err != nil {
		setVtabZErrMsg(tls, cursorVtab(pCursor), err.Error())
		return sqlite3.SQLITE_ERROR
	}
	return sqlite3.SQLITE_OK
}

// vtabEofTrampoline is xEof.
func vtabEofTrampoline(tls *libc.TLS, pCursor uintptr) int32 {
	vtabCursors.mu.RLock()
	gc := vtabCursors.m[pCursor]
	vtabCursors.mu.RUnlock()
	if gc == nil {
		return 1
	}
	if gc.eofErr != nil {
		return 0
	}
	var eof bool
	if err := recoverAsError("vtab cursor Eof", func() error { eof = gc.impl.Eof(); return nil }); err != nil {
		// xEof has no error result; see goCursor.eofErr.
		gc.eofErr = err
		return 0
	}
	if eof {
		return 1
	}
	return 0
}

// vtabColumnTrampoline is xColumn.
func vtabColumnTrampoline(tls *libc.TLS, pCursor uintptr, ctx uintptr, iCol int32) (rc int32) {
	defer recoverResultPanic(tls, ctx, "vtab cursor Column", &rc)
	vtabCursors.mu.RLock()
	gc := vtabCursors.m[pCursor]
	vtabCursors.mu.RUnlock()
	if gc == nil {
		sqlite3.Xsqlite3_result_null(tls, ctx)
		return sqlite3.SQLITE_OK
	}
	var val Value
	err := gc.eofErr
	if err == nil {
		val, err = gc.impl.Column(int(iCol))
	}
	if err != nil {
		// Report via result error on the context.
		z, cerr := libc.CString(err.Error())
		if cerr == nil {
			defer libc.Xfree(tls, z)
			sqlite3.Xsqlite3_result_error(tls, ctx, z, -1)
			sqlite3.Xsqlite3_result_error_code(tls, ctx, sqlite3.SQLITE_ERROR)
		} else {
			sqlite3.Xsqlite3_result_error_code(tls, ctx, sqlite3.SQLITE_ERROR)
		}
		return sqlite3.SQLITE_ERROR
	}
	if err := functionReturnValue(tls, ctx, val); err != nil {
		// Include a descriptive error message for easier debugging
		// (e.g., unsupported type conversions).
		z, cerr := libc.CString(err.Error())
		if cerr == nil {
			defer libc.Xfree(tls, z)
			sqlite3.Xsqlite3_result_error(tls, ctx, z, -1)
		}
		sqlite3.Xsqlite3_result_error_code(tls, ctx, sqlite3.SQLITE_ERROR)
		return sqlite3.SQLITE_ERROR
	}
	return sqlite3.SQLITE_OK
}

// vtabRowidTrampoline is xRowid.
func vtabRowidTrampoline(tls *libc.TLS, pCursor uintptr, pRowid uintptr) (rc int32) {
	*(*int64)(unsafe.Pointer(pRowid)) = 0
	defer recoverVTabPanic(tls, cursorVtab(pCursor), "vtab cursor Rowid", &rc)
	vtabCursors.mu.RLock()
	gc := vtabCursors.m[pCursor]
	vtabCursors.mu.RUnlock()
	if gc == nil {
		return sqlite3.SQLITE_OK
	}
	var rowid int64
	err := gc.eofErr
	if err == nil {
		rowid, err = gc.impl.Rowid()
	}
	if err != nil {
		setVtabZErrMsg(tls, cursorVtab(pCursor), err.Error())
		return sqlite3.SQLITE_ERROR
	}
	*(*int64)(unsafe.Pointer(pRowid)) = rowid
	return sqlite3.SQLITE_OK
}

func lookupGoModule(id uintptr) *goModule {
	gm, _ := vtabModules.lookup(id)
	return gm
}

func extractVtabArgs(tls *libc.TLS, argc int32, argv uintptr) []string {
	args := make([]string, argc)
	for i := range int(argc) {
		cstr := *(*uintptr)(unsafe.Pointer(argv + uintptr(i)*unsafe.Sizeof(uintptr(0))))
		args[i] = libc.GoString(cstr)
	}
	return args
}

func setVtabError(tls *libc.TLS, pzErr uintptr, msg string) {
	if pzErr == 0 {
		return
	}
	z := sqlite3AllocCString(tls, msg)
	if z == 0 {
		return
	}
	*(*uintptr)(unsafe.Pointer(pzErr)) = z
}

// setVtabZErrMsg sets pVtab->zErrMsg to a newly allocated C string containing
// msg. SQLite will free this pointer.
func setVtabZErrMsg(tls *libc.TLS, pVtab uintptr, msg string) {
	if pVtab == 0 {
		return
	}
	vt := (*sqlite3.Sqlite3_vtab)(unsafe.Pointer(pVtab))
	if vt.FzErrMsg != 0 {
		sqlite3.Xsqlite3_free(tls, vt.FzErrMsg)
		vt.FzErrMsg = 0
	}
	z := sqlite3AllocCString(tls, msg)
	if z == 0 {
		return
	}
	vt.FzErrMsg = z
}

// Optional vtab callbacks

// vtabFindFunctionTrampoline is xFindFunction. A table whose impl satisfies
// [VTabFunctionFinder] can override a SQL function applied to its columns; the
// Go function is dispatched through the shared scalar-UDF funcTrampoline. A table
// that declines (or doesn't implement the interface) reports not found (return 0).
func vtabFindFunctionTrampoline(tls *libc.TLS, pVtab uintptr, nArg int32, zName uintptr, pxFunc uintptr, ppArg uintptr) (r int32) {
	decline := func() int32 {
		if pxFunc != 0 {
			*(*uintptr)(unsafe.Pointer(pxFunc)) = 0
		}
		if ppArg != 0 {
			*(*uintptr)(unsafe.Pointer(ppArg)) = 0
		}
		return 0
	}
	// xFindFunction has no error result: a FindFunction that panics declines.
	defer func() {
		if recover() != nil {
			r = decline()
		}
	}()

	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return decline()
	}
	finder, ok := gt.impl.(VTabFunctionFinder)
	if !ok {
		return decline()
	}
	name := libc.GoString(zName)
	fn, op, found := finder.FindFunction(int(nArg), name)
	if !found || fn == nil {
		return decline()
	}

	// Register the Go function through the shared scalar-UDF machinery once per
	// (name, nArg) on this table, and reuse the id on repeated prepares so
	// per-prepare xFindFunction calls don't leak. The id (both its map entry and
	// its id-generator bit) is released when the table disconnects — see
	// freeTableFindFuncs.
	key := funcKey{name: name, nArg: nArg}
	vtabTables.mu.Lock()
	if gt.findFuncs == nil {
		gt.findFuncs = map[funcKey]uintptr{}
	}
	id, cached := gt.findFuncs[key]
	if !cached {
		xFuncs.mu.Lock()
		id = xFuncs.ids.next()
		xFuncs.m[id] = xFuncEntry{fn: fn}
		xFuncs.mu.Unlock()
		gt.findFuncs[key] = id
	}
	vtabTables.mu.Unlock()

	// SQLite always passes non-null out-params here; guard symmetrically with the
	// decline path rather than trusting that on the write branch.
	if pxFunc != 0 {
		*(*uintptr)(unsafe.Pointer(pxFunc)) = cFuncPointer(funcTrampoline)
	}
	if ppArg != 0 {
		*(*uintptr)(unsafe.Pointer(ppArg)) = id
	}
	if op <= 0 {
		return 1 // a plain function override
	}
	return int32(op)
}

// freeTableFindFuncs releases the scalar-UDF ids a table registered for its
// overloaded functions — both the closure in xFuncs.m and the id-generator bit,
// matching every other transient xFuncs registration (see hooks.go). Called from
// xDisconnect / xDestroy after SQLite has expired any statement that referenced
// them, so no dispatch can still reach a reclaimed id. Holds vtabTables.mu while
// touching gt.findFuncs, the same lock the trampoline uses to populate it.
func freeTableFindFuncs(gt *goTable) {
	if gt == nil {
		return
	}
	vtabTables.mu.Lock()
	defer vtabTables.mu.Unlock()
	if len(gt.findFuncs) == 0 {
		return
	}
	xFuncs.mu.Lock()
	for _, id := range gt.findFuncs {
		delete(xFuncs.m, id)
		xFuncs.ids.reclaim(id)
	}
	xFuncs.mu.Unlock()
	gt.findFuncs = nil
}

// vtabRenameTrampoline is xRename. Calls Table.Rename if implemented.
func vtabRenameTrampoline(tls *libc.TLS, pVtab uintptr, zNew uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Rename", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	name := libc.GoString(zNew)
	if r, ok := gt.impl.(interface{ Rename(string) error }); ok {
		if err := r.Rename(name); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

// vtabUpdateTrampoline is xUpdate. Not supported by default; report read-only.
func vtabUpdateTrampoline(tls *libc.TLS, pVtab uintptr, argc int32, argv uintptr, pRowid uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Update", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	upd, ok := gt.impl.(interface {
		Insert(cols []vtab.Value, rowid *int64) error
		Update(oldRowid int64, cols []vtab.Value, newRowid *int64) error
		Delete(oldRowid int64) error
	})
	if !ok {
		return sqlite3.SQLITE_READONLY
	}

	// DELETE: argc == 1; argv[0]=oldRowid
	if argc == 1 {
		valPtr := *(*uintptr)(unsafe.Pointer(argv))
		oldRowid := int64(0)
		if sqlite3.Xsqlite3_value_type(tls, valPtr) != sqlite3.SQLITE_NULL {
			oldRowid = int64(sqlite3.Xsqlite3_value_int64(tls, valPtr))
		}
		if err := upd.Delete(oldRowid); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
		return sqlite3.SQLITE_OK
	}

	// INSERT or UPDATE: argc == N+2. argv[0]=oldRowid (NULL for insert),
	// argv[1]=newRowid (or desired rowid for insert, may be NULL),
	// argv[2..N+1]=column values.
	if argc < 3 {
		return sqlite3.SQLITE_MISUSE
	}
	nCols := argc - 2
	// Extract column values starting from argv[2]
	colsPtr := argv + uintptr(2)*sqliteValPtrSize
	sp := functionArgs(tls, nCols, colsPtr, gt.volatile)
	defer releaseUDFArgs(sp)
	cols := *sp

	// Determine old/new rowid
	oldPtr := *(*uintptr)(unsafe.Pointer(argv + uintptr(0)*sqliteValPtrSize))
	newPtr := *(*uintptr)(unsafe.Pointer(argv + uintptr(1)*sqliteValPtrSize))

	oldIsNull := sqlite3.Xsqlite3_value_type(tls, oldPtr) == sqlite3.SQLITE_NULL
	newIsNull := sqlite3.Xsqlite3_value_type(tls, newPtr) == sqlite3.SQLITE_NULL

	if oldIsNull {
		// INSERT
		var rid int64
		if !newIsNull {
			rid = int64(sqlite3.Xsqlite3_value_int64(tls, newPtr))
		}
		if err := upd.Insert(cols, &rid); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
		if pRowid != 0 {
			*(*int64)(unsafe.Pointer(pRowid)) = rid
		}
		return sqlite3.SQLITE_OK
	}

	// UPDATE
	oldRowid := int64(sqlite3.Xsqlite3_value_int64(tls, oldPtr))
	var newRid int64
	if !newIsNull {
		newRid = int64(sqlite3.Xsqlite3_value_int64(tls, newPtr))
	}
	if err := upd.Update(oldRowid, cols, &newRid); err != nil {
		setVtabZErrMsg(tls, pVtab, err.Error())
		return sqlite3.SQLITE_ERROR
	}
	if pRowid != 0 && newRid != 0 {
		*(*int64)(unsafe.Pointer(pRowid)) = newRid
	}
	return sqlite3.SQLITE_OK
}

// Transactional callbacks
func vtabBeginTrampoline(tls *libc.TLS, pVtab uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Begin", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ Begin() error }); ok {
		if err := tr.Begin(); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

func vtabSyncTrampoline(tls *libc.TLS, pVtab uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Sync", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ Sync() error }); ok {
		if err := tr.Sync(); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

func vtabCommitTrampoline(tls *libc.TLS, pVtab uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Commit", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ Commit() error }); ok {
		if err := tr.Commit(); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

func vtabRollbackTrampoline(tls *libc.TLS, pVtab uintptr) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Rollback", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ Rollback() error }); ok {
		if err := tr.Rollback(); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

func vtabSavepointTrampoline(tls *libc.TLS, pVtab uintptr, i int32) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Savepoint", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ Savepoint(int) error }); ok {
		if err := tr.Savepoint(int(i)); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

func vtabReleaseTrampoline(tls *libc.TLS, pVtab uintptr, i int32) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab Release", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ Release(int) error }); ok {
		if err := tr.Release(int(i)); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}

func vtabRollbackToTrampoline(tls *libc.TLS, pVtab uintptr, i int32) (rc int32) {
	defer recoverVTabPanic(tls, pVtab, "vtab RollbackTo", &rc)
	vtabTables.mu.RLock()
	gt := vtabTables.m[pVtab]
	vtabTables.mu.RUnlock()
	if gt == nil {
		return sqlite3.SQLITE_ERROR
	}
	if tr, ok := gt.impl.(interface{ RollbackTo(int) error }); ok {
		if err := tr.RollbackTo(int(i)); err != nil {
			setVtabZErrMsg(tls, pVtab, err.Error())
			return sqlite3.SQLITE_ERROR
		}
	}
	return sqlite3.SQLITE_OK
}
