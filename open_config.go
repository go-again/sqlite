package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// DB wraps *sql.DB so the caller can `defer db.Close()` without
// thinking about VFS lifecycle. Embedded *sql.DB means every
// database/sql method works unchanged:
//
//	db, err := sqlite.Open(ctx, sqlite.Config{Path: "x.db"})
//	if err != nil { ... }
//	defer db.Close()
//
//	rows, err := db.Query("SELECT ...")  // *sql.DB methods
type DB struct {
	*sql.DB
	closer *dbCloser
}

// dbCloser is the state [DB.Close] needs. It sits behind a pointer because
// callers copy a DB by value: every copy closes the same pool, so they must
// share one lock and one VFS closer.
type dbCloser struct {
	mu  sync.Mutex
	vfs io.Closer // from Config.VFSCloser; nil once closed, or if there is none
}

// shortcutOpenTimeout bounds the open done by the context-free shortcut
// openers ([OpenInMemory], [OpenWAL], [OpenReadOnly], [OpenShared]).
const shortcutOpenTimeout = 5 * time.Second

// openBounded is [Open] under a [shortcutOpenTimeout] deadline, for the
// shortcut openers that take no context.
func openBounded(cfg Config) (*DB, error) {
	ctx, cancel := context.WithTimeout(context.Background(), shortcutOpenTimeout)
	defer cancel()
	return Open(ctx, cfg)
}

// Open is the modern Go-typed entry point. It builds a DSN that
// carries every requested PRAGMA as a `_pragma=` URL flag (so the
// driver applies them at connection open, on every connection in the
// pool — not just the one [database/sql] happens to dispatch the first
// Exec to), opens the underlying *sql.DB, eagerly Pings to surface
// any PRAGMA error as an Open error, and returns a wrapper whose Close
// also runs any [Config.VFSCloser].
//
//	db, err := sqlite.Open(ctx, sqlite.Config{Path: "app.db", Pragmas: sqlite.RecommendedPragmas()})
//	if err != nil { ... }
//	defer db.Close()
//
// ctx bounds the open and nothing after it: Open adds no deadline of its own,
// and the returned *DB never sees ctx, so canceling it once Open has returned
// has no effect. A ctx that is already done makes Open return before it
// creates anything, with an error matching ctx.Err(). Otherwise ctx is checked
// again before the first connection is made, and the ping that confirms that
// connection runs under it; an error caused by ctx matches ctx.Err() with
// [errors.Is]. The connection open itself — SQLite opening the file and
// applying the PRAGMAs — is a blocking call that ctx cannot interrupt once it
// has started.
//
// Open owns cfg.VFSCloser from the moment it is called: it closes it on every
// error return, and the returned *DB closes it on Close. Lifecycle: a single
// defer db.Close() is sufficient — closing drains the *sql.DB pool first, then
// closes any Config.VFSCloser.
//
// Open does not replace `sql.Open("sqlite", dsn)`; both work. Open(ctx, Config)
// is the recommended path; the DSN form is what BuildDSN produces, exposed for
// callers integrating with code that already speaks DSN.
func Open(ctx context.Context, cfg Config) (*DB, error) {
	fail := func(err error) (*DB, error) {
		if cfg.VFSCloser != nil {
			_ = cfg.VFSCloser.Close()
		}
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(fmt.Errorf("sqlite: open: %w", err))
	}

	dsn := buildDSN(cfg, cfg.VFS)

	sqlDB, err := sql.Open(DriverName, dsn)
	if err != nil {
		return fail(fmt.Errorf("sqlite: sql.Open: %w", err))
	}

	if cfg.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}

	// Force an initial connection so a bad PRAGMA value (which would
	// otherwise be deferred to the first lazy connect) surfaces as an
	// Open error instead of a confusing first-query error later.
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		// A ctx that ended mid-open can surface as the driver's own error
		// (an interrupted statement, say); keep it matchable as ctx.Err().
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
		return fail(fmt.Errorf("sqlite: open first connection: %w", err))
	}

	return &DB{DB: sqlDB, closer: &dbCloser{vfs: cfg.VFSCloser}}, nil
}

