package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidatePragma(t *testing.T) {
	ok := []string{
		"journal_mode",
		"journal_mode(WAL)",
		"journal_mode = wal",
		"main.journal_mode(wal)",
		"busy_timeout=5000",
		"busy_timeout(5000);",
		"cache_size(-2000)",
		"foreign_keys(on)",
		"foreign_keys=1",
		"synchronous(NORMAL)",
		"secure_delete(fast)",
		"writable_schema(reset)",
		"temp_store(MEMORY)",
		"auto_vacuum(incremental)",
		"mmap_size(268435456)",
		"optimize(0x10002)",
		"encoding('UTF-8')",
		`application_id("42")`,
		"x('a''')",
	}
	for _, v := range ok {
		if err := validatePragma(v); err != nil {
			t.Errorf("validatePragma(%q) = %v, want nil", v, err)
		}
	}

	bad := []string{
		"foreign_keys(1);DROP TABLE t",
		"foreign_keys(1); ATTACH 'x.db' AS x",
		"cache_size=1);DROP TABLE t;--",
		"journal_mode(wal)/**/;DELETE FROM t",
		"journal_mode(bogus)",
		"synchronous(fast)",
		"locking_mode(shared)",
		"busy_timeout(5s)",
		"foreign_keys(maybe)",
		"foreign keys(1)",
		"(1)",
		"journal_mode()",
		"journal_mode(wal) junk",
		"x(1+1)",
		"x(--1)",
		"x(abs(1))",
		"x('unterminated)",
		"x('a' 'b')",
	}
	for _, v := range bad {
		if err := validatePragma(v); !errors.Is(err, ErrInvalidPragma) {
			t.Errorf("validatePragma(%q) = %v, want ErrInvalidPragma", v, err)
		}
	}
}

