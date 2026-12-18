package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	sqlite3 "modernc.org/sqlite/lib"
)

var volatileSeq atomic.Int64

// argViews reports, for each TEXT or BLOB argument of the call fc describes,
// whether the Go value is a view of SQLite's own buffer for it (same data
// pointer) rather than a copy.
func argViews(fc *FunctionContext, args []driver.Value) []bool {
	var out []bool
	for i, a := range args {
		valPtr := *(*uintptr)(unsafe.Pointer(fc.argv + uintptr(i)*sqliteValPtrSize))
		switch v := a.(type) {
		case string:
			out = append(out, uintptr(unsafe.Pointer(unsafe.StringData(v))) == sqlite3.Xsqlite3_value_text(fc.tls, valPtr))
		case []byte:
			out = append(out, uintptr(unsafe.Pointer(unsafe.SliceData(v))) == sqlite3.Xsqlite3_value_blob(fc.tls, valPtr))
		}
	}
	return out
}

// TestVolatileArgsScalarAndAggregate: with FunctionImpl.VolatileArgs, TEXT and
// BLOB arguments of a scalar function and of an aggregate's Step are views of
// SQLite's buffers; without it they are copies. The values are the same
// either way, a TEXT with a NUL included.
func TestVolatileArgsScalarAndAggregate(t *testing.T) {
	for _, volatile := range []bool{false, true} {
		t.Run(fmt.Sprint("volatile=", volatile), func(t *testing.T) {
			n := volatileSeq.Add(1)
			scalar := fmt.Sprintf("vol_scalar_%d", n)
			agg := fmt.Sprintf("vol_agg_%d", n)
			var scalarViews, stepViews [][]bool
			var got []string
			if err := RegisterFunction(scalar, &FunctionImpl{
				NArgs:        2,
				VolatileArgs: volatile,
				Scalar: func(fc *FunctionContext, args []driver.Value) (driver.Value, error) {
					scalarViews = append(scalarViews, argViews(fc, args))
					got = append(got, strings.Clone(args[0].(string))+"|"+string(args[1].([]byte)))
					return int64(len(args[0].(string)) + len(args[1].([]byte))), nil
				},
			}); err != nil {
				t.Fatal(err)
			}
			if err := RegisterFunction(agg, &FunctionImpl{
				NArgs:        2,
				VolatileArgs: volatile,
				MakeAggregate: func(FunctionContext) (AggregateFunction, error) {
					return &volAgg{views: &stepViews}, nil
				},
			}); err != nil {
				t.Fatal(err)
			}

			db, err := sql.Open(DriverName, ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE t(s TEXT, b BLOB); INSERT INTO t VALUES ('a'||char(0)||'b', x'0102'), ('cd', x'03')"); err != nil {
				t.Fatal(err)
			}
			var total int64
			if err := db.QueryRow("SELECT sum(" + scalar + "(s, b)) FROM t").Scan(&total); err != nil {
				t.Fatal(err)
			}
			if total != 8 {
				t.Errorf("sum of lengths = %d, want 8", total)
			}
			if want := []string{"a\x00b|\x01\x02", "cd|\x03"}; fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("values %q, want %q", got, want)
			}
			var joined []byte
			if err := db.QueryRow("SELECT " + agg + "(s, b) FROM t").Scan(&joined); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(joined, []byte("a\x00b\x01\x02cd\x03")) {
				t.Errorf("aggregate %q", joined)
			}
			for _, vs := range append(scalarViews, stepViews...) {
				for _, v := range vs {
					if v != volatile {
						t.Fatalf("argument is a view of SQLite's buffer: %v, want %v (scalar %v, step %v)", v, volatile, scalarViews, stepViews)
					}
				}
			}
		})
	}
}

type volAgg struct {
	views *[][]bool
	buf   []byte
}

func (a *volAgg) Step(fc *FunctionContext, args []driver.Value) error {
	*a.views = append(*a.views, argViews(fc, args))
	a.buf = append(a.buf, args[0].(string)...) // copies: append does not retain
	a.buf = append(a.buf, args[1].([]byte)...)
	return nil
}
func (a *volAgg) WindowInverse(*FunctionContext, []driver.Value) error { return nil }
func (a *volAgg) WindowValue(*FunctionContext) (driver.Value, error) {
	return append([]byte{}, a.buf...), nil
}
func (a *volAgg) Final(*FunctionContext) {}

