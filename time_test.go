package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// TestTime_RoundTripMatrix exercises every supported combination of the
// time-related DSN flags:
//   - _time_format:         "", "sqlite", "datetime"
//   - _time_integer_format: "", "unix", "unix_milli", "unix_micro", "unix_nano"
//   - _timezone:            "", "UTC", "America/New_York"
//
// For each cell, insert a known time, read it back, compare. Per the modernc
// docs, _time_integer_format dominates _time_format when both are set, so
// we just verify the value survives — the exact wire format is the driver's
// internal business.
//
// Precision is set by _time_integer_format: unix → second, unix_milli →
// millisecond, unix_micro → microsecond, unix_nano → nanosecond. Comparing
// at the appropriate granularity catches truncation bugs without flagging
// expected precision loss as a test failure.
func TestTime_RoundTripMatrix(t *testing.T) {
	// Sample time: deliberately not on a second/ms/µs boundary so any of
	// the precision-truncating formats will visibly drop digits.
	sample := time.Date(2026, 5, 26, 14, 30, 45, 123_456_789, time.UTC)

	cases := []struct {
		name              string
		timeFormat        string
		timeIntegerFormat string
		timezone          string
		inttotime         bool // required when reading back integer-stored times
		// resolution of the round-trip we can assert.
		tolerance time.Duration
	}{
		{"default", "", "", "", false, time.Second}, // String() format loses no precision but parses fuzzily
		{"sqlite_text", "sqlite", "", "", false, time.Nanosecond},
		{"datetime_text", "datetime", "", "", false, time.Second},
		{"sqlite_utc", "sqlite", "", "UTC", false, time.Nanosecond},
		{"sqlite_ny", "sqlite", "", "America/New_York", false, time.Nanosecond},
		{"int_unix", "", "unix", "", true, time.Second},
		{"int_milli", "", "unix_milli", "", true, time.Millisecond},
		{"int_micro", "", "unix_micro", "", true, time.Microsecond},
		{"int_nano", "", "unix_nano", "", true, time.Nanosecond},
		{"int_unix_utc", "", "unix", "UTC", true, time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := ":memory:?"
			sep := ""
			add := func(k, v string) {
				if v == "" {
					return
				}
				dsn += sep + k + "=" + v
				sep = "&"
			}
			add("_time_format", tc.timeFormat)
			add("_time_integer_format", tc.timeIntegerFormat)
			add("_timezone", tc.timezone)
			if tc.inttotime {
				add("_inttotime", "1")
			}

			db, err := sql.Open(DriverNameSQLite3, dsn)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, ts DATETIME)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO t (id, ts) VALUES (1, ?)", sample); err != nil {
				t.Fatalf("insert: %v", err)
			}

			var got time.Time
			if err := db.QueryRow("SELECT ts FROM t WHERE id = 1").Scan(&got); err != nil {
				t.Fatalf("scan: %v", err)
			}

			diff := got.Sub(sample)
			if diff < 0 {
				diff = -diff
			}
			if diff > tc.tolerance {
				t.Errorf("time round-trip diff=%v exceeds tolerance %v\n want %s\n got  %s",
					diff, tc.tolerance, sample.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano))
			}
		})
	}
}

// TestTime_InttotimeReadsBackInts checks the _inttotime=1 path: a raw
// int64 stored in a temporally-typed column (DATE / DATETIME / TIMESTAMP)
// reads back as a time.Time. This is the canonical "store times as Unix
// integers" workflow where some rows arrived as int and we still want
// them surfaced uniformly as time.Time.
//
// Note: _inttotime only activates for columns whose decltype is one of
// DATE / DATETIME / TIMESTAMP / TIME (the modernc driver sniffs decltype
// to decide whether to attempt the conversion). A bare INTEGER column
// won't be converted even with _inttotime=1.
func TestTime_InttotimeReadsBackInts(t *testing.T) {
	dsn := ":memory:?_inttotime=1"
	db, err := sql.Open(DriverNameSQLite3, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, ts DATETIME)"); err != nil {
		t.Fatal(err)
	}
	// Insert a raw Unix second value.
	unix := int64(1_700_000_000) // 2023-11-14T22:13:20Z
	if _, err := db.Exec("INSERT INTO t (id, ts) VALUES (1, ?)", unix); err != nil {
		t.Fatal(err)
	}

	var got time.Time
	if err := db.QueryRow("SELECT ts FROM t WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("scan as time.Time: %v", err)
	}
	if got.Unix() != unix {
		t.Errorf("inttotime read got Unix=%d, want %d", got.Unix(), unix)
	}
}

