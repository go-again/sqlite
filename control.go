package sqlite // import "gosqlite.org"

import (
	"fmt"
	"sync"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// This file exposes two per-connection control knobs: a progress handler
// (a periodic callback that can interrupt long-running statements) and
// sqlite3_db_config, which reaches connection flags — notably the security
// flags DEFENSIVE / TRUSTED_SCHEMA / WRITABLE_SCHEMA — that have no PRAGMA.

// ProgressHandler is invoked roughly every N virtual-machine instructions
// during a long-running statement (see [Conn.SetProgressHandler]). Returning
// true interrupts the statement, which then fails with SQLITE_INTERRUPT.
type ProgressHandler func() bool

// userProgress is a handler installed with [Conn.SetProgressHandler] and the
// VM-instruction interval it asked for.
type userProgress struct {
	n int
	h ProgressHandler
}

var xProgressHandlers = struct {
	mu sync.RWMutex
	m  map[uintptr]userProgress
}{m: make(map[uintptr]userProgress)}

// cancelProgressInterval is how often, in VM instructions, a call with a
// cancelable context checks whether that context is done when no user
// progress handler is installed.
const cancelProgressInterval = 1000

// SetProgressHandler installs handler, called every n VM instructions while a
// statement runs — useful for progress reporting and cooperative cancellation
// (return true to interrupt). Pass n<=0 or a nil handler to remove it. This
// complements [Conn.IsInterrupted], which polls rather than calls back.
//
// The connection's single SQLite progress-handler slot is shared with the
// driver, which uses it to stop a statement whose context is canceled before
// the statement's VM starts — a moment where SQLite would discard an
// interrupt. With a handler installed that check runs on the handler's own
// interval, and handler is called exactly as before; context cancellation
// stops the statement without calling it.
//
// https://sqlite.org/c3ref/progress_handler.html
func (c *Conn) SetProgressHandler(n int, handler ProgressHandler) {
	if c.closed() {
		return
	}
	xProgressHandlers.mu.Lock()
	if handler == nil || n <= 0 {
		delete(xProgressHandlers.m, c.db)
	} else {
		xProgressHandlers.m[c.db] = userProgress{n: n, h: handler}
	}
	xProgressHandlers.mu.Unlock()
	c.installProgress()
}

// installProgress points the connection's progress-handler slot at
// progressTrampoline on the right interval: the user's, if a handler is set;
// cancelProgressInterval while a cancelable call is in progress; otherwise it
// clears the slot so statements pay nothing.
func (c *conn) installProgress() {
	xProgressHandlers.mu.RLock()
	up, user := xProgressHandlers.m[c.db]
	xProgressHandlers.mu.RUnlock()
	switch {
	case user:
		sqlite3.Xsqlite3_progress_handler(c.tls, c.db, int32(up.n), cFuncPointer(progressTrampoline), c.db)
	case c.cancelDepth > 0:
		sqlite3.Xsqlite3_progress_handler(c.tls, c.db, cancelProgressInterval, cFuncPointer(progressTrampoline), c.db)
	default:
		sqlite3.Xsqlite3_progress_handler(c.tls, c.db, 0, 0, 0)
	}
}

// armCancelProgress / disarmCancelProgress bracket a call with a cancelable
// context (see interruptOnDone); calls nest, so they count.
func (c *conn) armCancelProgress() {
	c.cancelDepth++
	if c.cancelDepth == 1 {
		c.installProgress()
	}
}

func (c *conn) disarmCancelProgress() {
	c.cancelDepth--
	if c.cancelDepth == 0 {
		c.installProgress()
	}
}

// progressTrampoline matches sqlite3_progress_handler's callback:
// int (*)(void *pArg). It stops the statement once the context of the call in
// progress is canceled, and otherwise calls the user's handler, if any.
func progressTrampoline(tls *libc.TLS, pArg uintptr) int32 {
	// canceled counts only while a cancelable call is in progress: a flag left
	// by a call that has returned must not stop a later statement. The
	// callback runs on the goroutine stepping the statement, which owns
	// cancelDepth.
	if v, ok := waitConns.Load(pArg); ok {
		if c := v.(*conn); c.cancelDepth > 0 && c.canceled.Load() != 0 {
			return 1
		}
	}
	xProgressHandlers.mu.RLock()
	up, ok := xProgressHandlers.m[pArg]
	xProgressHandlers.mu.RUnlock()
	if ok && up.h() {
		return 1 // non-zero interrupts the statement
	}
	return 0
}

var _ func(*libc.TLS, uintptr) int32 = progressTrampoline

// DBConfigOp selects a boolean per-connection configuration flag for
// [Conn.SetDBConfig] / [Conn.QueryDBConfig]. Besides the constants below, any
// other boolean SQLITE_DBCONFIG_* op is accepted; a non-boolean op
// (MAINDBNAME, LOOKASIDE) or an unknown one is refused with an error.
type DBConfigOp int32

const (
	// DBConfigDefensive disables language features that let a corrupt or
	// hostile database file harm the application (writable_schema, PRAGMA-driven
	// schema edits, …). Reachable only here, not via PRAGMA.
	DBConfigDefensive DBConfigOp = sqlite3.SQLITE_DBCONFIG_DEFENSIVE
	// DBConfigTrustedSchema controls whether the schema may invoke non-trusted
	// extension functions; off is the hardened setting.
	DBConfigTrustedSchema DBConfigOp = sqlite3.SQLITE_DBCONFIG_TRUSTED_SCHEMA
	// DBConfigWritableSchema allows direct writes to sqlite_schema.
	DBConfigWritableSchema DBConfigOp = sqlite3.SQLITE_DBCONFIG_WRITABLE_SCHEMA
	// DBConfigResetDatabase, when enabled then VACUUMed then disabled, resets a
	// database to empty.
	DBConfigResetDatabase DBConfigOp = sqlite3.SQLITE_DBCONFIG_RESET_DATABASE
	// DBConfigForeignKeys toggles foreign-key enforcement (same effect as
	// PRAGMA foreign_keys).
	DBConfigForeignKeys DBConfigOp = sqlite3.SQLITE_DBCONFIG_ENABLE_FKEY
	// DBConfigTriggers toggles trigger execution.
	DBConfigTriggers DBConfigOp = sqlite3.SQLITE_DBCONFIG_ENABLE_TRIGGER
	// DBConfigViews toggles view usage.
	DBConfigViews DBConfigOp = sqlite3.SQLITE_DBCONFIG_ENABLE_VIEW
	// DBConfigNoCkptOnClose suppresses the checkpoint that normally runs when
	// the last connection to a WAL database closes.
	DBConfigNoCkptOnClose DBConfigOp = sqlite3.SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE
	// DBConfigReverseScanOrder reverses the order of unordered scans (a fuzzing
	// / robustness aid).
	DBConfigReverseScanOrder DBConfigOp = sqlite3.SQLITE_DBCONFIG_REVERSE_SCANORDER
	// DBConfigDQSDML controls the double-quoted-string-literal misfeature for
	// DML; off rejects "string" where 'string' was meant.
	DBConfigDQSDML DBConfigOp = sqlite3.SQLITE_DBCONFIG_DQS_DML
	// DBConfigDQSDDL is DBConfigDQSDML for DDL statements.
	DBConfigDQSDDL DBConfigOp = sqlite3.SQLITE_DBCONFIG_DQS_DDL
)

// SetDBConfig sets a boolean connection flag and returns its resulting value.
// These flags — especially the security ones (DEFENSIVE, TRUSTED_SCHEMA,
// WRITABLE_SCHEMA) — are reachable only through sqlite3_db_config, not PRAGMA.
//
// https://sqlite.org/c3ref/db_config.html
func (c *Conn) SetDBConfig(op DBConfigOp, enable bool) (bool, error) {
	if c.closed() {
		return false, errConnClosed
	}
	return c.dbConfigBool(op, libc.Bool32(enable))
}

// QueryDBConfig returns the current value of a boolean connection flag without
// changing it.
func (c *Conn) QueryDBConfig(op DBConfigOp) (bool, error) {
	if c.closed() {
		return false, errConnClosed
	}
	return c.dbConfigBool(op, -1)
}

// boolDBConfigOps are the sqlite3_db_config ops whose variadic tail is
// (int onoff, int *out). The others take other arguments: MAINDBNAME a char*
// and LOOKASIDE a void* and two ints, which would have SQLite read onoff as a
// pointer and crash, and FP_DIGITS a digit count, for which on/off is no
// valid value.
var boolDBConfigOps = map[DBConfigOp]bool{
	sqlite3.SQLITE_DBCONFIG_ENABLE_FKEY:           true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_TRIGGER:        true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_FTS3_TOKENIZER: true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_LOAD_EXTENSION: true,
	sqlite3.SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE:      true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_QPSG:           true,
	sqlite3.SQLITE_DBCONFIG_TRIGGER_EQP:           true,
	sqlite3.SQLITE_DBCONFIG_RESET_DATABASE:        true,
	sqlite3.SQLITE_DBCONFIG_DEFENSIVE:             true,
	sqlite3.SQLITE_DBCONFIG_WRITABLE_SCHEMA:       true,
	sqlite3.SQLITE_DBCONFIG_LEGACY_ALTER_TABLE:    true,
	sqlite3.SQLITE_DBCONFIG_DQS_DML:               true,
	sqlite3.SQLITE_DBCONFIG_DQS_DDL:               true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_VIEW:           true,
	sqlite3.SQLITE_DBCONFIG_LEGACY_FILE_FORMAT:    true,
	sqlite3.SQLITE_DBCONFIG_TRUSTED_SCHEMA:        true,
	sqlite3.SQLITE_DBCONFIG_STMT_SCANSTATUS:       true,
	sqlite3.SQLITE_DBCONFIG_REVERSE_SCANORDER:     true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_ATTACH_CREATE:  true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_ATTACH_WRITE:   true,
	sqlite3.SQLITE_DBCONFIG_ENABLE_COMMENTS:       true,
}

// dbConfigBool calls sqlite3_db_config(db, op, onoff, &out). The variadic
// (int onoff, int *out) tail is passed via a va_list built in C scratch
// memory; onoff = -1 queries without changing.
func (c *Conn) dbConfigBool(op DBConfigOp, onoff int32) (bool, error) {
	if !boolDBConfigOps[op] {
		return false, fmt.Errorf("sqlite: DBConfig(op=%d): not a boolean db_config op", op)
	}
	pOut := c.tls.Alloc(4)
	defer c.tls.Free(4)
	*(*int32)(unsafe.Pointer(pOut)) = 0

	va := c.tls.Alloc(16) // two 8-byte va_list slots: onoff, pOut
	defer c.tls.Free(16)
	libc.VaList(va, onoff, pOut)

	rc := sqlite3.Xsqlite3_db_config(c.tls, c.db, int32(op), va)
	if rc != sqlite3.SQLITE_OK {
		return false, fmt.Errorf("sqlite: DBConfig(op=%d): %w", op, c.errstr(rc))
	}
	return *(*int32)(unsafe.Pointer(pOut)) != 0, nil
}

// CacheFlush flushes any dirty pages in this connection's page cache to disk
// without committing the open transaction, bounding the dirty-page footprint
// mid-transaction (useful in long bulk-load transactions). There is no PRAGMA
// equivalent. It is an error to call this while another connection holds a lock
// that would block the writes.
//
// https://sqlite.org/c3ref/db_cacheflush.html
func (c *Conn) CacheFlush() error {
	if c.closed() {
		return errConnClosed
	}
	if rc := sqlite3.Xsqlite3_db_cacheflush(c.tls, c.db); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("sqlite: CacheFlush: %w", c.errstr(rc))
	}
	return nil
}
