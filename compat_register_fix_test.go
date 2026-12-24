package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// checkedSum is a reflective aggregator whose Step fails on a negative input.
type checkedSum struct{ total int64 }

func (s *checkedSum) Step(v int64) error {
	if v < 0 {
		return errors.New("negative input")
	}
	s.total += v
	return nil
}
func (s *checkedSum) Done() int64 { return s.total }

// TestRegisterAggregator_StepError: an error Step returns fails the query.
// It used to be discarded, so the query returned the sum of the other rows.
func TestRegisterAggregator_StepError(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	ctx := context.Background()
	if err := c.RegisterAggregator("csum", func() *checkedSum { return &checkedSum{} }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(x INTEGER); INSERT INTO t VALUES (1), (-5), (2)`); err != nil {
		t.Fatal(err)
	}
	var got int64
	err := sc.QueryRowContext(ctx, `SELECT csum(x) FROM t`).Scan(&got)
	if err == nil || !strings.Contains(err.Error(), "negative input") {
		t.Fatalf("csum = %d, %v; want the Step error", got, err)
	}
}

type badStepResult struct{}

func (badStepResult) Step(int64) int64 { return 0 }
func (badStepResult) Done() int64      { return 0 }

type twoStepResults struct{}

func (twoStepResults) Step(int64) (int64, error) { return 0, nil }
func (twoStepResults) Done() int64               { return 0 }

// TestRegisterAggregator_StepSignature: Step returns nothing or an error,
// as with mattn/go-sqlite3; anything else is refused at registration.
func TestRegisterAggregator_StepSignature(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	if err := c.RegisterAggregator("bad1", func() badStepResult { return badStepResult{} }, true); err == nil {
		t.Error("Step returning int64 accepted")
	}
	if err := c.RegisterAggregator("bad2", func() twoStepResults { return twoStepResults{} }, true); err == nil {
		t.Error("Step returning (int64, error) accepted")
	}
}

// TestRegisterAggregator_SlidingWindow: a reflective aggregator in a sliding
// window frame fails with an error that says why and what to use instead.
// SQLite refuses an aggregate registered without an inverse in any OVER
// clause, so it keeps one, which cannot remove a row; the old error read
// "aggregate does not support window inverse", while the doc comments
// promised a fallback to recomputing the frame that SQLite does not make.
func TestRegisterAggregator_SlidingWindow(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	ctx := context.Background()
	if err := c.RegisterAggregator("wsum", func() *runningSum { return &runningSum{} }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(x INTEGER); INSERT INTO t VALUES (1), (2), (3), (4)`); err != nil {
		t.Fatal(err)
	}
	rows, err := sc.QueryContext(ctx, `SELECT wsum(x) OVER (ORDER BY x ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t`)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "RegisterWindowFunction") {
		t.Fatalf("sliding frame: %v, want an error naming RegisterWindowFunction", err)
	}
	// An EXCLUDE clause makes SQLite step each frame afresh.
	rows, err = sc.QueryContext(ctx, `SELECT wsum(x) OVER (ORDER BY x ROWS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE NO OTHERS) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := scanInts(t, rows), []int64{1, 3, 5, 7}; !slices.Equal(got, want) {
		t.Fatalf("EXCLUDE wsum = %v, want %v", got, want)
	}
	rows.Close()
	// A frame from UNBOUNDED PRECEDING needs no inverse.
	rows, err = sc.QueryContext(ctx, `SELECT wsum(x) OVER (ORDER BY x) FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if got, want := scanInts(t, rows), []int64{1, 3, 6, 10}; !slices.Equal(got, want) {
		t.Fatalf("running wsum = %v, want %v", got, want)
	}
}

// counter is an aggregate state behind an interface.
type counter interface {
	Step(v int64)
	Done() int64
}

type countImpl struct{ n int64 }

func (c *countImpl) Step(int64)  { c.n++ }
func (c *countImpl) Done() int64 { return c.n }