// TestTime_DefaultLayoutRoundTripsAnyZone pins that a time written in the
// default (time.Time.String) layout reads back as the same instant, whatever
// its zone. Go's MST layout element only accepts abbreviation-shaped names,
// so a lowercase name ("plus2") or an unnamed fixed zone (String prints the
// offset twice: "+0200 +0200") used to come back as a string that could not
// be scanned into a time, and a zone named "UTC" read back as UTC whatever
// its offset. _timezone=Asia/Kathmandu converts every write to "+0545 +0545"
// text, so the reads under it all take the numeric-offset path.
func TestTime_DefaultLayoutRoundTripsAnyZone(t *testing.T) {
	dubai, err := time.LoadLocation("Asia/Dubai") // abbreviation "+04"
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	zones := []*time.Location{
		time.UTC,
		time.Local,
		time.FixedZone("PST", -8*3600),
		time.FixedZone("plus2", 2*3600),
		time.FixedZone("UTC", 2*3600),
		time.FixedZone("", 2*3600),
		time.FixedZone("", -7*3600),
		time.FixedZone("", -(5*3600 + 30*60)),
		time.FixedZone("", 5*3600+30*60),
		dubai,
	}
	nanos := []int{0, 123_456_789}

	for _, tz := range []string{"", "UTC", "Asia/Kathmandu"} {
		dsn := ":memory:"
		if tz != "" {
			dsn += "?_timezone=" + tz
		}
		db, err := sql.Open(DriverNameSQLite3, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, ts DATETIME)"); err != nil {
			t.Fatal(err)
		}

		for _, loc := range zones {
			for _, ns := range nanos {
				want := time.Date(2026, 3, 4, 5, 6, 7, ns, loc)
				name := fmt.Sprintf("tz=%q/%s", tz, want.Format("-0700 MST .000000000"))
				t.Run(name, func(t *testing.T) {
					if _, err := db.Exec("DELETE FROM t"); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("INSERT INTO t (id, ts) VALUES (1, ?)", want); err != nil {
						t.Fatalf("insert: %v", err)
					}

					var got time.Time
					if err := db.QueryRow("SELECT ts FROM t").Scan(&got); err != nil {
						t.Fatalf("scan *time.Time: %v", err)
					}
					if !got.Equal(want) {
						t.Errorf("*time.Time: got %v, want %v", got, want)
					}

					var nt sql.NullTime
					if err := db.QueryRow("SELECT ts FROM t").Scan(&nt); err != nil {
						t.Fatalf("scan sql.NullTime: %v", err)
					}
					if !nt.Valid || !nt.Time.Equal(want) {
						t.Errorf("sql.NullTime: got %+v, want %v", nt, want)
					}

					// The stored text is stable for the same instant, so
					// binding it again finds the row.
					var n int
					if err := db.QueryRow("SELECT count(*) FROM t WHERE ts = ?", want).Scan(&n); err != nil {
						t.Fatal(err)
					}
					if n != 1 {
						t.Errorf("WHERE ts = ? matched %d rows, want 1", n)
					}
				})
			}
		}
	}
}