// seedTable creates path with table t holding one row.
func seedTable(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open(DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES(1)`); err != nil {
		t.Fatal(err)
	}
}

// tableSurvives reports whether table t still exists in path.
func tableSurvives(t *testing.T, path string) bool {
	t.Helper()
	db, err := sql.Open(DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 't'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// TestPragmaInjectionBlocked drives each way a PRAGMA value reaches SQL —
// a raw _pragma, a mattn shorthand, a typed Config field, a Config Extra
// entry and ApplyPragmas — with a second statement appended, and checks the
// open fails with ErrInvalidPragma and the second statement never ran.
func TestPragmaInjectionBlocked(t *testing.T) {
	const drop = "DROP TABLE t"
	dsnCases := map[string]string{
		"raw _pragma":    "_pragma=" + url.QueryEscape("foreign_keys(1);"+drop),
		"shorthand":      "_cache_size=" + url.QueryEscape("1);"+drop+";--"),
		"bool shorthand": "_journal_mode=" + url.QueryEscape("wal);"+drop+";--"),
	}
	for name, query := range dsnCases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			seedTable(t, path)
			db, err := sql.Open(DriverName, "file:"+path+"?"+query)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Ping()
			db.Close()
			if !errors.Is(err, ErrInvalidPragma) {
				t.Fatalf("open = %v, want ErrInvalidPragma", err)
			}
			if !tableSurvives(t, path) {
				t.Fatal("injected statement ran: table t was dropped")
			}
		})
	}

	cfgCases := map[string]Pragmas{
		"Config Extra":       {Extra: map[string]string{"foreign_keys": "1);" + drop + ";--"}},
		"Config JournalMode": {JournalMode: JournalMode("WAL);" + drop + ";--")},
		"Config Extra key":   {Extra: map[string]string{"foreign_keys(1);" + drop + ";--x": "1"}},
	}
	for name, p := range cfgCases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			seedTable(t, path)
			db, err := Open(context.Background(), Config{Path: path, Pragmas: p})
			if err == nil {
				db.Close()
			}
			if !errors.Is(err, ErrInvalidPragma) {
				t.Fatalf("Open = %v, want ErrInvalidPragma", err)
			}
			if !tableSurvives(t, path) {
				t.Fatal("injected statement ran: table t was dropped")
			}

			// The legacy path runs PRAGMA statements through db.Exec.
			raw, err := sql.Open(DriverName, path)
			if err != nil {
				t.Fatal(err)
			}
			err = ApplyPragmas(raw, p)
			raw.Close()
			if !errors.Is(err, ErrInvalidPragma) {
				t.Fatalf("ApplyPragmas = %v, want ErrInvalidPragma", err)
			}
			if !tableSurvives(t, path) {
				t.Fatal("ApplyPragmas ran the injected statement")
			}
		})
	}
}

// TestRejectedDSNLeavesFileUnchanged checks that a DSN rejected for a later
// parameter has not already applied an earlier, persistent PRAGMA.
func TestRejectedDSNLeavesFileUnchanged(t *testing.T) {
	for _, query := range []string{
		"_journal_mode=wal&_txlock=bogus",
		"_journal_mode=wal&_time_format=bogus",
		"_pragma=journal_mode(wal)&_timezone=Not/AZone",
		"_journal_mode=wal&_synchronous=bogus",
		"_pragma=journal_mode(wal)&_pragma=nosuch.cache_size(1)",
	} {
		t.Run(query, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			seedTable(t, path)
			db, err := sql.Open(DriverName, "file:"+path+"?"+query)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Ping()
			db.Close()
			if err == nil {
				t.Fatal("open succeeded, want an error")
			}
			if strings.Contains(query, "nosuch") && !errors.Is(err, ErrInvalidPragma) {
				t.Fatalf("unknown schema = %v, want ErrInvalidPragma", err)
			}

			check, err := sql.Open(DriverName, path)
			if err != nil {
				t.Fatal(err)
			}
			defer check.Close()
			var mode string
			if err := check.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if strings.EqualFold(mode, "wal") {
				t.Fatalf("rejected DSN still converted the file to WAL")
			}
		})
	}
}

// TestShorthandValuesValidated checks that a mattn-style shorthand with a
// value SQLite would silently ignore fails the open under the flag's name.
func TestShorthandValuesValidated(t *testing.T) {
	for _, query := range []string{"_synchronous=bogus", "_busy_timeout=5s", "_locking_mode=shared", "_auto_vacuum=sometimes"} {
		_, err := translateMattnDSN(query)
		if !errors.Is(err, ErrInvalidPragma) {
			t.Errorf("translateMattnDSN(%q) = %v, want ErrInvalidPragma", query, err)
			continue
		}
		if flag := query[:strings.IndexByte(query, '=')]; !strings.Contains(err.Error(), flag) {
			t.Errorf("error %q does not name the flag %s", err, flag)
		}
	}
}

// TestRejectedDSNCreatesNoFile checks that every connection parameter is
// validated before the database file is opened: a rejected DSN for a path
// that does not exist leaves nothing behind.
func TestRejectedDSNCreatesNoFile(t *testing.T) {
	for _, query := range []string{
		"_pragma=synchronous(bogus)",
		"_pragma=x(1)%3Bselect%201",
		"_pragma=nosuch.cache_size(1)",
		"_synchronous=bogus",
		"_txlock=bogus",
		"_time_format=bogus",
		"_stmt_cache_size=-1",
	} {
		t.Run(query, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "new.db")
			db, err := sql.Open(DriverName, "file:"+path+"?"+query)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Ping()
			db.Close()
			if err == nil {
				t.Fatal("open succeeded, want an error")
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("rejected DSN (%v) left a file behind (stat: %v)", err, statErr)
			}
		})
	}
}

// TestBoolShorthandWrapsErrInvalidPragma: a boolean shorthand with a value
// that is not a boolean is an invalid PRAGMA like any other.
func TestBoolShorthandWrapsErrInvalidPragma(t *testing.T) {
	db, err := sql.Open(DriverName, "file:"+filepath.Join(t.TempDir(), "x.db")+"?_fk=maybe")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); !errors.Is(err, ErrInvalidPragma) {
		t.Fatalf("_fk=maybe = %v, want ErrInvalidPragma", err)
	}
}
