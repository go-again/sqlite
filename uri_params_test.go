package sqlite_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqlite "gosqlite.org"
)

// TestOpenURIParams: parameters Config has no field for, a _pragma among them,
// reach the driver alongside Config.Pragmas.
func TestOpenURIParams(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Config{
		Path:         filepath.Join(t.TempDir(), "x.db"),
		Pragmas:      sqlite.Pragmas{ForeignKeys: true},
		MaxOpenConns: 1,
		URIParams: url.Values{
			sqlite.FlagTimezone: {"Asia/Kathmandu"},
			sqlite.FlagPragma:   {"busy_timeout(1234)"},
			sqlite.FlagStrict:   {"1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var busy int
	if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if busy != 1234 {
		t.Fatalf("busy_timeout = %d, want the URIParams value 1234", busy)
	}
	var fk int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want Config.Pragmas' 1", fk)
	}

	if _, err := db.ExecContext(ctx, "CREATE TABLE t (at DATETIME)"); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, "INSERT INTO t VALUES (?)", want); err != nil {
		t.Fatal(err)
	}
	var got time.Time
	if err := db.QueryRowContext(ctx, "SELECT at FROM t").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) || got.Location().String() != "Asia/Kathmandu" {
		t.Fatalf("read back %v (%s), want %v in Asia/Kathmandu", got, got.Location(), want)
	}
}

// TestOpenURIParamsUnknownStrict: under _strict the driver rejects a parameter
// it does not know, and Open reports it.
func TestOpenURIParamsUnknownStrict(t *testing.T) {
	db, err := sqlite.Open(context.Background(), sqlite.Config{
		Path:      filepath.Join(t.TempDir(), "x.db"),
		URIParams: url.Values{sqlite.FlagStrict: {"1"}, "_no_such_flag": {"1"}},
	})
	if err == nil {
		db.Close()
		t.Fatal("Open accepted an unknown parameter under _strict")
	}
	if !strings.Contains(err.Error(), "_no_such_flag") {
		t.Fatalf("err = %v, want it to name the unknown parameter", err)
	}
}

// TestOpenURIParamsRejectsFieldKeys: a parameter with a Config field of its own
// is refused, before anything is created, and the VFSCloser is closed.
func TestOpenURIParamsRejectsFieldKeys(t *testing.T) {
	for key, field := range map[string]string{"mode": "Mode", "cache": "Cache", "vfs": "VFS", sqlite.FlagTxLock: "TxLock"} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			c := &countingCloser{}
			db, err := sqlite.Open(context.Background(), sqlite.Config{
				Path:      path,
				VFSCloser: c,
				URIParams: url.Values{key: {"x"}},
			})
			if err == nil {
				db.Close()
				t.Fatalf("Open accepted URIParams %s", key)
			}
			if !strings.Contains(err.Error(), "Config."+field) {
				t.Fatalf("err = %v, want it to name Config.%s", err, field)
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times, want 1", c.n)
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
			}
		})
	}
}

// TestOpenURIParamsRejectsPragmaOverlap: a pragma set through URIParams, as
// _pragma or a shorthand, and through Config.Pragmas is refused, since the
// driver would apply either value.
func TestOpenURIParamsRejectsPragmaOverlap(t *testing.T) {
	for name, params := range map[string]url.Values{
		"pragma":    {sqlite.FlagPragma: {"main.Busy_Timeout(1)"}},
		"shorthand": {sqlite.FlagTimeout: {"1"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &countingCloser{}
			db, err := sqlite.Open(context.Background(), sqlite.Config{
				Path:      filepath.Join(t.TempDir(), "x.db"),
				Pragmas:   sqlite.Pragmas{BusyTimeout: time.Second},
				VFSCloser: c,
				URIParams: params,
			})
			if err == nil {
				db.Close()
				t.Fatal("Open accepted busy_timeout from both URIParams and Pragmas")
			}
			if !strings.Contains(err.Error(), "pragma busy_timeout") {
				t.Fatalf("err = %v, want it to name busy_timeout", err)
			}
			if c.n != 1 {
				t.Fatalf("VFSCloser closed %d times, want 1", c.n)
			}
		})
	}
}

// TestBuildDSNURIParams: BuildDSN renders URIParams after Config's own
// parameters, keeping the order of repeated _pragma values.
func TestBuildDSNURIParams(t *testing.T) {
	dsn := sqlite.BuildDSN(sqlite.Config{
		Path:      "x.db",
		Pragmas:   sqlite.Pragmas{ForeignKeys: true},
		URIParams: url.Values{sqlite.FlagPragma: {"busy_timeout(10)"}, "immutable": {"1"}},
	})
	_, rawQuery, _ := strings.Cut(dsn, "?")
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("immutable") != "1" {
		t.Fatalf("dsn %q lost immutable", dsn)
	}
	pragmas := q[sqlite.FlagPragma]
	if len(pragmas) != 2 || pragmas[len(pragmas)-1] != "busy_timeout(10)" {
		t.Fatalf("dsn %q: _pragma = %q, want the URIParams value last", dsn, pragmas)
	}
}

