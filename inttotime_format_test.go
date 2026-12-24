package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// TestIntToTimeHonorsIntegerFormat: with _inttotime, an INTEGER in a DATETIME
// column is read in the unit _time_integer_format wrote it in. unix_milli
// used to fall through to the seconds-or-milliseconds heuristic, so a time
// from 1938 to 2001 (below 1e12 ms) came back about 29,000 years off.
func TestIntToTimeHonorsIntegerFormat(t *testing.T) {
	ctx := context.Background()
	for _, at := range []time.Time{
		time.Date(1999, 1, 2, 3, 4, 5, 0, time.UTC),
		time.Date(1960, 6, 7, 8, 9, 10, 0, time.UTC),
		time.Date(2030, 6, 7, 8, 9, 10, 0, time.UTC),
	} {
		for _, format := range []string{"unix", "unix_milli", "unix_micro", "unix_nano"} {
			t.Run(fmt.Sprint(format, " ", at.Year()), func(t *testing.T) {
				db, err := sql.Open("sqlite", ":memory:?_inttotime=1&_time_integer_format="+format)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				db.SetMaxOpenConns(1)
				if _, err := db.ExecContext(ctx, `CREATE TABLE e(at DATETIME)`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO e VALUES (?)`, at); err != nil {
					t.Fatal(err)
				}
				var got time.Time
				if err := db.QueryRowContext(ctx, `SELECT at FROM e`).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if !got.Equal(at) {
					t.Fatalf("read back %v, want %v", got, at)
				}
			})
		}
	}
}

// TestScanTypeMatchesValue: ColumnTypeScanType reports time.Time for an
// INTEGER in a date-typed column only under _inttotime, when Next delivers
// one; it used to report it always, so a scanner allocating by ScanType got
// "storing driver.Value type int64 into type *time.Time". A TIME column is
// not one Next converts, so it is not reported as time.Time either.
func TestScanTypeMatchesValue(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		dsn  string
		decl string
		val  any
		want reflect.Type
	}{
		{":memory:", "DATETIME", int64(915246245), reflect.TypeFor[int64]()},
		{":memory:?_inttotime=1", "DATETIME", int64(915246245), reflect.TypeFor[time.Time]()},
		{":memory:?_inttotime=1", "TIME", int64(1), reflect.TypeFor[int64]()},
		{":memory:?_inttotime=1", "date", int64(1), reflect.TypeFor[time.Time]()},
		{":memory:?_texttotime=1", "TIME", "03:04:05", reflect.TypeFor[string]()},
		{":memory:?_texttotime=1", "TIMESTAMP", "1999-01-02 03:04:05", reflect.TypeFor[time.Time]()},
	} {
		t.Run(tc.dsn+" "+tc.decl, func(t *testing.T) {
			db, err := sql.Open("sqlite", tc.dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.ExecContext(ctx, `CREATE TABLE e(c `+tc.decl+`)`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO e VALUES (?)`, tc.val); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(ctx, `SELECT c FROM e`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatal(rows.Err())
			}
			cts, err := rows.ColumnTypes()
			if err != nil {
				t.Fatal(err)
			}
			if got := cts[0].ScanType(); got != tc.want {
				t.Fatalf("ScanType = %v, want %v", got, tc.want)
			}
			// What ScanType names is what Scan can store.
			dest := reflect.New(tc.want)
			if err := rows.Scan(dest.Interface()); err != nil {
				t.Fatalf("Scan into %v: %v", tc.want, err)
			}
		})
	}
}