// volTable is a virtual table with columns (s TEXT, b BLOB) that takes every
// EQ constraint into Filter and accepts inserts; it opts into zero-copy
// arguments when volatile is set ([VTabVolatileArgs]).
type volTable struct {
	volatile bool
	filtered []string // copies of what Filter received
	inserted []string // copies of what Insert received
}

func (t *volTable) VolatileArgs() bool { return t.volatile }

func (t *volTable) BestIndex(info *IndexInfo) error {
	n := 0
	for i := range info.Constraints {
		c := &info.Constraints[i]
		if c.Usable && c.Op == OpEQ {
			n++
			c.ArgIndex = n - 1
			c.Omit = true
		}
	}
	info.EstimatedCost = 1
	return nil
}
func (t *volTable) Open() (VTabCursor, error) { return &volCursor{t: t}, nil }
func (t *volTable) Disconnect() error         { return nil }
func (t *volTable) Destroy() error            { return nil }
func (t *volTable) Insert(cols []Value, rowid *int64) error {
	t.inserted = append(t.inserted, strings.Clone(cols[0].(string))+"|"+string(cols[1].([]byte)))
	*rowid = int64(len(t.inserted))
	return nil
}
func (t *volTable) Update(int64, []Value, *int64) error { return nil }
func (t *volTable) Delete(int64) error                  { return nil }

type volCursor struct {
	t    *volTable
	done bool
}

func (c *volCursor) Filter(_ int, _ string, vals []Value) error {
	var parts []string
	for _, v := range vals {
		switch v := v.(type) {
		case string:
			parts = append(parts, strings.Clone(v))
		case []byte:
			parts = append(parts, string(v))
		}
	}
	c.t.filtered = append(c.t.filtered, strings.Join(parts, "|"))
	c.done = false
	return nil
}
func (c *volCursor) Next() error               { c.done = true; return nil }
func (c *volCursor) Eof() bool                 { return c.done }
func (c *volCursor) Column(int) (Value, error) { return nil, nil }
func (c *volCursor) Rowid() (int64, error)     { return 1, nil }
func (c *volCursor) Close() error              { return nil }

// TestVolatileArgsVTab: a table implementing VTabVolatileArgs gets its Filter
// constraint values and its Insert columns without the per-argument copy —
// one allocation fewer per TEXT or BLOB argument than an identical table that
// does not opt in — and the values are the same.
func TestVolatileArgsVTab(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	tables := map[string]*volTable{"plain": {}, "vol": {volatile: true}}
	if err := c.CreateModule("voltab", func(c *Conn, _, _, table string, _ []string) (VTab, error) {
		if err := c.DeclareVTab("CREATE TABLE x(s TEXT, b BLOB)"); err != nil {
			return nil, err
		}
		return tables[table], nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	big := strings.Repeat("s", 4096)
	allocs := map[string]float64{}
	for name, tbl := range tables {
		if _, err := sc.ExecContext(ctx, "CREATE VIRTUAL TABLE "+name+" USING voltab"); err != nil {
			t.Fatal(err)
		}
		q := "SELECT count(*) FROM " + name + " WHERE s = ? AND b = ?"
		stmt, err := sc.PrepareContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		run := func() {
			var n int
			if err := stmt.QueryRowContext(ctx, big, []byte(big)).Scan(&n); err != nil {
				t.Fatal(err)
			}
		}
		run()
		allocs[name] = testing.AllocsPerRun(50, run)
		stmt.Close()
		if got, want := tbl.filtered[0], big+"|"+big; got != want {
			t.Errorf("%s: Filter got %d bytes, want %d", name, len(got), len(want))
		}
		if _, err := sc.ExecContext(ctx, "INSERT INTO "+name+"(s, b) VALUES ('x'||char(0)||'y', x'0a0b')"); err != nil {
			t.Fatal(err)
		}
		if got, want := tbl.inserted, []string{"x\x00y|\x0a\x0b"}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: Insert got %q, want %q", name, got, want)
		}
	}
	t.Logf("allocs per query: plain %.1f, volatile %.1f", allocs["plain"], allocs["vol"])
	if allocs["plain"]-allocs["vol"] < 1.5 {
		t.Errorf("volatile table saved %.1f allocations per Filter of a TEXT and a BLOB, want 2", allocs["plain"]-allocs["vol"])
	}
}