// OpenInMemory is the shortest path to a private in-memory database:
// equivalent to [Open] with Config{Path: [InMemory]} under a 5-second
// deadline. Convenient for tests, REPLs, and scratch usage that doesn't
// need PRAGMAs or pool tuning.
//
//	db, err := sqlite.OpenInMemory()
//	defer db.Close()
//
// NOT safe for a connection pool: each pooled connection gets its OWN
// private empty database, so a write made through one connection is invisible
// to the next, and pool-borrowing helpers (e.g. [gosqlite.org/blobstore])
// silently lose data. For an in-memory database shared across connections,
// use [OpenShared] — or pin the pool with SetMaxOpenConns(1).
func OpenInMemory() (*DB, error) {
	return openBounded(Config{Path: InMemory})
}

// OpenWAL opens a file-backed database with the [RecommendedPragmas]
// preset — WAL journaling, 5-second busy timeout, foreign keys
// enforced. Equivalent to [Open] under a 5-second deadline:
//
//	sqlite.Open(ctx, sqlite.Config{Path: path, Pragmas: sqlite.RecommendedPragmas()})
//
// Most production applications want exactly this. Tune the pool size
// or other PRAGMAs by reaching for the full [Open]/[Config] form.
func OpenWAL(path string) (*DB, error) {
	return openBounded(Config{Path: path, Pragmas: RecommendedPragmas()})
}

// OpenReadOnly opens an existing file-backed database in read-only
// mode. Refuses to create the file if missing — matches SQLite's
// `mode=ro`. Equivalent to [Open] under a 5-second deadline:
//
//	sqlite.Open(ctx, sqlite.Config{Path: path, Mode: sqlite.ModeReadOnly})
//
// Typical use: opening a shipped seed database or a read replica
// without risking accidental writes.
func OpenReadOnly(path string) (*DB, error) {
	return openBounded(Config{Path: path, Mode: ModeReadOnly})
}

// OpenShared opens (or creates) a named in-memory database that
// every connection in the same process pointing at the same name
// shares. Equivalent to [Open] under a 5-second deadline:
//
//	sqlite.Open(ctx, sqlite.Config{Path: name, Mode: sqlite.ModeMemory, Cache: sqlite.CacheShared})
//
// Unlike [OpenInMemory] / [InMemory] (which gives each conn its own
// private store), OpenShared lets multiple *sql.DB handles see the
// same in-memory rows — the standard SQLite recipe for multi-conn
// in-memory tests. Opening the same name again, from any goroutine,
// attaches to the same store while it exists.
//
// The store lives only while at least one connection to it is open:
// once the last one closes — the *DB is closed, or the pool closes its
// idle connections (SetMaxIdleConns(0), SetConnMaxIdleTime,
// SetConnMaxLifetime) — its contents are gone. Keep the *DB open, and
// hold a connection (a *sql.Conn) if the pool may close its idle ones.
//
// For snapshot isolation or richer semantics, use the
// [gosqlite.org/vfs/mvcc] or
// [gosqlite.org/vfs/memdb] sub-packages.
func OpenShared(name string) (*DB, error) {
	return openBounded(Config{Path: name, Mode: ModeMemory, Cache: CacheShared})
}

// Close drains the *sql.DB pool and then closes any [Config.VFSCloser]
// (a VFS-providing package's teardown). Order matters: pool first, VFS
// second. Idempotent once it has succeeded, and safe for concurrent use, also
// through copies of a DB that [Open] returned: they share one pool and one
// VFS, and each Close waits for a teardown already in progress. A later call
// that needs a connection returns database/sql's own error, "sql: database is
// closed".
//
// database/sql's Close does not wait for connections still in use — a held
// *sql.Conn, an open Rows or Tx — so while one is, the VFS is still in use
// and refuses to close (an error wrapping gosqlite.org/vfs.ErrInUse). Close
// then reports that error and keeps the VFS: finish with those connections
// and call Close again to release it.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	c := d.closer
	if c == nil {
		// A DB the caller built around a pool of their own.
		c = &dbCloser{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	if d.DB != nil {
		if err := d.DB.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlite: close *sql.DB: %w", err))
		}
	}
	if c.vfs != nil {
		if err := c.vfs.Close(); err != nil {
			// Keep it, so a later Close can retry once the VFS is free.
			errs = append(errs, fmt.Errorf("sqlite: close VFS: %w", err))
		} else {
			c.vfs = nil
		}
	}
	return errors.Join(errs...)
}

