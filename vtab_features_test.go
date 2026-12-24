package sqlite

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// valueTable is an eponymous table-valued function returning one row whose
// value column holds val. Its cursor fails (or panics) in the method named by
// fail, so a test can drive every error path.
type valueTable struct {
	val    string
	fail   string // "open", "next", "rowid", "filter", "column", "eof", "bestindex"
	panics bool
}

func (t valueTable) misbehave(where string) error {
	if t.fail != where {
		return nil
	}
	if t.panics {
		panic("vtab " + where + " exploded")
	}
	return errors.New("vtab " + where + " failed: disk on fire")
}

func (t valueTable) BestIndex(info *IndexInfo) error {
	info.EstimatedCost = 1
	return t.misbehave("bestindex")
}

func (t valueTable) Open() (VTabCursor, error) {
	if err := t.misbehave("open"); err != nil {
		return nil, err
	}
	return &valueCursor{t: t}, nil
}
func (t valueTable) Disconnect() error { return nil }
func (t valueTable) Destroy() error    { return nil }

type valueCursor struct {
	t   valueTable
	row int
}

func (c *valueCursor) Filter(int, string, []Value) error {
	c.row = 0
	return c.t.misbehave("filter")
}
func (c *valueCursor) Next() error { c.row++; return c.t.misbehave("next") }
func (c *valueCursor) Eof() bool {
	if c.t.fail == "eof" && c.t.panics {
		panic("vtab eof exploded")
	}
	return c.row >= 2
}
func (c *valueCursor) Column(int) (Value, error) {
	if err := c.t.misbehave("column"); err != nil {
		return nil, err
	}
	return c.t.val, nil
}
func (c *valueCursor) Rowid() (int64, error) {
	if err := c.t.misbehave("rowid"); err != nil {
		return 0, err
	}
	return int64(c.row), nil
}
func (c *valueCursor) Close() error { return nil }

func registerValueTable(c *Conn, name string, t valueTable) error {
	return c.CreateEponymousModule(name, func(cc *Conn, _, _, _ string, _ []string) (VTab, error) {
		if err := cc.DeclareVTab(`CREATE TABLE x(value TEXT)`); err != nil {
			return nil, err
		}
		return t, nil
	})
}

