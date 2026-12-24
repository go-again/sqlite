package sqlite // import "gosqlite.org"

import (
	"fmt"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// A Go callback that panics while SQLite is calling it must not unwind into
// the transpiled C. The frames the panic would skip hold the connection's
// mutex and half-finished statement state, so the process dies, or, when
// something up the stack recovers, the connection deadlocks on its next use.
// The trampolines therefore recover a panic at the boundary and report it the
// way the callback reports an error, failing the statement that ran it.

// callbackPanicError is the error a recovered callback panic becomes.
func callbackPanicError(where string, v any) error {
	return fmt.Errorf("sqlite: panic in %s: %v", where, v)
}

// recoverResultPanic, deferred by a callback that reports through a
// sqlite3_context (a scalar or aggregate function, a vtab's xColumn), turns a
// panic into the context's error result, and sets *rc = SQLITE_ERROR when rc
// is not nil. It must be the deferred function itself, since recover only
// works there.
func recoverResultPanic(tls *libc.TLS, ctx uintptr, where string, rc *int32) {
	if v := recover(); v != nil {
		errorResultFunction(tls, ctx)(callbackPanicError(where, v))
		if rc != nil {
			*rc = sqlite3.SQLITE_ERROR
		}
	}
}

// recoverVTabPanic, deferred by a virtual-table trampoline, turns a panic into
// the table's error message and *rc = SQLITE_ERROR.
func recoverVTabPanic(tls *libc.TLS, pVtab uintptr, where string, rc *int32) {
	if v := recover(); v != nil {
		setVtabZErrMsg(tls, pVtab, callbackPanicError(where, v).Error())
		*rc = sqlite3.SQLITE_ERROR
	}
}

// recoverRC, deferred by a trampoline whose only error channel is its result
// code (an rtree geometry or query callback, an FTS5 tokenizer), turns a
// panic into *rc = SQLITE_ERROR.
func recoverRC(rc *int32) {
	if recover() != nil {
		*rc = sqlite3.SQLITE_ERROR
	}
}

// recoverAsError runs fn and returns its error, or the error a panic in it
// becomes. It is for the calls a trampoline must survive to finish its own
// cleanup (xDisconnect, xClose) or whose panic is reported later.
func recoverAsError(where string, fn func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = callbackPanicError(where, v)
		}
	}()
	return fn()
}
