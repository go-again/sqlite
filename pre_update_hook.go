package sqlite

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"unsafe"

	"gosqlite.org/internal/cabi"
	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	xPreUpdateHandlers = struct {
		mu sync.RWMutex
		m  map[uintptr]*preUpdateState
	}{
		m: make(map[uintptr]*preUpdateState),
	}
	xCommitHandlers = struct {
		mu sync.RWMutex
		m  map[uintptr]CommitHookFn
	}{
		m: make(map[uintptr]CommitHookFn),
	}
	xRollbackHandlers = struct {
		mu sync.RWMutex
		m  map[uintptr]RollbackHookFn
	}{
		m: make(map[uintptr]RollbackHookFn),
	}
)

// preUpdateState is a connection's Go preupdate hook, together with what the
// session extension would have in SQLite's one preupdate-hook slot if the Go
// hook did not hold it.
//
// SQLite's sessions run on the preupdate hook too. sqlite3session_create
// installs the session code's own callback with the new session as its
// context, chaining the previous context as the next session, and
// sqlite3session_delete walks that chain from whatever context the slot holds.
// A Go hook taking the slot would make sessions walk the conn handle as a
// session (and crash), or would unhook every session (which then record
// nothing). So while a Go hook is registered, the slot holds
// preUpdateHookTrampoline, which runs the session callback (sessFn with
// sessArg, the head of the session chain) and then the Go hook; and
// [Conn.CreateSession] and [Session.Close] put the session chain back in the
// slot around their call into SQLite (see withSessionSlot).
type preUpdateState struct {
	fn      PreUpdateHookFn
	sessFn  uintptr
	sessArg uintptr
}

type PreUpdateHookFn func(SQLitePreUpdateData)

// RegisterPreUpdateHook installs callback to run before each row change on
// the connection; nil removes it. A connection has one preupdate hook. It
// coexists with the [Session]s on the connection, which SQLite drives through
// the same hook.
func (c *conn) RegisterPreUpdateHook(callback PreUpdateHookFn) {
	if c.closed() {
		return
	}
	xPreUpdateHandlers.mu.Lock()
	defer xPreUpdateHandlers.mu.Unlock()
	st := xPreUpdateHandlers.m[c.db]
	if callback == nil {
		if st == nil {
			return // nothing of ours in the slot; leave any sessions hooked
		}
		delete(xPreUpdateHandlers.m, c.db)
		c.installSessionSlot(st)
		return
	}
	if st != nil {
		st.fn = callback
		return
	}
	db := (*sqlite3.Tsqlite3)(unsafe.Pointer(c.db))
	st = &preUpdateState{fn: callback, sessFn: db.FxPreUpdateCallback, sessArg: db.FpPreUpdateArg}
	xPreUpdateHandlers.m[c.db] = st
	sqlite3.Xsqlite3_preupdate_hook(c.tls, c.db, cFuncPointer(preUpdateHookTrampoline), c.db)
}

// installSessionSlot puts the session chain recorded in st back in the
// preupdate-hook slot, or empties the slot when no session is left.
func (c *conn) installSessionSlot(st *preUpdateState) {
	if st.sessArg == 0 {
		sqlite3.Xsqlite3_preupdate_hook(c.tls, c.db, 0, 0)
		return
	}
	sqlite3.Xsqlite3_preupdate_hook(c.tls, c.db, st.sessFn, st.sessArg)
}

// withSessionSlot runs fn, a call into the session extension, with the
// session chain in the preupdate-hook slot instead of the Go hook, then
// records the chain fn left there and puts the Go hook back. Without a Go
// hook the slot holds the chain already, and fn just runs.
func (c *conn) withSessionSlot(fn func()) {
	xPreUpdateHandlers.mu.Lock()
	defer xPreUpdateHandlers.mu.Unlock()
	st := xPreUpdateHandlers.m[c.db]
	if st == nil {
		fn()
		return
	}
	c.installSessionSlot(st)
	fn()
	db := (*sqlite3.Tsqlite3)(unsafe.Pointer(c.db))
	st.sessFn, st.sessArg = db.FxPreUpdateCallback, db.FpPreUpdateArg
	sqlite3.Xsqlite3_preupdate_hook(c.tls, c.db, cFuncPointer(preUpdateHookTrampoline), c.db)
}

type CommitHookFn func() int32