// Regression: module registrations were process-wide, keyed by name, so the
// last connection to register a name supplied the constructor for every
// connection, and a closed connection's ctor (and what it captured) lived on.
func TestVTabModule_RegistrationIsPerConnection(t *testing.T) {
	_, sc1, c1 := withSQLite3Conn(t, ":memory:")
	_, sc2, c2 := withSQLite3Conn(t, ":memory:")
	if err := registerValueTable(c1, "perconn", valueTable{val: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := registerValueTable(c2, "perconn", valueTable{val: "B"}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := sc1.QueryRowContext(t.Context(), `SELECT value FROM perconn`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "A" {
		t.Fatalf("connection 1 ran connection 2's ctor: value = %q, want A", got)
	}
	if err := sc2.QueryRowContext(t.Context(), `SELECT value FROM perconn`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "B" {
		t.Fatalf("connection 2: value = %q, want B", got)
	}

	// Re-registering on one connection replaces only that connection's ctor,
	// and SQLite releases the replaced registration.
	before := vtabModulesNamed("perconn") // one per connection
	if err := registerValueTable(c1, "perconn", valueTable{val: "A2"}); err != nil {
		t.Fatal(err)
	}
	if err := sc1.QueryRowContext(t.Context(), `SELECT value FROM perconn`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "A2" {
		t.Fatalf("after re-registering: value = %q, want A2", got)
	}
	if after := vtabModulesNamed("perconn"); after != before {
		t.Fatalf("re-registering leaked a module registration: %d -> %d", before, after)
	}
}

// vtabModulesNamed counts the live module registrations named name. The
// registry is process-wide and other tests register and release modules in
// parallel, so a test counts only a name of its own.
func vtabModulesNamed(name string) int {
	vtabModules.mu.RLock()
	defer vtabModules.mu.RUnlock()
	n := 0
	for _, gm := range vtabModules.m {
		if gm.name == name {
			n++
		}
	}
	return n
}

// A connection's Close releases its module registrations.
func TestVTabModule_ReleasedOnClose(t *testing.T) {
	const name = "released_on_close"
	db, sc, c := withSQLite3Conn(t, ":memory:")
	if err := registerValueTable(c, name, valueTable{val: "A"}); err != nil {
		t.Fatal(err)
	}
	if n := vtabModulesNamed(name); n != 1 {
		t.Fatalf("registrations named %q after registering: %d, want 1", name, n)
	}
	sc.Close()
	db.Close()
	if n := vtabModulesNamed(name); n != 0 {
		t.Fatalf("closed connection kept its module registration: %d named %q, want 0", n, name)
	}
}

// Regression: errors from a cursor's Next, Rowid and Open, and from a table's
// Destroy, were dropped: the statement failed with a bare "SQL logic error"
// (Next, Rowid, Open), or DROP TABLE succeeded although the module failed to
// drop its storage (Destroy).
func TestVTab_CursorErrorsReachTheCaller(t *testing.T) {
	for _, where := range []string{"open", "next", "rowid", "filter", "column"} {
		t.Run(where, func(t *testing.T) {
			_, sc, c := withSQLite3Conn(t, ":memory:")
			if err := registerValueTable(c, "failing", valueTable{val: "A", fail: where}); err != nil {
				t.Fatal(err)
			}
			q := `SELECT value FROM failing`
			if where == "rowid" {
				q = `SELECT rowid FROM failing`
			}
			rows, err := sc.QueryContext(t.Context(), q)
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				rows.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "disk on fire") {
				t.Fatalf("error = %v, want the cursor's %s error", err, where)
			}
		})
	}
}

// destroyTable is a non-eponymous table whose Destroy fails while *fail is set.
type destroyTable struct {
	valueTable
	fail *bool
}

func (t destroyTable) Destroy() error {
	if *t.fail {
		return errors.New("cannot drop storage: disk on fire")
	}
	return nil
}

// Regression: a failing Destroy was ignored and DROP TABLE succeeded, although
// the module failed to drop its storage.
func TestVTab_DestroyErrorFailsDropTable(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	fail := true
	err := c.CreateModule("droppy", func(cc *Conn, _, _, _ string, _ []string) (VTab, error) {
		if err := cc.DeclareVTab(`CREATE TABLE x(value TEXT)`); err != nil {
			return nil, err
		}
		return destroyTable{valueTable: valueTable{val: "A"}, fail: &fail}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := sc.ExecContext(ctx, `CREATE VIRTUAL TABLE d USING droppy`); err != nil {
		t.Fatal(err)
	}
	// SQLite reports a failed xDestroy by its code only, not its message.
	if _, err := sc.ExecContext(ctx, `DROP TABLE d`); err == nil {
		t.Fatal("DROP TABLE succeeded although Destroy failed")
	}
	// The table is still there and still works; once Destroy succeeds the
	// drop goes through.
	var got string
	if err := sc.QueryRowContext(ctx, `SELECT value FROM d`).Scan(&got); err != nil || got != "A" {
		t.Fatalf("table after a failed drop: %q, %v", got, err)
	}
	fail = false
	if _, err := sc.ExecContext(ctx, `DROP TABLE d`); err != nil {
		t.Fatalf("DROP TABLE once Destroy succeeds: %v", err)
	}
	if err := sc.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = 'd'`).Scan(&got); err != nil || got != "0" {
		t.Fatalf("table still in the schema: %q, %v", got, err)
	}
}

// Regression: no vtab trampoline recovered a Go panic, so a panicking module
// method unwound through the transpiled C and killed the process (or, under
// a recover further up, deadlocked the connection). Each panic now fails the
// statement with an error, and the connection stays usable.
func TestVTab_PanicBecomesError(t *testing.T) {
	for _, where := range []string{"bestindex", "open", "filter", "next", "eof", "column", "rowid"} {
		t.Run(where, func(t *testing.T) {
			_, sc, c := withSQLite3Conn(t, ":memory:")
			if err := registerValueTable(c, "panicky", valueTable{val: "A", fail: where, panics: true}); err != nil {
				t.Fatal(err)
			}
			q := `SELECT value FROM panicky`
			if where == "rowid" {
				q = `SELECT rowid FROM panicky`
			}
			rows, err := sc.QueryContext(t.Context(), q)
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				rows.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "panic in vtab") || !strings.Contains(err.Error(), "exploded") {
				t.Fatalf("error = %v, want the recovered %s panic", err, where)
			}
			var one int
			if err := sc.QueryRowContext(t.Context(), `SELECT 1`).Scan(&one); err != nil || one != 1 {
				t.Fatalf("connection unusable after the panic: %d, %v", one, err)
			}
		})
	}
}

// A panic in a vtab constructor fails the statement instead of the process.
func TestVTab_ConstructorPanicBecomesError(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	err := c.CreateEponymousModule("ctorpanic", func(*Conn, string, string, string, []string) (VTab, error) {
		panic("ctor exploded")
	})
	if err != nil {
		t.Fatal(err)
	}
	var v string
	err = sc.QueryRowContext(t.Context(), `SELECT value FROM ctorpanic`).Scan(&v)
	if err == nil || !strings.Contains(err.Error(), "ctor exploded") {
		t.Fatalf("error = %v, want the recovered constructor panic", err)
	}
}

// constraintTable refuses every plan with a wrapped ErrVTabConstraint.
type constraintTable struct{ valueTable }

func (constraintTable) BestIndex(*IndexInfo) error {
	return fmt.Errorf("needs a constraint: %w", ErrVTabConstraint)
}

// ErrVTabConstraint, wrapped or not, reaches SQLite as SQLITE_CONSTRAINT: the
// planner drops the plan, and with no plan left the statement fails with
// "no query solution" instead of the BestIndex error.
func TestVTab_ErrVTabConstraintRejectsPlan(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	err := c.CreateEponymousModule("needy", func(cc *Conn, _, _, _ string, _ []string) (VTab, error) {
		if err := cc.DeclareVTab(`CREATE TABLE x(value TEXT)`); err != nil {
			return nil, err
		}
		return constraintTable{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = sc.ExecContext(t.Context(), `SELECT * FROM needy`)
	if err == nil || !strings.Contains(err.Error(), "no query solution") {
		t.Fatalf("error = %v, want no query solution", err)
	}
}

// panicTokenizer panics on every call.
type panicTokenizer struct{}

func (panicTokenizer) Tokenize(string, func(string, int, int) error) error {
	panic("tokenizer exploded")
}

// Regression: a panicking rtree geometry or query callback, or FTS5
// tokenizer, unwound through the transpiled C. It now fails the statement.
func TestCallbackPanics_RTreeAndFTS5(t *testing.T) {
	ctx, sc, c := setupRTree(t)
	if err := c.RegisterRTreeGeometry("pgeom", func([]float64, []float64) (bool, error) { panic("geom exploded") }); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterRTreeQuery("pquery", func(*RTreeQueryInfo) (RTreeWithin, float64, error) { panic("query exploded") }); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT id FROM demo WHERE id MATCH pgeom(0, 1, 0, 1)`,
		`SELECT id FROM demo WHERE id MATCH pquery(0, 1, 0, 1)`,
	} {
		rows, err := sc.QueryContext(ctx, q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if err == nil {
			t.Fatalf("%s: want an error from the panicking callback", q)
		}
	}

	if err := c.RegisterFTS5Tokenizer("ptok", func([]string) (FTS5Tokenizer, error) { return panicTokenizer{}, nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterFTS5Tokenizer("pfactory", func([]string) (FTS5Tokenizer, error) { panic("factory exploded") }); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE VIRTUAL TABLE pdocs USING fts5(body, tokenize='ptok')`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `INSERT INTO pdocs(body) VALUES ('hello')`); err == nil {
		t.Fatal("insert through a panicking tokenizer: want an error")
	}
	if _, err := sc.ExecContext(ctx, `CREATE VIRTUAL TABLE fdocs USING fts5(body, tokenize='pfactory')`); err == nil {
		t.Fatal("create with a panicking tokenizer factory: want an error")
	}
	var one int
	if err := sc.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("connection unusable after the panics: %v", err)
	}
}
