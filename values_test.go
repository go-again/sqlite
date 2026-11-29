package sqlite

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

// TestEmptyBlobIsNotNull checks that a zero-length BLOB reads as an empty,
// non-nil []byte: as nil it would scan like SQL NULL, and written back it
// would fail a BLOB NOT NULL constraint.
func TestEmptyBlobIsNotNull(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE b(x BLOB NOT NULL); INSERT INTO b VALUES (x'')`); err != nil {
		t.Fatal(err)
	}

	var got []byte
	if err := db.QueryRow(`SELECT x FROM b`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty BLOB scanned as %#v, want []byte{}", got)
	}
	if _, err := db.Exec(`INSERT INTO b VALUES (?)`, got); err != nil {
		t.Fatalf("writing a scanned empty BLOB back: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM b WHERE x = x'' AND typeof(x) = 'blob'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("empty BLOBs after round trip = %d (err %v), want 2", n, err)
	}

	// NULL still reads as nil.
	var null []byte
	if err := db.QueryRow(`SELECT CAST(NULL AS BLOB)`).Scan(&null); err != nil || null != nil {
		t.Fatalf("NULL scanned as %#v (err %v), want nil", null, err)
	}
}

// TestEmptyBlobInPreUpdateHook checks the pre-update hook reports an empty
// BLOB, old and new, as an empty non-nil []byte, not as NULL.
func TestEmptyBlobInPreUpdateHook(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	ctx := context.Background()
	if _, err := sc.ExecContext(ctx, `CREATE TABLE b(x BLOB NOT NULL); INSERT INTO b VALUES (x'')`); err != nil {
		t.Fatal(err)
	}

	var oldV, newV []any
	c.RegisterPreUpdateHook(func(d SQLitePreUpdateData) {
		if d.Op != sqlite3.SQLITE_UPDATE {
			return
		}
		oldV, newV = make([]any, d.Count()), make([]any, d.Count())
		if err := d.Old(oldV...); err != nil {
			t.Error(err)
		}
		if err := d.New(newV...); err != nil {
			t.Error(err)
		}
	})
	if _, err := sc.ExecContext(ctx, `UPDATE b SET x = zeroblob(0)`); err != nil {
		t.Fatal(err)
	}
	for name, vals := range map[string][]any{"old": oldV, "new": newV} {
		if len(vals) != 1 {
			t.Fatalf("%s row has %d values, want 1", name, len(vals))
		}
		b, ok := vals[0].([]byte)
		if !ok || b == nil || len(b) != 0 {
			t.Errorf("%s empty BLOB = %#v, want []byte{}", name, vals[0])
		}
	}
}

// TestTimeNowRoundTrips checks that a time.Now() value — which carries Go's
// monotonic clock reading — is stored without the process-local " m=+…"
// suffix, so the scanned time finds its own row again in WHERE col = ?.
func TestTimeNowRoundTrips(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE e(ts TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := db.Exec(`INSERT INTO e VALUES (?)`, now); err != nil {
		t.Fatal(err)
	}

	var raw string
	if err := db.QueryRow(`SELECT CAST(ts AS TEXT) FROM e`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "m=") {
		t.Fatalf("stored time %q carries the monotonic clock reading", raw)
	}

	var scanned time.Time
	if err := db.QueryRow(`SELECT ts FROM e`).Scan(&scanned); err != nil {
		t.Fatal(err)
	}
	if !scanned.Equal(now) {
		t.Fatalf("scanned %v, want %v", scanned, now)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM e WHERE ts = ?`, scanned).Scan(&n); err != nil || n != 1 {
		t.Fatalf("WHERE ts = <scanned time> matched %d rows (err %v), want 1", n, err)
	}
}