// PinConn borrows a single connection from the pool and returns the
// underlying *Conn together with a release func that returns it to the
// pool. The *Conn stays valid until release is called; do not use it
// afterward, and close any [Blob] (or other connection-scoped handle)
// opened on it BEFORE calling release.
//
// It removes the db.Conn + (*sql.Conn).Raw + type-assert boilerplate that
// every connection-scoped feature otherwise repeats — [Conn.OpenBlob], the
// SESSION/changeset extension, per-connection hooks, backup, serialize:
//
//	c, release, err := db.PinConn(ctx)
//	if err != nil { return err }
//	defer release()
//	blob, err := c.OpenBlob("main", "docs", "body", rowid, true)
//	// ... use blob, then blob.Close() before release runs ...
//
// Each pinned conn occupies one pool slot for its lifetime, so release
// promptly; holding more than [sql.DB.SetMaxOpenConns] at once deadlocks.
// For bulk byte-stream storage that manages this for you, see
// [gosqlite.org/blobstore].
func (d *DB) PinConn(ctx context.Context) (c *Conn, release func() error, err error) {
	sc, err := d.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := sc.Raw(func(driverConn any) error {
		cc, ok := AsConn(driverConn)
		if !ok {
			return fmt.Errorf("sqlite: PinConn: unexpected driver conn %T", driverConn)
		}
		c = cc
		return nil
	}); err != nil {
		_ = sc.Close()
		return nil, nil, err
	}
	return c, sc.Close, nil
}

// IncrementalVacuum reclaims up to pages free pages from the database file,
// returning that space to the OS. Pass 0 to reclaim every free page. It is
// only effective when the database is in incremental auto_vacuum mode (open
// with Config.Pragmas.AutoVacuum = [AutoVacuumIncremental], or convert an
// existing database with [DB.SetAutoVacuum]); in any other mode it is a
// harmless no-op.
func (d *DB) IncrementalVacuum(ctx context.Context, pages int) error {
	stmt := "PRAGMA incremental_vacuum"
	if pages > 0 {
		stmt = fmt.Sprintf("PRAGMA incremental_vacuum(%d)", pages)
	}
	if _, err := d.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("sqlite: incremental_vacuum: %w", err)
	}
	return nil
}

// SetAutoVacuum changes the auto_vacuum mode of an EXISTING database and
// rewrites it with VACUUM so the new mode takes effect — the heavyweight
// conversion SQLite requires once a database has content. For a brand-new
// database prefer Config.Pragmas.AutoVacuum, which fixes the mode at creation
// with no VACUUM. mode must be [AutoVacuumNone], [AutoVacuumFull], or
// [AutoVacuumIncremental].
//
// The pragma and the VACUUM run on one pinned connection (the pending mode is
// connection-local until VACUUM persists it to the file header). VACUUM
// rewrites the whole database under an exclusive lock — call it deliberately
// as a maintenance step, never on every open.
func (d *DB) SetAutoVacuum(ctx context.Context, mode AutoVacuumMode) error {
	switch mode {
	case AutoVacuumNone, AutoVacuumFull, AutoVacuumIncremental:
	default:
		return fmt.Errorf("sqlite: SetAutoVacuum: invalid mode %q", mode)
	}
	sc, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer sc.Close()
	if _, err := sc.ExecContext(ctx, "PRAGMA auto_vacuum = "+string(mode)); err != nil {
		return fmt.Errorf("sqlite: SetAutoVacuum: %w", err)
	}
	if _, err := sc.ExecContext(ctx, "VACUUM"); err != nil {
		return fmt.Errorf("sqlite: SetAutoVacuum: VACUUM: %w", err)
	}
	return nil
}

// BuildDSN renders the full DSN that Open would build for the given
// Config, including every requested PRAGMA as a `_pragma=` URL flag and
// [Config.URIParams] as written (BuildDSN does not check them; Open does).
// Exposed for callers that need the string form (e.g. wiring into a
// third-party tool that only accepts DSN strings):
//
//	dsn := sqlite.BuildDSN(cfg)
//	db, _ := sql.Open("sqlite", dsn)
//
// New code should prefer [Open] — it Pings to surface PRAGMA errors
// eagerly and bundles the [Config.VFSCloser] lifecycle. BuildDSN exists
// for the integration case.
//
// VFS teardown is NOT wired here — this is pure DSN rendering. Use [Open]
// if you set [Config.VFSCloser]; only it bundles that into db.Close().
func BuildDSN(cfg Config) string {
	return buildDSN(cfg, cfg.VFS)
}