// TestConfigValidateURIParams: the checks Open makes on URIParams, through
// Config.Validate, against every spelling that reaches the same setting.
func TestConfigValidateURIParams(t *testing.T) {
	cases := []struct {
		name    string
		pragmas sqlite.Pragmas
		params  url.Values
		want    string // substring of the error; "" means accepted
	}{
		{"nul key reads as vfs", sqlite.Pragmas{}, url.Values{"vfs\x00": {"unix"}}, "NUL"},
		{"nul key reads as mode", sqlite.Pragmas{}, url.Values{"mode\x00x": {"ro"}}, "NUL"},
		{"schema-qualified Extra", sqlite.Pragmas{Extra: map[string]string{"main.busy_timeout": "5000"}}, url.Values{sqlite.FlagTimeout: {"1"}}, "pragma busy_timeout"},
		{"spaced Extra", sqlite.Pragmas{Extra: map[string]string{" busy_timeout": "5000"}}, url.Values{sqlite.FlagTimeout: {"1"}}, "pragma busy_timeout"},
		{"default_cache_size is cache_size", sqlite.Pragmas{CacheSize: -2000}, url.Values{sqlite.FlagPragma: {"default_cache_size(123)"}}, "pragma cache_size"},
		{"twice in URIParams, shorthand and _pragma", sqlite.Pragmas{}, url.Values{sqlite.FlagJournal: {"wal"}, sqlite.FlagPragma: {"journal_mode(truncate)"}}, "more than once"},
		{"twice in URIParams, two shorthands", sqlite.Pragmas{}, url.Values{sqlite.FlagTimeout: {"1"}, sqlite.FlagBusyTimeout: {"2"}}, "more than once"},
		{"twice in one _pragma list", sqlite.Pragmas{}, url.Values{sqlite.FlagPragma: {"cache_size(1)", "CACHE_SIZE(2)"}}, "more than once"},
		{"repeated driver parameter", sqlite.Pragmas{}, url.Values{sqlite.FlagTimezone: {"UTC", "Local"}}, "sets _timezone more than once"},
		{"repeated SQLite parameter", sqlite.Pragmas{}, url.Values{"immutable": {"1", "0"}}, "sets immutable more than once"},
		{"repeated with one value", sqlite.Pragmas{}, url.Values{"nolock": {"1", "1"}}, "sets nolock more than once"},
		{"repeated shorthand", sqlite.Pragmas{}, url.Values{sqlite.FlagTimeout: {"1", "2"}}, "sets _timeout more than once"},
		{"_loc is _timezone", sqlite.Pragmas{}, url.Values{sqlite.FlagLoc: {"auto"}, sqlite.FlagTimezone: {"UTC"}}, "both _loc and _timezone"},
		{"_loc alone", sqlite.Pragmas{}, url.Values{sqlite.FlagLoc: {"auto"}}, ""},
		{"_loc with an empty _timezone list", sqlite.Pragmas{}, url.Values{sqlite.FlagLoc: {"auto"}, sqlite.FlagTimezone: {}}, ""},
		{"distinct time parameters", sqlite.Pragmas{}, url.Values{sqlite.FlagTimezone: {"UTC"}, sqlite.FlagTimeFormat: {"sqlite"}, sqlite.FlagTimeIntegerFormat: {"unix"}, sqlite.FlagIntToTime: {"1"}, sqlite.FlagTextToTime: {"1"}}, ""},
		{"another schema is another setting", sqlite.Pragmas{CacheSize: -2000}, url.Values{sqlite.FlagPragma: {"temp.cache_size(100)"}}, ""},
		{"a bare name only reads", sqlite.Pragmas{JournalMode: sqlite.JournalWAL}, url.Values{sqlite.FlagPragma: {"journal_mode"}}, ""},
		{"distinct pragmas", sqlite.Pragmas{ForeignKeys: true}, url.Values{sqlite.FlagPragma: {"cache_size(1)", "temp_store(memory)"}, sqlite.FlagTimeout: {"1"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := sqlite.Config{Path: "x.db", Pragmas: tc.pragmas, URIParams: tc.params}.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Validate = %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("Validate = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	if err := (sqlite.Config{}).Validate(); err == nil || !strings.Contains(err.Error(), "Path") {
		t.Fatalf("Validate of an empty Config = %v, want the missing Path", err)
	}
}

// TestOpenURIParamsNULKeyRefused: a NUL-suffixed vfs key, which SQLite
// would read as vfs and so route around the Config's VFS, is refused by Open.
func TestOpenURIParamsNULKeyRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := sqlite.Open(context.Background(), sqlite.Config{Path: path, URIParams: url.Values{"vfs\x00": {"unix"}}})
	if err == nil {
		db.Close()
		t.Fatal("Open accepted a NUL-suffixed URIParams key")
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
	}
}

// TestOpenURIParamsSpaceReachesSQLite: a value with a space reaches a parameter
// SQLite parses itself (modeof) as a space, not as "+".
func TestOpenURIParamsSpaceReachesSQLite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a b")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ref := filepath.Join(dir, "ref.db")
	if err := os.WriteFile(ref, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := sqlite.Config{Path: filepath.Join(dir, "x.db"), URIParams: url.Values{"modeof": {ref}}}
	if dsn := sqlite.BuildDSN(cfg); strings.Contains(dsn, "+") || !strings.Contains(dsn, "a%20b") {
		t.Fatalf("BuildDSN = %q, want the space as %%20", dsn)
	}
	db, err := sqlite.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open with modeof under a spaced path: %v", err)
	}
	db.Close()
}
