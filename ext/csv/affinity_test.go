package csv_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// A header cell that is an SQL keyword must still make a valid column name.
func TestCSV_KeywordHeaders(t *testing.T) {
	fsys := fstest.MapFS{"k.csv": {Data: []byte("id,order,group,index,default,check,primary,\"q\"\"t\"\n1,2,3,4,5,6,7,8\n")}}
	_, sc := withCSV(t, fsys)
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.k USING csv(filename='k.csv', header=on)`); err != nil {
		t.Fatalf("CREATE with keyword headers: %v", err)
	}
	var order, check, qt string
	if err := sc.QueryRowContext(ctx, `SELECT "order", "check", "q""t" FROM temp.k`).Scan(&order, &check, &qt); err != nil {
		t.Fatal(err)
	}
	if order != "2" || check != "6" || qt != "8" {
		t.Errorf(`"order", "check", "q""t" = %q, %q, %q; want 2, 6, 8`, order, check, qt)
	}
}

// The vtab's typed columns must read a cell the way SQLite's column affinity
// would store it, so a real table with the same declaration is the oracle:
// the affinity comes from the declared type alone, never the column name; a
// column with no type keeps text; and only SQLite's numeric syntax converts.
func TestCSV_AffinityMatchesSQLite(t *testing.T) {
	cells := []string{
		"007", "02134", "7", " 7 ", "-3", "+4", "3.0", "2.5", ".5", "5.", "1e3", "1E-2", "-0",
		"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775808.0", "9223372036854775807.0", "1e999",
		"nan", "NaN", "Infinity", "inf", "0x1p3", "0x10", "1_000", "12abc", "abc", "1.2.3", "e5", ".", "-", "1e", "1e+",
	}
	decls := []struct{ col, decl string }{
		{"point_id", "point_id TEXT"},
		{"zip", "zip"},
		{"n", "n INTEGER"},
		{`"in,t"`, `"in,t" INT`},
		{"r", "r REAL"},
		{"num", "num NUMERIC"},
		{"d", "d DECIMAL(10,2)"},
		{"b", "b BLOB"},
		{"pint", "pint VARCHAR(5)"},
		{"c", "c TEXT NOT NULL DEFAULT 'INT'"},
		{"[int]", "[int] TEXT"},
		{"x", "x DOUBLE PRECISION"},
		{"y", "y CONSTRAINT k NOT NULL"},
		{"z", "z INT, CHECK (z IS NOT NULL OR 1)"},
	}
	ctx := context.Background()
	for _, d := range decls {
		t.Run(d.decl, func(t *testing.T) {
			var data strings.Builder
			for _, c := range cells {
				data.WriteString(`"` + c + `"` + "\n")
			}
			_, sc := withCSV(t, fstest.MapFS{"a.csv": {Data: []byte(data.String())}})
			schema := "CREATE TABLE x(" + d.decl + ")"
			q := fmt.Sprintf(`CREATE VIRTUAL TABLE temp.v USING csv(filename='a.csv', schema='%s')`,
				strings.ReplaceAll(schema, "'", "''"))
			if _, err := sc.ExecContext(ctx, q); err != nil {
				t.Fatalf("create vtab: %v", err)
			}
			if _, err := sc.ExecContext(ctx, strings.Replace(schema, "TABLE x(", "TEMP TABLE oracle(", 1)); err != nil {
				t.Fatalf("create oracle: %v", err)
			}
			for _, c := range cells {
				if _, err := sc.ExecContext(ctx, `INSERT INTO temp.oracle VALUES (?)`, c); err != nil {
					t.Fatal(err)
				}
			}
			got := typedColumn(t, sc, fmt.Sprintf(`SELECT typeof(%[1]s), quote(%[1]s) FROM temp.v ORDER BY rowid`, d.col))
			want := typedColumn(t, sc, fmt.Sprintf(`SELECT typeof(%[1]s), quote(%[1]s) FROM temp.oracle ORDER BY rowid`, d.col))
			if len(got) != len(want) {
				t.Fatalf("got %d rows, want %d", len(got), len(want))
			}
			for i := range cells {
				if got[i] != want[i] {
					t.Errorf("cell %q: vtab %s, SQLite affinity %s", cells[i], got[i], want[i])
				}
			}
		})
	}
}

func typedColumn(t *testing.T, sc *sql.Conn, q string) []string {
	t.Helper()
	rows, err := sc.QueryContext(context.Background(), q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, val string
		if err := rows.Scan(&typ, &val); err != nil {
			t.Fatal(err)
		}
		out = append(out, typ+":"+val)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