// ApplyPragmas runs each requested PRAGMA against the given pool via
// *sql.DB.Exec. Exposed for callers who already have a `sql.Open(dsn)`-
// opened pool and want the typed PRAGMA surface without rebuilding the
// DSN:
//
//	db, _ := sql.Open("sqlite", "file:x.db")
//	sqlite.ApplyPragmas(db, sqlite.RecommendedPragmas())
//
// CAVEAT: this path is best-effort for per-connection PRAGMAs
// (busy_timeout, foreign_keys, cache_size, temp_store, synchronous):
// [database/sql] picks any idle connection per Exec, so the setting
// only sticks on whichever conn the Exec hit. For pool-wide
// correctness, use [Open] — it encodes every PRAGMA into the DSN so
// the driver applies them at each connection open. ApplyPragmas is
// safe for journal_mode (DB-file attribute, propagates) and for users
// running with MaxOpenConns=1.
//
// Iteration order is deterministic: declared fields first, then Extra
// keys in sorted order.
func ApplyPragmas(db *sql.DB, p Pragmas) error {
	if err := p.Validate(); err != nil {
		return err
	}
	for _, stmt := range pragmaStatements(p) {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("sqlite: %s: %w", stmt, err)
		}
	}
	return nil
}

// buildDSN renders the canonical DSN: `file:<escaped-path>?<query>`.
// Query carries mode=, vfs=, and one `_pragma=` per requested PRAGMA
// (declared fields, then Extra keys in sorted order).
//
// Path escaping handles `?`, `&`, `#`, space, and `%`. SQLite's URI
// parser percent-decodes the path before opening the file, so the
// round-trip is transparent. The `:memory:` magic path is preserved
// verbatim (colons are URI-safe in the path component).
//
// Mode rendering is skipped for the `:memory:` magic path: the legacy
// form is already in-memory, and appending `?mode=memory` produces
// the malformed `file::memory:?mode=memory`.
func buildDSN(cfg Config, vfsName string) string {
	var b strings.Builder
	b.WriteString("file:")
	b.WriteString(escapeDSNPath(cfg.Path))

	q := url.Values{}
	if cfg.Mode != "" && cfg.Path != InMemory {
		q.Set("mode", string(cfg.Mode))
	}
	if cfg.Cache != "" {
		q.Set("cache", string(cfg.Cache))
	}
	if vfsName != "" {
		q.Set("vfs", vfsName)
	}
	if cfg.TxLock != "" {
		q.Set("_txlock", cfg.TxLock)
	}
	for _, p := range pragmaURLValues(cfg.Pragmas) {
		q.Add("_pragma", p)
	}
	for k, vs := range cfg.URIParams {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	if len(q) > 0 {
		b.WriteString("?")
		// Encode writes a space as "+", which the driver's own parameters
		// decode but SQLite's (modeof, vfs, …) do not; "%20" reads as a space
		// to both. A literal "+" is already "%2B", so every "+" here is a space.
		b.WriteString(strings.ReplaceAll(q.Encode(), "+", "%20"))
	}
	return b.String()
}

// fieldURIParams maps each URI parameter Config renders from a field of its
// own to that field's name.
var fieldURIParams = map[string]string{
	"mode":     "Mode",
	"cache":    "Cache",
	"vfs":      "VFS",
	FlagTxLock: "TxLock",
}

// Validate reports the errors [Open] reports for c before it opens anything:
// a missing Path, an invalid pragma (see [Pragmas.Validate]), and a
// [Config.URIParams] entry Open rejects. Code that renders c with [BuildDSN]
// instead of opening it through Open can call Validate first to get the same
// checks.
func (c Config) Validate() error {
	if c.Path == "" {
		return errors.New("sqlite: Config.Path is required")
	}
	if err := c.Pragmas.Validate(); err != nil {
		return err
	}
	return checkURIParams(c.URIParams, c.Pragmas)
}

// checkURIParams rejects a [Config.URIParams] key that a Config field renders,
// a key SQLite would read as a different one, and a setting made twice, so
// each has one source: a pragma set by pragmas and params, or twice within
// params; any other key with more than one value; and _loc next to the
// _timezone it is an alias of. The driver orders the pragmas it runs, so a
// pragma set twice would take either value; of a repeated parameter it reads
// only the first, and it drops _loc when _timezone is there.
func checkURIParams(params url.Values, pragmas Pragmas) error {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fromConfig := map[string]bool{}
	for _, v := range pragmaURLValues(pragmas) {
		if name, arg, ok := splitPragma(v); ok && arg != "" {
			fromConfig[pragmaKey(name)] = true
		}
	}
	fromParams := map[string]bool{}
	for _, k := range keys {
		// SQLite ends a parameter name at a NUL, so "vfs\x00" would reach it
		// as vfs while passing every check made on the Go key.
		if strings.IndexByte(k, 0) >= 0 {
			return fmt.Errorf("sqlite: Config.URIParams key %q contains a NUL byte", k)
		}
		if field, ok := fieldURIParams[k]; ok {
			return fmt.Errorf("sqlite: Config.URIParams sets %s; use Config.%s", k, field)
		}
		if k != FlagPragma && len(params[k]) > 1 {
			return fmt.Errorf("sqlite: Config.URIParams sets %s more than once", k)
		}
		var names []string
		if spec, ok := shorthandPragmas[k]; ok {
			names = append(names, spec.name)
		} else if k == FlagPragma {
			for _, v := range params[k] {
				// A bare name only reads the pragma; it sets nothing.
				if name, arg, ok := splitPragma(v); ok && arg != "" {
					names = append(names, name)
				}
			}
		}
		for _, name := range names {
			key := pragmaKey(name)
			switch {
			case fromConfig[key]:
				return fmt.Errorf("sqlite: Config.URIParams sets pragma %s, which Config.Pragmas also sets", key)
			case fromParams[key]:
				return fmt.Errorf("sqlite: Config.URIParams sets pragma %s more than once", key)
			}
			fromParams[key] = true
		}
	}
	if len(params[FlagLoc]) > 0 && len(params[FlagTimezone]) > 0 {
		return fmt.Errorf("sqlite: Config.URIParams sets both %s and %s, which are the same setting", FlagLoc, FlagTimezone)
	}
	return nil
}

// pragmaKey is the setting a pragma name addresses: lower-cased, without the
// main schema prefix (the default), with default_cache_size folded into the
// cache_size it sets. Another schema's prefix stays on a pragma that is set per
// schema — temp.cache_size and cache_size are different settings — and is
// dropped from a connection-wide one, which SQLite applies whatever schema it
// names: temp.foreign_keys is foreign_keys.
func pragmaKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimPrefix(name, "main.")
	if schema, base, ok := strings.Cut(name, "."); ok && !schemaPragmas[base] {
		name = base
	} else if ok {
		name = schema + "." + base
	}
	if strings.HasSuffix(name, "default_cache_size") {
		return strings.TrimSuffix(name, "default_cache_size") + "cache_size"
	}
	return name
}

