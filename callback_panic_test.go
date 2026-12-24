package sqlite // import "gosqlite.org"

import (
	"database/sql/driver"
	"path/filepath"
	"strings"
	"testing"
)

// panicWindow panics in the method named by where.
type panicWindow struct{ where string }

func (w *panicWindow) Step(*FunctionContext, []driver.Value) error {
	if w.where == "step" {
		panic("step exploded")
	}
	return nil
}

func (w *panicWindow) Inverse(*FunctionContext, []driver.Value) error {
	if w.where == "inverse" {
		panic("inverse exploded")
	}
	return nil
}

func (w *panicWindow) Value(*FunctionContext) (driver.Value, error) {
	if w.where == "value" {
		panic("value exploded")
	}
	return int64(0), nil
}

func (w *panicWindow) Final(*FunctionContext) {
	if w.where == "final" {
		panic("final exploded")
	}
}

// Regression: a panic in a scalar function, an aggregate or a window function
// unwound into SQLite. Each now fails its statement with the panic in the
// message, and the connection stays usable.
func TestCallbackPanics_Functions(t *testing.T) {
	db, sc, c := openFileConn(t, filepath.Join(t.TempDir(), "p.db"))
	defer db.Close()
	defer sc.Close()
	ctx := t.Context()
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(x); INSERT INTO t VALUES (1), (2), (3)`); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterFunc("pscalar", func(int64) int64 { panic("scalar exploded") }, true); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterWindowFunction("pwin_ctor", 1, func() WindowAccumulator { panic("constructor exploded") }, true); err != nil {
		t.Fatal(err)
	}
	for _, where := range []string{"step", "inverse", "value", "final"} {
		if err := c.RegisterWindowFunction("pwin_"+where, 1, func() WindowAccumulator { return &panicWindow{where: where} }, true); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]string{
		`SELECT pscalar(x) FROM t`:    "scalar exploded",
		`SELECT pwin_step(x) FROM t`:  "step exploded",
		`SELECT pwin_value(x) FROM t`: "value exploded",
		`SELECT pwin_final(x) FROM t`: "final exploded",
		`SELECT pwin_ctor(x) FROM t`:  "constructor exploded",
		`SELECT pwin_inverse(x) OVER (ORDER BY x ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t`: "inverse exploded",
	} {
		rows, err := sc.QueryContext(ctx, q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want one containing %q", q, err, want)
		}
	}
	var n int
	if err := sc.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("connection after the panics: n=%d err=%v", n, err)
	}
	// Every aggregate's state was released, panics included. (Other tests
	// in the package may run in parallel, so this counts only states the
	// panicking functions could have left: none may remain once they end.)
	xAggregateContext.mu.Lock()
	for id, e := range xAggregateContext.m {
		if w, ok := e.fn.(*windowAdapter); ok {
			if pw, ok := w.impl.(*panicWindow); ok {
				t.Errorf("aggregate state %d of a panicking %q window was not released", id, pw.where)
			}
		}
	}
	xAggregateContext.mu.Unlock()
}

// Regression: a panic in a collation unwound into SQLite. A collation has no
// error channel, so the panic is recovered and the strings compare equal.
func TestCallbackPanics_Collation(t *testing.T) {
	db, sc, c := openFileConn(t, filepath.Join(t.TempDir(), "c.db"))
	defer db.Close()
	defer sc.Close()
	ctx := t.Context()
	if err := c.RegisterCollation("pcoll", func(a, b string) int { panic("collation exploded") }); err != nil {
		t.Fatal(err)
	}
	var eq int
	if err := sc.QueryRowContext(ctx, `SELECT 'a' = 'b' COLLATE pcoll`).Scan(&eq); err != nil {
		t.Fatal(err)
	}
	if eq != 1 {
		t.Fatalf("'a' = 'b' under a panicking collation = %d, want 1 (compare equal)", eq)
	}
}