func (c *conn) RegisterCommitHook(callback CommitHookFn) {
	if c.closed() {
		return
	}
	if callback == nil {
		xCommitHandlers.mu.Lock()
		delete(xCommitHandlers.m, c.db)
		xCommitHandlers.mu.Unlock()
		sqlite3.Xsqlite3_commit_hook(c.tls, c.db, uintptr(unsafe.Pointer(nil)), uintptr(unsafe.Pointer(nil)))
		return
	}
	xCommitHandlers.mu.Lock()
	xCommitHandlers.m[c.db] = callback
	xCommitHandlers.mu.Unlock()
	sqlite3.Xsqlite3_commit_hook(c.tls, c.db, cFuncPointer(commitHookTrampoline), c.db)
}

type RollbackHookFn func()

func (c *conn) RegisterRollbackHook(callback RollbackHookFn) {
	if c.closed() {
		return
	}
	if callback == nil {
		xRollbackHandlers.mu.Lock()
		delete(xRollbackHandlers.m, c.db)
		xRollbackHandlers.mu.Unlock()
		sqlite3.Xsqlite3_rollback_hook(c.tls, c.db, uintptr(unsafe.Pointer(nil)), uintptr(unsafe.Pointer(nil)))
		return
	}
	xRollbackHandlers.mu.Lock()
	xRollbackHandlers.m[c.db] = callback
	xRollbackHandlers.mu.Unlock()
	sqlite3.Xsqlite3_rollback_hook(c.tls, c.db, cFuncPointer(rollbackHookTrampoline), c.db)
}

type SQLitePreUpdateData struct {
	tls          *libc.TLS
	pCsr         uintptr
	Op           int32
	DatabaseName string
	TableName    string
	OldRowID     int64
	NewRowID     int64
}

// Depth returns the source path of the write, see sqlite3_preupdate_depth()
func (d *SQLitePreUpdateData) Depth() int {
	return int(sqlite3.Xsqlite3_preupdate_depth(d.tls, d.pCsr))
}

// Count returns the number of columns in the row
func (d *SQLitePreUpdateData) Count() int {
	return int(sqlite3.Xsqlite3_preupdate_count(d.tls, d.pCsr))
}

func (d *SQLitePreUpdateData) row(dest []any, new bool) error {
	count := d.Count()
	ppValue, err := mallocValue(d.tls)
	if err != nil {
		return err
	}
	defer libc.Xfree(d.tls, ppValue)

	for i := 0; i < count && i < len(dest); i++ {
		val, err := d.value(ppValue, i, new)
		if err != nil {
			return err
		}
		if dest[i] != nil && reflect.TypeOf(dest[i]).Kind() == reflect.Pointer {
			if err := convertAssign(dest[i], val); err != nil {
				return fmt.Errorf("sqlite: preupdate column %d: %w", i, err)
			}
			continue
		}
		dest[i] = val
	}
	return nil
}

// Old populates dest with the row data to be replaced. Each element of dest
// that is a pointer is filled the way database/sql's Rows.Scan fills it
// (d.Old(&id, &name)); any other element, typically nil, is replaced by the
// column's value, so vals := make([]any, d.Count()); d.Old(vals...) collects
// the row. Columns past len(dest) are skipped.
func (d *SQLitePreUpdateData) Old(dest ...any) error {
	if d.Op == sqlite3.SQLITE_INSERT {
		return errors.New("there is no old row for INSERT operations")
	}
	return d.row(dest, false)
}

// New populates dest with the replacement row data, the same way [SQLitePreUpdateData.Old] does.
func (d *SQLitePreUpdateData) New(dest ...any) error {
	if d.Op == sqlite3.SQLITE_DELETE {
		return errors.New("there is no new row for DELETE operations")
	}
	return d.row(dest, true)
}

const ptrValSize = types.Size_t(unsafe.Sizeof(&sqlite3.Sqlite3_value{}))

func mallocValue(tls *libc.TLS) (uintptr, error) {
	p := libc.Xmalloc(tls, ptrValSize)
	if p == 0 {
		return 0, fmt.Errorf("out of memory")
	}
	return p, nil
}