// schemaPragmas are the pragmas that read or set something of one schema (the
// ones SQLite documents as PRAGMA schema.name); the others are
// connection-wide. Written without a schema, a few of them (journal_mode,
// locking_mode, mmap_size, secure_delete) act on every attached schema, so
// "aux.journal_mode" and "journal_mode" are not seen as one setting; the
// unqualified one runs later, in name order, and wins.
var schemaPragmas = map[string]bool{
	"application_id": true, "auto_vacuum": true, "cache_size": true, "cache_spill": true,
	"data_version": true, "default_cache_size": true, "foreign_key_check": true,
	"foreign_key_list": true, "freelist_count": true, "table_list": true,
	"incremental_vacuum": true, "index_info": true, "index_list": true, "index_xinfo": true,
	"integrity_check": true, "journal_mode": true, "journal_size_limit": true,
	"locking_mode": true, "max_page_count": true, "mmap_size": true, "optimize": true,
	"page_count": true, "page_size": true, "quick_check": true, "schema_version": true,
	"secure_delete": true, "synchronous": true, "table_info": true, "table_xinfo": true,
	"user_version": true, "wal_checkpoint": true,
}

// escapeDSNPath percent-encodes the characters that would otherwise
// terminate the URI path or be reserved for the query / fragment.
// Other characters (including `/`, `:`, `.`, alphanumerics) pass
// through verbatim so common paths render exactly as the user wrote
// them. The exception is a path starting with "//": after "file:" SQLite
// would read what follows as a URI authority (a host), so the second
// slash is encoded, which SQLite decodes back after it has looked for one.
func escapeDSNPath(p string) string {
	var b strings.Builder
	b.Grow(len(p) + 2)
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case i == 1 && c == '/' && p[0] == '/':
			b.WriteString("%2F")
		case c == '%' || c == '?' || c == '&' || c == '#' || c == ' ':
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// pragmaPairs walks the typed Pragmas in canonical order (declared
// fields first, then Extra keys sorted) and calls emit for each set
// field. Empty / zero fields are skipped. The single ordered walk is
// the source of truth for both DSN encodings below, so a newly-added
// typed pragma can't end up in one encoding but not the other.
//
// fkOn is the rendering of a true ForeignKeys flag — "on" for the
// `_pragma()` URL form, "ON" for the `PRAGMA … = …` statement form —
// the only field whose canonical spelling differs between encodings.
func pragmaPairs(p Pragmas, fkOn string, emit func(name, value string)) {
	// auto_vacuum only takes hold on an empty database. What guarantees that
	// here is timing, not this emit order (the driver re-sorts _pragma values
	// before applying them): every Config pragma runs at connection open,
	// before any CREATE TABLE gives the database content. Emitted first anyway,
	// as the one creation-time pragma.
	if p.AutoVacuum != "" {
		emit(PragmaAutoVacuum, string(p.AutoVacuum))
	}
	if p.JournalMode != "" {
		emit(PragmaJournalMode, string(p.JournalMode))
	}
	if p.BusyTimeout > 0 {
		emit(PragmaBusyTimeout, fmt.Sprintf("%d", p.BusyTimeout.Milliseconds()))
	}
	if p.Synchronous != "" {
		emit(PragmaSynchronous, string(p.Synchronous))
	}
	if p.ForeignKeys {
		emit(PragmaForeignKeys, fkOn)
	}
	if p.CacheSize != 0 {
		emit(PragmaCacheSize, fmt.Sprintf("%d", p.CacheSize))
	}
	if p.TempStore != "" {
		emit(PragmaTempStore, string(p.TempStore))
	}
	if len(p.Extra) > 0 {
		keys := make([]string, 0, len(p.Extra))
		for k := range p.Extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			emit(k, p.Extra[k])
		}
	}
}

