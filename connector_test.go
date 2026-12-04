package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"testing"
	"time"
)

func TestNewConnectorOpenDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	c, err := NewConnector("file:" + path + "?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(c)
	defer db.Close()

	var fk int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys through the connector = %d (err %v), want 1", fk, err)
	}
	if db.Driver() != driver.Driver(d) {
		t.Fatalf("db.Driver() = %T, want the registered driver", db.Driver())
	}

	if _, err := NewConnector("file:x.db?_pragma=%zz"); err == nil {
		t.Fatal("NewConnector accepted a malformed query string")
	}
	if _, err := NewConnector("file:x.db?vfs=a&vfs=b"); err == nil {
		t.Fatal("NewConnector accepted conflicting vfs parameters")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Connect(ctx); err == nil {
		t.Fatal("Connect with a canceled context succeeded")
	}
}

// wrapConnector / wrapConn imitate an observability wrapper such as otelsql:
// the connector hands out wrapped connections, which forward the optional
// interfaces and expose Unwrap.
type wrapConnector struct {
	driver.Connector
	unwrap bool
}

func (w wrapConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := w.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if w.unwrap {
		return &wrapConn{Conn: c}, nil
	}
	return &opaqueConn{Conn: c}, nil
}

type wrapConn struct{ driver.Conn }

func (w *wrapConn) Unwrap() driver.Conn { return w.Conn }
func (w *wrapConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return w.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}
func (w *wrapConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	return w.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
}

// opaqueConn wraps without Unwrap, hiding the connection.
type opaqueConn struct{ driver.Conn }

// selfConn's Unwrap returns itself; AsConn must not loop on it.
type selfConn struct{ driver.Conn }

func (s *selfConn) Unwrap() driver.Conn { return s }

func TestAsConnThroughWrapper(t *testing.T) {
	ctx := context.Background()
	base, err := NewConnector("file:" + filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}

	db := sql.OpenDB(wrapConnector{Connector: base, unwrap: true})
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (7)`); err != nil {
		t.Fatal(err)
	}

	sc, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.Raw(func(dc any) error {
		if _, isWrapped := dc.(*wrapConn); !isWrapped {
			t.Fatalf("Raw handed %T, want the wrapper (test setup)", dc)
		}
		c, ok := AsConn(dc)
		if !ok {
			t.Fatal("AsConn did not see through an Unwrap()-ing wrapper")
		}
		if c.GetLimit(SQLITE_LIMIT_ATTACHED) <= 0 {
			t.Fatal("unwrapped *Conn does not work")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The package helpers built on AsConn work through the wrapper too.
	if _, err := Limit(sc, SQLITE_LIMIT_ATTACHED, -1); err != nil {
		t.Fatalf("Limit through a wrapper: %v", err)
	}
	sc.Close()
	if buf, err := Serialize(ctx, db); err != nil || len(buf) == 0 {
		t.Fatalf("Serialize through a wrapper: %d bytes, err %v", len(buf), err)
	}

	// A wrapper without Unwrap hides the connection: helpers fail cleanly.
	opaque := sql.OpenDB(wrapConnector{Connector: base, unwrap: false})
	defer opaque.Close()
	osc, err := opaque.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer osc.Close()
	if _, err := Limit(osc, SQLITE_LIMIT_ATTACHED, -1); err == nil {
		t.Fatal("Limit through a wrapper without Unwrap succeeded, want an error")
	}
}

func TestAsConnRejects(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, ok := AsConn(&selfConn{}); ok {
			t.Error("AsConn accepted a self-unwrapping value")
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("AsConn looped on a self-unwrapping value")
	}
	for _, v := range []any{nil, 42, (*Conn)(nil), &opaqueConn{}} {
		if _, ok := AsConn(v); ok {
			t.Errorf("AsConn(%T) = ok, want false", v)
		}
	}
}

// TestDriverOpenConnector checks a caller-constructed Driver works through the
// DriverContext path database/sql now takes for sql.Open, keeping its
// ConnectHook, and that its OpenConnector serves sql.OpenDB.
func TestDriverOpenConnector(t *testing.T) {
	hooked := 0
	dr := &Driver{ConnectHook: func(c *Conn) error {
		hooked++
		return c.RegisterFunc("triple_oc", func(x int64) int64 { return 3 * x }, true)
	}}
	name := uniqueName("sqlite3_openconnector_" + t.Name())
	sql.Register(name, dr)

	db, err := sql.Open(name, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int64
	if err := db.QueryRow(`SELECT triple_oc(14)`).Scan(&v); err != nil || v != 42 {
		t.Fatalf("triple_oc via sql.Open = %d (err %v), want 42", v, err)
	}

	c, err := dr.OpenConnector(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db2 := sql.OpenDB(c)
	defer db2.Close()
	if err := db2.QueryRow(`SELECT triple_oc(5)`).Scan(&v); err != nil || v != 15 {
		t.Fatalf("triple_oc via OpenConnector = %d (err %v), want 15", v, err)
	}
	if hooked < 2 {
		t.Fatalf("ConnectHook ran %d times, want once per connection (2)", hooked)
	}
}