func (d *SQLitePreUpdateData) value(ppValue uintptr, i int, new bool) (any, error) {
	// mallocValue uses Xmalloc, which does not zero the slot. The accessor may
	// leave the slot untouched on error (out-of-range column, wrong-phase call),
	// so zero it first and honor the return code instead of dereferencing an
	// uninitialized heap word.
	*(*uintptr)(unsafe.Pointer(ppValue)) = 0
	var rc int32
	if new {
		rc = sqlite3.Xsqlite3_preupdate_new(d.tls, d.pCsr, int32(i), ppValue)
	} else {
		rc = sqlite3.Xsqlite3_preupdate_old(d.tls, d.pCsr, int32(i), ppValue)
	}
	if rc != sqlite3.SQLITE_OK {
		return nil, fmt.Errorf("sqlite: preupdate value(col=%d): rc=%d", i, rc)
	}
	ptrValue := *(*uintptr)(unsafe.Pointer(ppValue))
	if ptrValue == 0 {
		// No value available for this column (e.g. an absent OLD/NEW slot).
		return nil, nil
	}
	var src any
	switch sqlite3.Xsqlite3_value_type(d.tls, ptrValue) {
	case sqlite3.SQLITE_INTEGER:
		src = int64(sqlite3.Xsqlite3_value_int64(d.tls, ptrValue))
	case sqlite3.SQLITE_FLOAT:
		src = float64(sqlite3.Xsqlite3_value_double(d.tls, ptrValue))
	case sqlite3.SQLITE_BLOB:
		// Content accessor before value_bytes (documented-safe order).
		blobPtr := sqlite3.Xsqlite3_value_blob(d.tls, ptrValue)
		size := sqlite3.Xsqlite3_value_bytes(d.tls, ptrValue)

		// An empty BLOB is an empty, non-nil slice (nil would read as NULL).
		v := make([]byte, size)
		if size != 0 {
			if blobPtr == 0 {
				return nil, fmt.Errorf("sqlite: preupdate value(col=%d): out of memory reading BLOB", i)
			}
			copy(v, (*libc.RawMem)(unsafe.Pointer(blobPtr))[:size:size])
		}
		src = v
	case sqlite3.SQLITE_TEXT:
		// Length-explicit read (text accessor first) so embedded NUL bytes
		// survive; libc.GoString would truncate at the first NUL.
		textPtr := sqlite3.Xsqlite3_value_text(d.tls, ptrValue)
		n := sqlite3.Xsqlite3_value_bytes(d.tls, ptrValue)
		if n == 0 {
			src = ""
		} else {
			buf := make([]byte, n)
			copy(buf, (*libc.RawMem)(unsafe.Pointer(textPtr))[:n:n])
			src = string(buf)
		}
	case sqlite3.SQLITE_NULL:
		src = nil
	}
	return src, nil
}

func preUpdateHookTrampoline(tls *libc.TLS, handle uintptr, pCsr uintptr, op int32, zDb uintptr, pTab uintptr, iKey1 int64, iKey2 int64) {
	xPreUpdateHandlers.mu.RLock()
	var st preUpdateState
	if p := xPreUpdateHandlers.m[handle]; p != nil {
		st = *p
	}
	xPreUpdateHandlers.mu.RUnlock()

	if st.sessArg != 0 && st.sessFn != 0 {
		cabi.AsFunc[func(*libc.TLS, uintptr, uintptr, int32, uintptr, uintptr, int64, int64)](st.sessFn)(tls, st.sessArg, pCsr, op, zDb, pTab, iKey1, iKey2)
	}
	xPreUpdateHandler := st.fn
	if xPreUpdateHandler == nil {
		return
	}
	data := SQLitePreUpdateData{
		tls:          tls,
		pCsr:         pCsr,
		Op:           op,
		DatabaseName: libc.GoString(zDb),
		TableName:    libc.GoString(pTab),
		OldRowID:     iKey1,
		NewRowID:     iKey2,
	}
	xPreUpdateHandler(data)
}

func commitHookTrampoline(tls *libc.TLS, handle uintptr) int32 {
	xCommitHandlers.mu.RLock()
	xCommitHandler := xCommitHandlers.m[handle]
	xCommitHandlers.mu.RUnlock()

	if xCommitHandler == nil {
		return 0
	}

	return xCommitHandler()
}

func rollbackHookTrampoline(tls *libc.TLS, handle uintptr) {
	xRollbackHandlers.mu.RLock()
	xRollbackHandler := xRollbackHandlers.m[handle]
	xRollbackHandlers.mu.RUnlock()

	if xRollbackHandler == nil {
		return
	}

	xRollbackHandler()
}
