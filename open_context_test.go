package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite "gosqlite.org"
)

// countingCloser records how many times Close ran, standing in for a
// caller-supplied Config.VFSCloser.
type countingCloser struct{ n int }

func (c *countingCloser) Close() error { c.n++; return nil }

// stackContext is live until it is consulted from inside a function whose name
// ends in target, and done (with context.Canceled) from then on. It ends a
// context at an exact point of an open — "the first time X checks it" — without
// depending on how many checks come before.
type stackContext struct {
	target string

	mu      sync.Mutex
	flipped bool
	done    chan struct{}
}

func newStackContext(target string) *stackContext {
	return &stackContext{target: target, done: make(chan struct{})}
}

func (c *stackContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *stackContext) Value(any) any               { return nil }
func (c *stackContext) Done() <-chan struct{}       { return c.done }

func (c *stackContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.flipped && calledFrom(c.target) {
		c.flipped = true
		close(c.done)
	}
	if c.flipped {
		return context.Canceled
	}
	return nil
}

func (c *stackContext) Flipped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flipped
}

func calledFrom(target string) bool {
	pc := make([]uintptr, 128)
	frames := runtime.CallersFrames(pc[:runtime.Callers(3, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, target) {
			return true
		}
		if !more {
			return false
		}
	}
}

// TestOpenDoneContext: a context that is already done makes Open return before
// it creates anything, with an error matching ctx.Err(), and the caller's
// VFSCloser is still closed.
func TestOpenDoneContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"canceled", cancelled, context.Canceled},
		{"deadline", expired, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			c := &countingCloser{}
			db, err := sqlite.Open(tc.ctx, sqlite.Config{Path: path, Pragmas: sqlite.RecommendedPragmas(), VFSCloser: c})
			if err == nil {
				db.Close()
				t.Fatal("Open succeeded under a done context")
			}
			if !errors.Is(err, tc.want) || !errors.Is(err, tc.ctx.Err()) {
				t.Fatalf("err = %v, want one matching %v", err, tc.want)
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times, want 1", c.n)
			}
		})
	}
}

// TestOpenFirstConnectionUnderContext: ctx still governs the open after Open's
// own up-front check. Here it ends exactly when the first connection is being
// made (the connector consults it before SQLite opens the file); the error comes
// from the first connection and matches context.Canceled, nothing is created,
// and the caller's VFSCloser is closed.
func TestOpenFirstConnectionUnderContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	c := &countingCloser{}
	ctx := newStackContext(".(*connector).Connect")
	db, err := sqlite.Open(ctx, sqlite.Config{Path: path, VFSCloser: c})
	if err == nil {
		db.Close()
		t.Fatal("Open succeeded under a context that ended at the first connection")
	}
	if !ctx.Flipped() {
		t.Fatal("the first connection never consulted the open's context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want one matching context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "first connection") {
		t.Fatalf("err = %v, want the first-connection error", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
	}
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times, want 1", c.n)
	}
}

// TestOpenRequiresPathClosesVFSCloser: Open owns cfg.VFSCloser from the call,
// so even the missing-path rejection closes it.
func TestOpenRequiresPathClosesVFSCloser(t *testing.T) {
	c := &countingCloser{}
	if _, err := sqlite.Open(context.Background(), sqlite.Config{VFSCloser: c}); err == nil {
		t.Fatal("Open accepted an empty Path")
	}
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times, want 1", c.n)
	}
}

// TestOpenContextNotRetained: ctx bounds the open only. Cancelling it after a
// successful Open leaves the handle fully usable, including connections the
// pool opens afterwards.
func TestOpenContextNotRetained(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	db, err := sqlite.Open(ctx, sqlite.Config{Path: filepath.Join(t.TempDir(), "x.db"), Pragmas: sqlite.RecommendedPragmas()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cancel()

	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("exec after cancel: %v", err)
	}
	// Hold several connections at once so the pool must open new ones after
	// the cancellation.
	bg := context.Background()
	var conns []interface{ Close() error }
	for range 3 {
		sc, err := db.Conn(bg)
		if err != nil {
			t.Fatalf("new conn after cancel: %v", err)
		}
		var n int
		if err := sc.QueryRowContext(bg, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("query on new conn after cancel: n=%d err=%v", n, err)
		}
		conns = append(conns, sc)
	}
	for _, sc := range conns {
		sc.Close()
	}
}
