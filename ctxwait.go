package sqlite // import "gosqlite.org"

import (
	"context"
	"sync"
	"time"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// This file makes the waits a call can block in — for a lock under
// busy_timeout, and (see retry) for a shared-cache lock — end once the call's
// context is done, instead of running out the full timeout. Ported from
// modernc.org/sqlite.

// waitConns maps a connection handle to its conn, so ctxBusyCallback and
// progressTrampoline find the call in progress. A connection registers on its
// first call with a context; Close removes it (see dropHookHandlers).
var waitConns sync.Map // uintptr (c.db) -> *conn

// The retry schedule of SQLite's own busy callback, sqliteDefaultBusyCallback:
// the delay before the n-th retry and the total time waited before it, in ms.
var (
	busyDelays = [...]int32{1, 2, 5, 10, 15, 20, 25, 25, 25, 50, 50, 100}
	busyTotals = [...]int32{0, 1, 3, 8, 18, 33, 53, 78, 103, 128, 178, 228}
)

// registerWaitConn records c so the C callbacks can find it.
func (c *conn) registerWaitConn() {
	if !c.waitRegistered {
		waitConns.Store(c.db, c)
		c.waitRegistered = true
	}
}

// ensureBusyHandler replaces SQLite's default busy callback, installed by
// PRAGMA busy_timeout, with ctxBusyCallback, which keeps the same schedule and
// timeout but gives up once the context of the call in progress is done.
// PRAGMA busy_timeout reinstalls the default callback each time it runs, so
// this is checked at the start of every call with a context: one pointer
// comparison when nothing changed.
//
// A handler installed with [Conn.RegisterBusyHandler] is left alone:
// sqlite3_busy_handler zeroes busyTimeout, which this checks.
func (c *conn) ensureBusyHandler() {
	db := (*sqlite3.Tsqlite3)(unsafe.Pointer(c.db))
	if h := db.FbusyHandler.FxBusyHandler; h == 0 || h == cFuncPointer(ctxBusyCallback) || db.FbusyTimeout <= 0 {
		return
	}

	// sqlite3_busy_handler clears busyTimeout, which PRAGMA busy_timeout
	// reports and ctxBusyCallback reads; keep it.
	tmout := db.FbusyTimeout
	c.registerWaitConn()
	sqlite3.Xsqlite3_busy_handler(c.tls, c.db, cFuncPointer(ctxBusyCallback), c.db)
	db.FbusyTimeout = tmout
}

// ctxBusyCallback is sqliteDefaultBusyCallback with one addition: the sleep
// ends, and the handler gives up, once the context of the call in progress is
// done. It runs on the goroutine executing the call, so reading waitCtx needs
// no lock.
func ctxBusyCallback(_ *libc.TLS, pArg uintptr, count int32) int32 {
	db := (*sqlite3.Tsqlite3)(unsafe.Pointer(pArg))
	tmout := db.FbusyTimeout
	n := int32(len(busyDelays))
	var delay, prior int32
	if count < n {
		delay, prior = busyDelays[count], busyTotals[count]
	} else {
		delay = busyDelays[n-1]
		prior = busyTotals[n-1] + delay*(count-(n-1))
	}
	if prior+delay > tmout {
		if delay = tmout - prior; delay <= 0 {
			return 0
		}
	}

	var c *conn
	var ctx context.Context
	if v, ok := waitConns.Load(pArg); ok {
		c = v.(*conn)
		ctx = c.waitCtx
	}
	d := time.Duration(delay) * time.Millisecond
	if ctx == nil || ctx.Done() == nil {
		time.Sleep(d)
		return 1
	}

	t := time.NewTimer(d)
	select {
	case <-ctx.Done():
		t.Stop()
		c.canceled.Store(1)
		return 0
	case <-t.C:
		return 1
	}
}

// settleCanceled resets canceled as a call ends, so a cancel of that call's
// context does not stop anything after it: not a later call, and — when the
// call was nested inside another on this connection, as SQL run from a Go
// function is — not the outer statement either, unless outer, the outer
// call's context, is itself done. Clearing first and checking outer second
// cannot lose the outer cancel: its context reports Err before the goroutine
// watching it sets canceled.
func (c *conn) settleCanceled(outer context.Context) {
	c.canceled.Store(0)
	if c.cancelDepth > 0 && outer != nil && outer.Err() != nil {
		c.canceled.Store(1)
	}
}

// withWaitCtx runs f with ctx as the context of the call in progress, so a
// wait for a lock in f ends once ctx is done; the outer call's context is
// restored afterwards. A failure of f once ctx is done is reported as
// ctx.Err(). Only the waits watch ctx: f is not interrupted, and a ctx without
// a deadline or cancellation changes nothing.
func (c *conn) withWaitCtx(ctx context.Context, f func() error) error {
	if ctx == nil || ctx.Done() == nil {
		return f()
	}

	prev := c.waitCtx
	c.waitCtx = ctx
	defer func() {
		c.waitCtx = prev
		// ctxBusyCallback may have set canceled for this ctx.
		c.settleCanceled(prev)
	}()

	c.ensureBusyHandler()
	if err := f(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

// ctxDone returns ctx.Err() if ctx is already done, nil otherwise.
func ctxDone(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
