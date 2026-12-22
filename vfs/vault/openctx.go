package vault

import (
	"context"
	"io"
	"sync"
	"time"
)

// internalOpenTimeout bounds the opens vault performs on its own behalf
// ([CompactLogical]'s source open, the snapshot recompressor's consolidation),
// which take no context from their caller.
const internalOpenTimeout = 5 * time.Second

// boundedOpenContext returns the context those internal opens run under.
func boundedOpenContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), internalOpenTimeout)
}

// ctxReader fails a Read once ctx is done, so a copy or decompression reading
// from it stops between chunks.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// ctxWriter fails a Write once ctx is done. Paired with ctxReader it also stops
// a decompression whose output runs far ahead of its input.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

// closerChain closes its closers in order, each once it has succeeded. A failure
// stops the chain and is returned; a later Close resumes at the closer that
// failed, matching how [sqlite.DB.Close] keeps a VFSCloser that refused to close
// so it can be retried.
type closerChain struct {
	mu      sync.Mutex
	closers []io.Closer
}

// chainClosers returns own, or — when the caller supplied a VFSCloser of its
// own — a closer that closes own and then caller, so wiring the opener's
// teardown into Config.VFSCloser does not drop the caller's.
func chainClosers(own, caller io.Closer) io.Closer {
	if caller == nil {
		return own
	}
	return &closerChain{closers: []io.Closer{own, caller}}
}

func (c *closerChain) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.closers) > 0 {
		if err := c.closers[0].Close(); err != nil {
			return err
		}
		c.closers = c.closers[1:]
	}
	return nil
}

// closeCallerCloser closes a caller-supplied Config.VFSCloser on an error return
// that happens before the opener has wired it into its own chain.
func closeCallerCloser(c io.Closer) {
	if c != nil {
		_ = c.Close()
	}
}