// TestTime_ReadsStoredDefaultLayoutText scans text already stored in the
// default layout (by any earlier write) as SQL literals, including zone
// names Go's MST element rejects, and checks that strings which only look
// similar stay strings.
func TestTime_ReadsStoredDefaultLayoutText(t *testing.T) {
	db, err := sql.Open(DriverNameSQLite3, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, ts DATETIME)"); err != nil {
		t.Fatal(err)
	}

	times := []struct {
		text string
		want time.Time
	}{
		{"2026-03-04 05:06:07 +0200 plus2", time.Date(2026, 3, 4, 3, 6, 7, 0, time.UTC)},
		{"2026-03-04 05:06:07 +0200 +0200", time.Date(2026, 3, 4, 3, 6, 7, 0, time.UTC)},
		{"2026-03-04 05:06:07.5 -0530 -0530", time.Date(2026, 3, 4, 10, 36, 7, 500_000_000, time.UTC)},
		{"2026-03-04 05:06:07 +0000 UTC", time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)},
		{"2026-03-04 05:06:07 +0400 +04", time.Date(2026, 3, 4, 1, 6, 7, 0, time.UTC)},
		{"2026-03-04 05:06:07.123 +0200 plus2 m=+0.000123", time.Date(2026, 3, 4, 3, 6, 7, 123_000_000, time.UTC)},
		{"2026-03-04 05:06:07 +0200 UTC", time.Date(2026, 3, 4, 3, 6, 7, 0, time.UTC)}, // Go alone would read this as 05:06:07 UTC
	}
	for _, tc := range times {
		t.Run(tc.text, func(t *testing.T) {
			if _, err := db.Exec("DELETE FROM t"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO t (id, ts) VALUES (1, '" + tc.text + "')"); err != nil {
				t.Fatal(err)
			}
			var got time.Time
			if err := db.QueryRow("SELECT ts FROM t").Scan(&got); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if !got.Equal(tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
			var nt sql.NullTime
			if err := db.QueryRow("SELECT ts FROM t").Scan(&nt); err != nil {
				t.Fatalf("scan sql.NullTime: %v", err)
			}
			if !nt.Valid || !nt.Time.Equal(tc.want) {
				t.Errorf("sql.NullTime: got %+v, want %v", nt, tc.want)
			}
		})
	}

	notTimes := []string{
		"2026-03-04 05:06:07 plus2",     // no numeric offset
		"2026-03-04 05:06:07 +0200",     // offset alone: not a layout the driver writes
		"2026-03-04 05:06:07 +02 plus2", // offset is not ±hhmm
		"2026-03-04 05:06:07 +0200 ",    // empty zone name
		"2026-03-04 05:06:07 +0200 to 2026-03-05 05:06:07 +0200",
		"2026-03-04 05:06:07 +0200 UTC trailing",
		"2026-03-04 05:06:07 +0200 note: param=5",
		"hello +0200 plus2",
		"2026-03-04T05:06:07 +0200 plus2",  // not the String() date-time separator
		"2026-03-04 05:06:07 +02x0 plus2",  // offset digits
		"2026-03-04 05:06:07 +2500 plus2",  // offset hour out of range
		"2026-03-04  05:06:07 +0200 plus2", // doubled separator
	}
	for _, s := range notTimes {
		t.Run("not/"+s, func(t *testing.T) {
			if _, err := db.Exec("DELETE FROM t"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO t (id, ts) VALUES (1, ?)", s); err != nil {
				t.Fatal(err)
			}
			var got any
			if err := db.QueryRow("SELECT ts FROM t").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if _, isTime := got.(time.Time); isTime {
				t.Errorf("%q parsed as time %v, want it left as text", s, got)
			}
		})
	}
}

// TestTime_ReadsStoredDefaultLayoutTextInTimezone checks that _timezone
// converts a numeric-offset read the same way it converts a named one.
func TestTime_ReadsStoredDefaultLayoutTextInTimezone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	db, err := sql.Open(DriverNameSQLite3, ":memory:?_timezone=America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, ts DATETIME)"); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 3, 4, 3, 6, 7, 0, time.UTC)
	for _, text := range []string{
		"2026-03-04 05:06:07 +0200 plus2",
		"2026-03-04 05:06:07 +0200 +0200",
		"2026-03-04 05:06:07 +0200 EET",
	} {
		t.Run(text, func(t *testing.T) {
			if _, err := db.Exec("DELETE FROM t"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO t (id, ts) VALUES (1, '" + text + "')"); err != nil {
				t.Fatal(err)
			}
			var got time.Time
			if err := db.QueryRow("SELECT ts FROM t").Scan(&got); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if !got.Equal(want) || got.Location().String() != ny.String() {
				t.Errorf("got %v (%v), want %v in %v", got, got.Location(), want, ny)
			}
		})
	}
}

// TestTime_RegisterFuncReadsDefaultLayout checks that a reflective
// RegisterFunc function taking a time.Time accepts a DATETIME value stored
// in the default layout, as a scan does.
func TestTime_RegisterFuncReadsDefaultLayout(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	ctx := context.Background()
	if err := c.RegisterFunc("unix_of", func(t time.Time) int64 { return t.Unix() }, true); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, "CREATE TABLE t (id INTEGER PRIMARY KEY, ts DATETIME)"); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 3, 4, 5, 6, 7, 0, time.FixedZone("plus2", 2*3600))
	if _, err := sc.ExecContext(ctx, "INSERT INTO t (id, ts) VALUES (1, ?), (2, '2026-03-04 05:06:07.5 +0200 +0200 m=+0.1')", want); err != nil {
		t.Fatal(err)
	}
	rows, err := sc.QueryContext(ctx, "SELECT unix_of(ts) FROM t ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var got int64
		if err := rows.Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want.Unix() {
			t.Errorf("unix_of(ts) = %d, want %d", got, want.Unix())
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