// Validate checks every typed field and Extra entry with the same guard a
// connection applies to `_pragma` DSN values, returning an error wrapping
// [ErrInvalidPragma] for the first bad or injected value. [Open] and
// [ApplyPragmas] call it before any file is opened or any PRAGMA runs; call it
// directly to check a Pragmas built from configuration up front, or before
// running one of its values as SQL yourself.
//
// It also rejects a setting made twice: an Extra key naming a pragma a typed
// field sets, or two Extra keys naming the same one (in another case, or as
// default_cache_size next to cache_size). The pragmas run sorted by name, so
// either value could win.
//
// One rule is left to the connection: a schema-qualified Extra key (such as
// "aux.cache_size") passes here, since [ApplyPragmas] runs on databases that
// may have attached schemas, but a connection opening rejects any schema
// other than main and temp.
func (p Pragmas) Validate() error {
	for _, v := range pragmaURLValues(p) {
		if err := validatePragma(v); err != nil {
			return err
		}
	}
	set := map[string]string{} // setting → the name that set it
	var dup error
	pragmaPairs(p, "on", func(name, value string) {
		if dup != nil {
			return
		}
		key := pragmaKey(name)
		if prev, ok := set[key]; ok {
			dup = fmt.Errorf("sqlite: Pragmas sets %s twice (as %s and %s); set it once", key, prev, name)
			return
		}
		set[key] = name
	})
	return dup
}

// pragmaURLValues returns the `_pragma=` URL values for the typed
// Pragmas, deterministically ordered. Used by [Open] and [BuildDSN] to
// encode PRAGMAs into the DSN.
func pragmaURLValues(p Pragmas) []string {
	var out []string
	pragmaPairs(p, "on", func(name, value string) {
		out = append(out, fmt.Sprintf("%s(%s)", name, value))
	})
	return out
}

// pragmaStatements renders the typed Pragmas as standalone
// `PRAGMA <name> = <value>` strings, deterministically ordered. Used
// by [ApplyPragmas] for the legacy `sql.Open(dsn)` path.
func pragmaStatements(p Pragmas) []string {
	var out []string
	pragmaPairs(p, "ON", func(name, value string) {
		out = append(out, fmt.Sprintf("PRAGMA %s = %s", name, value))
	})
	return out
}
