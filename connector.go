package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql/driver"
	"strings"
)

// AsConn returns the *Conn this driver opened behind driverConn — the value
// (*sql.Conn).Raw passes to its function — seeing through any wrapper that
// implements interface{ Unwrap() driver.Conn }, as observability wrappers
// (otelsql and the like) should. It reports false when driverConn is not one
// of this driver's local connections and does not wrap one: a foreign
// driver's connection, a remote connection opened through
// [RegisterRemoteScheme], or a wrapper without Unwrap.
//
// Prefer it to a type assertion whenever the *sql.DB might be wrapped:
//
//	err := sc.Raw(func(dc any) error {
//	    c, ok := sqlite.AsConn(dc)
//	    if !ok {
//	        return fmt.Errorf("not a gosqlite connection: %T", dc)
//	    }
//	    return c.RegisterFunc("double", func(x int64) int64 { return 2 * x }, true)
//	})
//
// Every per-connection helper in this module ([Limit], [Serialize],
// [Deserialize], [DB.PinConn], blobstore, …) uses it.
func AsConn(driverConn any) (*Conn, bool) {
	v := driverConn
	// Bounded so an Unwrap that returns its own receiver cannot loop forever.
	for range 32 {
		switch x := v.(type) {
		case *Conn:
			return x, x != nil
		case interface{ Unwrap() driver.Conn }:
			v = x.Unwrap()
		default:
			return nil, false
		}
	}
	return nil, false
}

// NewConnector returns a [driver.Connector] that opens connections to dsn with
// the driver this package registers as "sqlite" and "sqlite3" — the one
// carrying every function, collation, module and connection hook registered at
// package level. The dsn syntax is the same as for sql.Open; a [Config] is
// rendered to one with [BuildDSN].
//
// The returned value is for [database/sql.OpenDB]:
//
//	c, err := sqlite.NewConnector("file:app.db?_pragma=foreign_keys(1)")
//	if err != nil {
//	    return err
//	}
//	db := sql.OpenDB(c)
//
// For opening a database this is equivalent to sql.Open("sqlite", dsn). It
// exists for callers that interpose on the physical connections database/sql
// opens — tracing, metrics, connection-scoped setup — by wrapping the
// Connector (or the connections its Connect returns) and passing the wrapper
// to sql.OpenDB, which, unlike sql.Register, is not process-global.
//
// A wrapper around the connection itself should do two things. Give it an
// Unwrap method returning the wrapped [driver.Conn], so [AsConn] — and every
// per-connection API built on it — sees through it. And forward the optional
// interfaces this driver's connections implement — [driver.ConnBeginTx],
// [driver.ConnPrepareContext], [driver.ExecerContext],
// [driver.QueryerContext], [driver.NamedValueChecker], [driver.Pinger],
// [driver.SessionResetter] and [driver.Validator]: a wrapper that merely
// embeds driver.Conn hides them, and database/sql then falls back to the
// context-free methods and its default argument conversion, so a lock wait no
// longer ends when the context does, BeginTx with non-default options fails,
// and a [Pointer] argument is rejected.
//
// The dsn is checked here only as far as it can be without opening a
// database: a query string that does not parse, and conflicting vfs
// parameters. Everything else — PRAGMA values included — is validated when a
// connection opens, so it is reported by Connect, and hence by the first use
// of the sql.DB.
//
// For a caller-constructed [Driver] (the mattn-style &SQLiteDriver{…}), use
// its [Driver.OpenConnector] method instead.
func NewConnector(dsn string) (driver.Connector, error) {
	return d.OpenConnector(dsn)
}

// OpenConnector implements [driver.DriverContext], returning a Connector that
// opens connections to dsn through this Driver — its Extensions, ConnectHook
// and registrations included. database/sql uses it for sql.Open with a driver
// registered through sql.Register; call it directly to get a Connector for
// sql.OpenDB. See [NewConnector] for the package-level driver and for what a
// connection wrapper should forward.
func (d *Driver) OpenConnector(dsn string) (driver.Connector, error) {
	// A remote DSN belongs to its scheme's opener, which validates it.
	if _, remote := remoteOpenerFor(dsn); !remote {
		// getVFSName is the first thing newConn does with the query: it parses
		// it (rejecting a malformed one) and rejects conflicting vfs
		// parameters. Calling the same function keeps what this rejects
		// aligned with what opening a connection rejects.
		if _, err := getVFSName(dsnQuery(dsn)); err != nil {
			return nil, err
		}
	}
	return &connector{d: d, dsn: dsn}, nil
}

// connector implements driver.Connector on top of a Driver. It holds no
// mutable state, so the concurrent Connect calls database/sql makes need no
// synchronization.
type connector struct {
	d   *Driver
	dsn string
}

// Connect implements driver.Connector. ctx is honored up to the point the
// open begins: sqlite3_open_v2 is a blocking call with no cancellation hook.
func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.d.Open(c.dsn)
}

// Driver implements driver.Connector, returning the Driver the connector
// opens through, so (*sql.DB).Driver() reports the same value as for a
// database opened with sql.Open.
func (c *connector) Driver() driver.Driver { return c.d }

// dsnQuery returns the query portion of dsn, or "" when it has none. It must
// agree with the split newConn performs, which likewise ignores a '?' in the
// first position.
func dsnQuery(dsn string) string {
	if pos := strings.IndexRune(dsn, '?'); pos >= 1 {
		return dsn[pos+1:]
	}
	return ""
}

var (
	_ driver.DriverContext = (*Driver)(nil)
	_ driver.Connector     = (*connector)(nil)
)