// TestRegisterAggregator_InterfaceAndErrorConstructors: the constructor may
// return an interface, and may return (state, error), as with
// mattn/go-sqlite3. An interface used to be refused ("Done method must take no
// arguments", its methods having no receiver), and a second result too.
func TestRegisterAggregator_InterfaceAndErrorConstructors(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	ctx := context.Background()
	if err := c.RegisterAggregator("icount", func() counter { return &countImpl{} }, true); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterAggregator("ecount", func() (*countImpl, error) { return &countImpl{}, nil }, true); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterAggregator("fcount", func() (counter, error) { return nil, errors.New("no state today") }, true); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterAggregator("ncount", func() counter { return nil }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t(x INTEGER); INSERT INTO t VALUES (1), (2), (3)`); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"icount", "ecount"} {
		var n int64
		if err := sc.QueryRowContext(ctx, `SELECT `+f+`(x) FROM t`).Scan(&n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if n != 3 {
			t.Fatalf("%s = %d, want 3", f, n)
		}
	}
	var n int64
	if err := sc.QueryRowContext(ctx, `SELECT fcount(x) FROM t`).Scan(&n); err == nil || !strings.Contains(err.Error(), "no state today") {
		t.Fatalf("fcount: %v, want the constructor's error", err)
	}
	if err := sc.QueryRowContext(ctx, `SELECT ncount(x) FROM t`).Scan(&n); err == nil {
		t.Fatal("ncount: a nil state was used")
	}

	for name, impl := range map[string]any{
		"two non-error results": func() (*countImpl, int) { return nil, 0 },
		"three results":         func() (*countImpl, error, error) { return nil, nil, nil },
		"nil function":          (func() *countImpl)(nil),
	} {
		if err := c.RegisterAggregator("bad", impl, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestReflectiveRegistrationFreesName: registering a function or collation
// frees the C copy of its name once SQLite has copied it. It used to be freed
// only when the registration failed, leaking one string per registration on
// every connection a ConnectHook registers on.
func TestReflectiveRegistrationFreesName(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	var freed int
	cNameFreed = func() { freed++ }
	t.Cleanup(func() { cNameFreed = nil })

	if err := c.RegisterFunc("f1", func(x int64) int64 { return x }, true); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterAggregator("a1", func() *runningSum { return &runningSum{} }, true); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterCollation("c1", strings.Compare); err != nil {
		t.Fatal(err)
	}
	if err := c.RegisterWindowFunction("w1", 1, func() WindowAccumulator { return &sumAcc{} }, true); err != nil {
		t.Fatal(err)
	}
	if freed != 4 {
		t.Fatalf("%d of 4 names freed", freed)
	}
}

type sumAcc struct{ s int64 }

func (a *sumAcc) Step(_ *FunctionContext, v []driver.Value) error {
	a.s += v[0].(int64)
	return nil
}

func (a *sumAcc) Inverse(_ *FunctionContext, v []driver.Value) error {
	a.s -= v[0].(int64)
	return nil
}
func (a *sumAcc) Value(*FunctionContext) (driver.Value, error) { return a.s, nil }

// TestFunctionTimeResult: a function returning a time.Time stores it as a
// bound time.Time is stored — text in the connection's _time_format by
// default, an integer under _time_integer_format — so a DATETIME column reads
// it back as a time.Time. It used to store Unix seconds whatever the format,
// for RegisterFunc and RegisterFunction alike, which such a column without
// _inttotime reads back as an int64.
func TestFunctionTimeResult(t *testing.T) {
	ctx := context.Background()
	at := time.Date(1999, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		dsn  string
		want any // what SELECT typeof-agnostic value of the stored column scans as
	}{
		{":memory:", at.Unix()},
		{":memory:?_time_format=sqlite", at.Unix()},
		{":memory:?_time_integer_format=unix", at.Unix()},
		{":memory:?_time_integer_format=unix_milli", at.UnixMilli()},
		{":memory:?_time_integer_format=unix_nano", at.UnixNano()},
	} {
		t.Run(tc.dsn, func(t *testing.T) {
			_, sc, c := withSQLite3Conn(t, tc.dsn)
			if err := c.RegisterFunc("at_reflect", func() time.Time { return at }, true); err != nil {
				t.Fatal(err)
			}
			if err := c.RegisterFunc("at_reflect_ptr", func() *time.Time { return &at }, true); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"at_reflect", "at_reflect_ptr", "at_impl"} {
				var got any
				if err := sc.QueryRowContext(ctx, `SELECT `+f+`()`).Scan(&got); err != nil {
					t.Fatalf("%s: %v", f, err)
				}
				if b, ok := got.([]byte); ok {
					got = string(b)
				}
				if got != tc.want {
					t.Errorf("%s() = %#v, want %#v", f, got, tc.want)
				}
			}
			// Under _time_integer_format the bind side stores the same value.
			if !strings.Contains(tc.dsn, "_time_integer_format") {
				return
			}
			var bound any
			if err := sc.QueryRowContext(ctx, `SELECT ?`, at).Scan(&bound); err != nil {
				t.Fatal(err)
			}
			if b, ok := bound.([]byte); ok {
				bound = string(b)
			}
			if bound != tc.want {
				t.Errorf("bound = %#v, want %#v", bound, tc.want)
			}
		})
	}

	// A DATETIME column with _inttotime reads the stored seconds back as a
	// time.Time.
	_, sc, c := withSQLite3Conn(t, ":memory:?_inttotime=1")
	if err := c.RegisterFunc("at_reflect", func() time.Time { return at }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE e(at DATETIME); INSERT INTO e VALUES (at_reflect())`); err != nil {
		t.Fatal(err)
	}
	var back time.Time
	if err := sc.QueryRowContext(ctx, `SELECT at FROM e`).Scan(&back); err != nil {
		t.Fatal(err)
	}
	if !back.Equal(at) {
		t.Fatalf("read back %v, want %v", back, at)
	}
}

func init() {
	MustRegisterFunction("at_impl", &FunctionImpl{
		NArgs:         0,
		Deterministic: true,
		Scalar: func(*FunctionContext, []driver.Value) (driver.Value, error) {
			return time.Date(1999, 1, 2, 3, 4, 5, 0, time.UTC), nil
		},
	})
}
