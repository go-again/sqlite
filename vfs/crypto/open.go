package crypto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	sqlite "gosqlite.org"
)

// Open opens an encrypted database described by cfg, encrypting the on-disk
// file with opts. It registers a crypto VFS for opts, routes cfg through that
// VFS, and wires the VFS teardown into the returned database's Close — so a
// single defer db.Close() releases both the connection pool and the VFS, just
// like a plain [gosqlite.org.Open].
//
//	db, err := crypto.Open(ctx, sqlite.Config{Path: "app.db", Pragmas: sqlite.RecommendedPragmas()},
//		crypto.Options{Key: key}) // 32-byte Adiantum key (default cipher)
//	if err != nil { ... }
//	defer db.Close()
//
// ctx bounds the open only, as for [gosqlite.org.Open]: no deadline is added,
// and the returned handle does not keep ctx. A ctx that is already done makes
// Open return before it registers the VFS or creates the file, with an error
// matching ctx.Err(); after that, ctx governs the first connection the way
// [gosqlite.org.Open] describes.
//
// Encryption requires an on-disk database, so an in-memory cfg (Path
// [gosqlite.org.InMemory] or Mode [gosqlite.org.ModeMemory]) is rejected.
// cfg.VFS must be empty, and cfg.URIParams must not set vfs — Open sets it to
// the crypto VFS it registers. cfg is checked (see [gosqlite.org.Config.Validate])
// before Open registers anything. A cfg.VFSCloser the caller sets is kept: Open closes it on every error return,
// and the returned handle's Close closes it after the crypto VFS.
//
// Open applies PRAGMA page_size = [Options.PageSize] (4096 by default) to every
// connection unless cfg sets page_size itself, so a new database gets the page
// size the cipher is sized for, in WAL mode too (the driver applies page_size
// before journal_mode, after which a new page size no longer takes). A page_size
// cfg sets that is not Options.PageSize, read as SQLite reads it (decimal or
// 0x hexadecimal, quoted or not), or that is not a number, is refused before
// Open registers anything. An existing database keeps the page size it has.
func Open(ctx context.Context, cfg sqlite.Config, opts Options) (*sqlite.DB, error) {
	fail := func(err error) (*sqlite.DB, error) {
		if cfg.VFSCloser != nil {
			_ = cfg.VFSCloser.Close()
		}
		return nil, err
	}
	if cfg.VFS != "" {
		return fail(errors.New("crypto: Config.VFS must be empty (Open sets it to the crypto VFS)"))
	}
	// Config.Validate would refuse these two as well, but by pointing at
	// Config.VFS and Config.Mode, which can't take them here either.
	if _, ok := cfg.URIParams["vfs"]; ok {
		return fail(errors.New("crypto: Config.URIParams must not set vfs (Open sets it to the crypto VFS)"))
	}
	if cfg.Path == sqlite.InMemory || cfg.Mode == sqlite.ModeMemory || slices.Contains(cfg.URIParams["mode"], string(sqlite.ModeMemory)) {
		return fail(errors.New("crypto: encryption requires an on-disk path (refusing :memory: / mode=memory)"))
	}
	if err := cfg.Validate(); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(fmt.Errorf("crypto: open: %w", err))
	}
	pageSize := opts.PageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	pragmas, err := withPageSize(cfg.Pragmas, cfg.URIParams, pageSize)
	if err != nil {
		return fail(err)
	}
	cfg.Pragmas = pragmas
	name, fs, err := New(opts)
	if err != nil {
		return fail(err)
	}
	// sqlite.Open routes the DSN through this VFS by name and, because we set
	// VFSCloser, runs fs.Close() (unregister) after the pool drains on Close —
	// and also on its own error paths, so fs is released if Open fails.
	callerCloser := cfg.VFSCloser
	closer := chainClosers(fs, callerCloser)
	cfg.VFS = name
	cfg.VFSCloser = closer
	db, err := sqlite.Open(ctx, cfg)
	if err != nil && callerCloser != nil {
		// sqlite.Open closed the chain, but a failure to unregister fs stops it
		// before the caller's closer; retry so that one is not leaked.
		_ = closer.Close()
	}
	return db, err
}

// withPageSize returns p with page_size = pageSize added to its Extra pragmas,
// unless p or uriParams already set page_size, in which case it must be
// pageSize. A bare page_size, which only reads it, does not count. The
// caller's Extra map is not modified.
func withPageSize(p sqlite.Pragmas, uriParams url.Values, pageSize int) (sqlite.Pragmas, error) {
	// A key may be schema-qualified (main.page_size); a _pragma value is
	// written page_size(N) or page_size=N.
	check := func(name, value string) (bool, error) {
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "page_size" && name != "main.page_size" {
			return false, nil
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return false, nil
		}
		n, ok := pragmaInt(value)
		if !ok {
			return true, fmt.Errorf("crypto: page_size %q is not a number; leave it out, Open sets Options.PageSize", value)
		}
		if n != int64(pageSize) {
			return true, fmt.Errorf("crypto: page_size %d contradicts Options.PageSize %d; set Options.PageSize to the page size you want", n, pageSize)
		}
		return true, nil
	}
	set := false
	for k, v := range p.Extra {
		found, err := check(k, v)
		if err != nil {
			return p, err
		}
		set = set || found
	}
	for _, v := range uriParams["_pragma"] {
		name, value, ok := strings.Cut(v, "(")
		if ok {
			value = strings.TrimSuffix(strings.TrimSpace(value), ")")
		} else {
			name, value, _ = strings.Cut(v, "=")
		}
		found, err := check(name, value)
		if err != nil {
			return p, err
		}
		set = set || found
	}
	if set {
		return p, nil
	}
	extra := make(map[string]string, len(p.Extra)+1)
	maps.Copy(extra, p.Extra)
	extra["page_size"] = strconv.Itoa(pageSize)
	p.Extra = extra
	return p, nil
}

// pragmaInt reads a pragma's integer value as SQLite does: decimal or 0x
// hexadecimal, optionally signed, and optionally quoted as a string or an
// identifier ('8192', "8192", [8192], `8192`).
func pragmaInt(v string) (int64, bool) {
	if len(v) >= 2 {
		switch q := v[0]; {
		case (q == '\'' || q == '"' || q == '`') && v[len(v)-1] == q,
			q == '[' && v[len(v)-1] == ']':
			v = strings.TrimSpace(v[1 : len(v)-1])
		}
	}
	neg := false
	switch {
	case strings.HasPrefix(v, "-"):
		neg, v = true, v[1:]
	case strings.HasPrefix(v, "+"):
		v = v[1:]
	}
	base := 10
	if len(v) > 2 && v[0] == '0' && (v[1] == 'x' || v[1] == 'X') {
		base, v = 16, v[2:]
	}
	if v == "" || strings.ContainsAny(v[:1], "+-") {
		return 0, false
	}
	n, err := strconv.ParseInt(v, base, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

// closerChain closes its closers in order, each once it has succeeded. A failure
// stops the chain and is returned; a later Close resumes at the closer that
// failed, matching how [gosqlite.org.DB.Close] keeps a VFSCloser that refused to
// close so it can be retried.
type closerChain struct {
	mu      sync.Mutex
	closers []io.Closer
}

// chainClosers returns own, or — when the caller supplied a VFSCloser of its
// own — a closer that closes own and then caller, so wiring the opener's VFS
// into Config.VFSCloser does not drop the caller's.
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
