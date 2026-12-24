package decimal_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"gosqlite.org/ext/decimal"
	"gosqlite.org/internal/testhelp"
)

func openDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	testhelp.WithConnectHook(t, decimal.Register)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return context.Background(), db
}

func scalar[T any](t *testing.T, ctx context.Context, db *sql.DB, q string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRowContext(ctx, q, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return v
}

func TestDecimal_ExactArithmetic(t *testing.T) {
	ctx, db := openDB(t)
	cases := []struct{ q, want string }{
		{`SELECT decimal_add('0.1','0.2')`, "0.3"},
		{`SELECT decimal_sub('0.3','0.1')`, "0.2"},
		{`SELECT decimal_mul('0.1','0.1')`, "0.01"},
		{`SELECT decimal_mul('1.5','4')`, "6"},
		{`SELECT decimal('100.500')`, "100.5"},
		{`SELECT decimal_neg('5')`, "-5"},
		{`SELECT decimal_abs('-7.25')`, "7.25"},
		{`SELECT decimal_round('2.567', 2)`, "2.57"},
		{`SELECT decimal_round('2.5', 0)`, "3"},
		{`SELECT decimal_floor('-1.5')`, "-2"},
		{`SELECT decimal_ceil('-1.5')`, "-1"},
		{`SELECT decimal_floor('1.9')`, "1"},
		{`SELECT decimal_ceil('1.1')`, "2"},
	}
	for _, c := range cases {
		if got := scalar[string](t, ctx, db, c.q); got != c.want {
			t.Errorf("%s = %q, want %q", c.q, got, c.want)
		}
	}
}

func TestDecimal_DivisionPrecision(t *testing.T) {
	ctx, db := openDB(t)
	got := scalar[string](t, ctx, db, `SELECT decimal_div('1','3')`)
	if len(got) < 10 || got[:4] != "0.33" {
		t.Errorf("decimal_div('1','3') = %q, want ~0.333…", got)
	}
	if got := scalar[string](t, ctx, db, `SELECT decimal_div('10','4')`); got != "2.5" {
		t.Errorf("decimal_div('10','4') = %q, want 2.5", got)
	}
	var derr string
	if err := db.QueryRowContext(ctx, `SELECT decimal_div('1','0')`).Scan(&derr); err == nil {
		t.Error("decimal_div by zero did not error")
	}
}

func TestDecimal_Cmp(t *testing.T) {
	ctx, db := openDB(t)
	for _, c := range []struct {
		q    string
		want int64
	}{
		{`SELECT decimal_cmp('1.10','1.1')`, 0},
		{`SELECT decimal_cmp('2','10')`, -1},
		{`SELECT decimal_cmp('0.3','0.29')`, 1},
	} {
		if got := scalar[int64](t, ctx, db, c.q); got != c.want {
			t.Errorf("%s = %d, want %d", c.q, got, c.want)
		}
	}
}

func TestDecimal_RealInputRoundTrips(t *testing.T) {
	ctx, db := openDB(t)
	// REAL literals are read as the decimal the user typed, so binary
	// float noise does not leak in.
	if got := scalar[string](t, ctx, db, `SELECT decimal_add(0.1, 0.2)`); got != "0.3" {
		t.Errorf("decimal_add(0.1,0.2) = %q, want 0.3", got)
	}
}

func TestDecimal_NullPropagates(t *testing.T) {
	ctx, db := openDB(t)
	var v any
	if err := db.QueryRowContext(ctx, `SELECT decimal_add('1', NULL)`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != nil {
		t.Errorf("decimal_add('1', NULL) = %v, want NULL", v)
	}
}

func TestDecimal_SumAggregate(t *testing.T) {
	ctx, db := openDB(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE t(v TEXT); INSERT INTO t VALUES ('0.1'),('0.2'),('0.3'),(NULL),('100')`); err != nil {
		t.Fatal(err)
	}
	if got := scalar[string](t, ctx, db, `SELECT decimal_sum(v) FROM t`); got != "100.6" {
		t.Errorf("decimal_sum = %q, want 100.6", got)
	}
}

// Any NULL argument, not only the value, returns NULL, as the package doc
// says.
func TestNullArgumentsReturnNull(t *testing.T) {
	ctx, db := openDB(t)
	for _, q := range []string{
		`SELECT decimal_round('1.25', NULL)`,
		`SELECT decimal_round(NULL, 1)`,
	} {
		var got any
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		if got != nil {
			t.Errorf("%s = %v, want NULL", q, got)
		}
	}
}

// decimal_sum works over a sliding window frame, which removes rows from
// the sum; it used to fail with "aggregate does not support window
// inverse".
func TestDecimal_SumSlidingWindow(t *testing.T) {
	ctx, db := openDB(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE t(i INTEGER, v TEXT); INSERT INTO t VALUES (1,'0.1'),(2,'0.2'),(3,NULL),(4,'0.4'),(5,'1e-30')`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, `SELECT decimal_sum(v) OVER (ORDER BY i ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t ORDER BY i`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []sql.NullString
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("sliding window: %v", err)
	}
	want := []sql.NullString{{String: "0.1", Valid: true}, {String: "0.3", Valid: true}, {String: "0.2", Valid: true}, {String: "0.4", Valid: true}, {String: "0.400000000000000000000000000001", Valid: true}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %v, want %v", i+1, got[i], want[i])
		}
	}
}

// Like SQL's sum(), decimal_sum of no rows, or only NULLs, is NULL; it used
// to be '0'.
func TestDecimal_SumOfNothingIsNull(t *testing.T) {
	ctx, db := openDB(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE t(v TEXT); INSERT INTO t VALUES (NULL), (NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT decimal_sum(v) FROM t`, `SELECT decimal_sum(v) FROM t WHERE 0`} {
		var got any
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != nil {
			t.Errorf("%s = %v, want NULL", q, got)
		}
	}
	var got string
	if err := db.QueryRowContext(ctx, `SELECT decimal_sum(v) FROM (SELECT '-1' AS v UNION ALL SELECT '1')`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "0" {
		t.Errorf("decimal_sum of -1 and 1 = %q, want 0", got)
	}
}

// Inputs must be decimal numbers: big.Rat's own syntax also took base
// prefixes ('0x10' was 16) and fractions ('1/3'). Rounding to zero gives
// zero, not negative zero, and the number of places is bounded.
func TestDecimal_StrictInputAndRounding(t *testing.T) {
	ctx, db := openDB(t)
	for _, q := range []string{
		`SELECT decimal('0x10')`, `SELECT decimal('1/3')`, `SELECT decimal('0b1')`, `SELECT decimal('0o7')`,
		`SELECT decimal('1_000')`, `SELECT decimal('Inf')`, `SELECT decimal('')`, `SELECT decimal('1e')`,
		`SELECT decimal_round('1', 200000000)`,
	} {
		var got any
		if err := db.QueryRowContext(ctx, q).Scan(&got); err == nil {
			t.Errorf("%s succeeded, want an error", q)
		}
	}
	for q, want := range map[string]string{
		`SELECT decimal(' -1.50e2 ')`:       "-150",
		`SELECT decimal('.5')`:              "0.5",
		`SELECT decimal('5.')`:              "5",
		`SELECT decimal('+007')`:            "7",
		`SELECT decimal_round('-0.001', 2)`: "0.00",
		`SELECT decimal_round('-0.4', 0)`:   "0",
		`SELECT decimal_round('-0.5', 0)`:   "-1",
		`SELECT decimal_div('-1', '3e40')`:  "0",
		`SELECT decimal_round('1', 1000)`:   "1." + strings.Repeat("0", 1000),
	} {
		if got := scalar[string](t, ctx, db, q); got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
}
