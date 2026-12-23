package vault

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// pragmaOn reads one PRAGMA value on conn.
func pragmaOn(t *testing.T, conn interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string) string {
	t.Helper()
	var s string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&s); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return s
}

// TestOpenHeaderPragmasKeepAutoVacuum: a header-writing pragma in
// Config.Pragmas.Extra takes effect on a new database together with
// AutoVacuum, on every pooled connection and after a reopen that asks for
// neither. Run from the DSN, it would write the header first and leave
// auto_vacuum at 0.
func TestOpenHeaderPragmasKeepAutoVacuum(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		key, value string
		read       string // the pragma that reads the setting back; "" if none does
		want       string
	}{
		{"application_id", "7", "application_id", "7"},
		{"user_version", "7", "user_version", "7"},
		{" Main.User_Version ", "7", "user_version", "7"},
		{"schema_version", "70", "schema_version", "71"}, // CREATE TABLE adds one
		{"default_cache_size", "77", "cache_size", "77"},
		{"incremental_vacuum", "1", "", ""},
		{"legacy_file_format", "1", "", ""},
	} {
		for _, journal := range []sqlite.JournalMode{sqlite.JournalDelete, sqlite.JournalWAL} {
			t.Run(tc.key+"/"+string(journal), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "x.dbz")
				db, err := Open(ctx, sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{
					AutoVacuum:  sqlite.AutoVacuumFull,
					JournalMode: journal,
					Extra:       map[string]string{tc.key: tc.value},
				}}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				check := func(conn interface {
					QueryRowContext(context.Context, string, ...any) *sql.Row
				}, where string) {
					t.Helper()
					if got := pragmaOn(t, conn, "auto_vacuum"); got != "1" {
						t.Errorf("%s: auto_vacuum = %s, want 1 (FULL)", where, got)
					}
					if got := pragmaOn(t, conn, "page_size"); got != "65536" {
						t.Errorf("%s: page_size = %s, want the container's 65536", where, got)
					}
					if got := pragmaOn(t, conn, "journal_mode"); !strings.EqualFold(got, string(journal)) {
						t.Errorf("%s: journal_mode = %s, want %s", where, got, journal)
					}
					if tc.read != "" {
						if got := pragmaOn(t, conn, tc.read); got != tc.want {
							t.Errorf("%s: %s = %s, want %s", where, tc.read, got, tc.want)
						}
					}
				}
				mustExec(t, db, `CREATE TABLE t(x)`)
				first, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer first.Close()
				second, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer second.Close()
				check(first, "first connection")
				check(second, "second connection")
				first.Close()
				second.Close()
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}

				db, err = Open(ctx, sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{JournalMode: journal}}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				check(db, "reopen")
			})
		}
	}
}

// TestOpenHeaderPragmasRunOnce: a header-writing pragma in Extra runs once per
// open, so a value the application sets later is not reset by the next pooled
// connection.
func TestOpenHeaderPragmasRunOnce(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, sqlite.Config{
		Path:    filepath.Join(t.TempDir(), "x.dbz"),
		Pragmas: sqlite.Pragmas{Extra: map[string]string{"user_version": "7"}},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := first.ExecContext(ctx, `PRAGMA user_version = 8`); err != nil {
		t.Fatal(err)
	}
	second, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if got := pragmaOn(t, second, "user_version"); got != "8" {
		t.Fatalf("user_version = %s after a second connection opened, want the later 8", got)
	}
}

// TestOpenHeaderPragmasExistingDatabase: on an existing database a
// header-writing pragma in Extra is applied by a writable open, skipped by a
// read-only one, and carried into CompactLogical's rebuilt file.
func TestOpenHeaderPragmasExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.dbz")
	withVersion := func(v string) sqlite.Pragmas {
		return sqlite.Pragmas{Extra: map[string]string{"user_version": v}}
	}
	version := func(cfg sqlite.Config) string {
		t.Helper()
		cfg.Path = path
		db, err := Open(ctx, cfg, Options{})
		if err != nil {
			t.Fatalf("Open(%+v): %v", cfg, err)
		}
		defer db.Close()
		return pragmaOn(t, db, "user_version")
	}

	db, err := Open(ctx, sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{AutoVacuum: sqlite.AutoVacuumFull}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(x)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if got := version(sqlite.Config{Pragmas: withVersion("3")}); got != "3" {
		t.Fatalf("writable reopen: user_version = %s, want 3", got)
	}
	if got := version(sqlite.Config{Mode: sqlite.ModeReadOnly, Pragmas: withVersion("4")}); got != "3" {
		t.Fatalf("read-only reopen: user_version = %s, want the stored 3", got)
	}
	if err := CompactLogical(sqlite.Config{Path: path, Pragmas: withVersion("5")}, Options{}); err != nil {
		t.Fatalf("CompactLogical: %v", err)
	}
	if got := version(sqlite.Config{}); got != "5" {
		t.Fatalf("after CompactLogical: user_version = %s, want 5", got)
	}
}

// TestOpenRefusesPragmasInExtra: a pragma vault applies itself, or one it
// cannot apply, is refused in Config.Pragmas.Extra before anything is created,
// with an error naming it, instead of being overwritten.
func TestOpenRefusesPragmasInExtra(t *testing.T) {
	for name, tc := range map[string]struct {
		pragmas sqlite.Pragmas
		want    string
	}{
		"page_size":         {sqlite.Pragmas{Extra: map[string]string{"page_size": "4096"}}, "Options.PageSize"},
		"main.page_size":    {sqlite.Pragmas{Extra: map[string]string{"Main.Page_Size": "4096"}}, "Options.PageSize"},
		"mmap_size":         {sqlite.Pragmas{Extra: map[string]string{"mmap_size": "1048576"}}, "mmap_size"},
		"journal_mode":      {sqlite.Pragmas{Extra: map[string]string{"journal_mode": "wal"}}, "Config.Pragmas.JournalMode"},
		"auto_vacuum":       {sqlite.Pragmas{Extra: map[string]string{"auto_vacuum": "full"}}, "Config.Pragmas.AutoVacuum"},
		"busy_timeout":      {sqlite.Pragmas{Extra: map[string]string{"busy_timeout": "10000"}}, "Config.Pragmas.BusyTimeout"},
		"temp.busy_timeout": {sqlite.Pragmas{Extra: map[string]string{"temp.busy_timeout": "1"}}, "Config.Pragmas.BusyTimeout"},
		"temp.page_size":    {sqlite.Pragmas{Extra: map[string]string{"temp.page_size": "4096"}}, "Options.PageSize"},
		"temp.auto_vacuum":  {sqlite.Pragmas{Extra: map[string]string{"temp.auto_vacuum": "full"}}, "Config.Pragmas.AutoVacuum"},
		"two spellings":     {sqlite.Pragmas{Extra: map[string]string{"user_version": "7", "main.user_version": "8"}}, "user_version more than once"},
		"both cache sizes": {sqlite.Pragmas{CacheSize: -2000, Extra: map[string]string{"default_cache_size": "77"}},
			"default_cache_size"},
		"both cache sizes in Extra": {sqlite.Pragmas{Extra: map[string]string{"cache_size": "-2000", "main.default_cache_size": "77"}},
			"default_cache_size"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.dbz")
			c := &countingCloser{}
			db, err := Open(context.Background(), sqlite.Config{Path: path, Pragmas: tc.pragmas, VFSCloser: c}, Options{})
			if err == nil {
				db.Close()
				t.Fatalf("Open accepted %+v", tc.pragmas)
			}
			if !strings.HasPrefix(err.Error(), "vault: Config.Pragmas") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a vault: Config.Pragmas error naming %s", err, tc.want)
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

// TestOpenLeavesTempPragmasPerConnection: a pragma addressed to the temp
// schema is not the main database's header, so it stays a connection setting.
func TestOpenLeavesTempPragmasPerConnection(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, sqlite.Config{
		Path:    filepath.Join(t.TempDir(), "x.dbz"),
		Pragmas: sqlite.Pragmas{Extra: map[string]string{"temp.user_version": "9"}},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := range 2 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if got := pragmaOn(t, conn, "temp.user_version"); got != "9" {
			t.Fatalf("connection %d: temp.user_version = %s, want 9", i, got)
		}
		if got := pragmaOn(t, conn, "user_version"); got != "0" {
			t.Fatalf("connection %d: user_version = %s, want 0", i, got)
		}
	}
}

// TestOpenEncodingOnEveryConnection: encoding is stored by whichever
// connection first writes the database, so it stays a setting of every pooled
// connection. From Pragmas.Extra or URIParams, a table created on a connection
// other than the one that ran vault's setup still gets it, alongside
// AutoVacuum, a header pragma and the container's page size.
func TestOpenEncodingOnEveryConnection(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range map[string]sqlite.Config{
		"Extra":         {Pragmas: sqlite.Pragmas{Extra: map[string]string{"encoding": "'UTF-16le'", "application_id": "7"}}},
		"temp in Extra": {Pragmas: sqlite.Pragmas{Extra: map[string]string{"temp.encoding": "'UTF-16le'", "application_id": "7"}}},
		"URIParams": {
			Pragmas:   sqlite.Pragmas{Extra: map[string]string{"application_id": "7"}},
			URIParams: url.Values{sqlite.FlagPragma: {"encoding('UTF-16le')"}},
		},
	} {
		for _, journal := range []sqlite.JournalMode{sqlite.JournalDelete, sqlite.JournalWAL} {
			t.Run(name+"/"+string(journal), func(t *testing.T) {
				cfg.Path = filepath.Join(t.TempDir(), "x.dbz")
				cfg.Pragmas.AutoVacuum = sqlite.AutoVacuumFull
				cfg.Pragmas.JournalMode = journal
				db, err := Open(ctx, cfg, Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				// Hold the setup connection so the table is created on another.
				held, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer held.Close()
				other, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if _, err := other.ExecContext(ctx, `CREATE TABLE t(x)`); err != nil {
					t.Fatal(err)
				}
				for _, conn := range []*sql.Conn{held, other} {
					for pragma, want := range map[string]string{"encoding": "UTF-16le", "auto_vacuum": "1", "application_id": "7", "page_size": "65536"} {
						if got := pragmaOn(t, conn, pragma); got != want {
							t.Errorf("%s = %s, want %s", pragma, got, want)
						}
					}
				}
			})
		}
	}
}

// TestOpenHeaderPragmasUnderQueryOnly: query_only is for the caller's own
// statements, so it does not stop the setup, and it is in force on every
// connection afterwards.
func TestOpenHeaderPragmasUnderQueryOnly(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, sqlite.Config{
		Path: filepath.Join(t.TempDir(), "x.dbz"),
		Pragmas: sqlite.Pragmas{
			AutoVacuum: sqlite.AutoVacuumFull,
			Extra:      map[string]string{"query_only": "1", "application_id": "7", "user_version": "8"},
		},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := range 2 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for name, want := range map[string]string{"auto_vacuum": "1", "application_id": "7", "user_version": "8", "query_only": "1"} {
			if got := pragmaOn(t, conn, name); got != want {
				t.Errorf("connection %d: %s = %s, want %s", i, name, got, want)
			}
		}
	}
}

// TestOpenSkipsSetupForReadOnlyRecipient: a recipient without a writer identity
// can't commit, so its open skips the header-writing setup as a read-only one
// does, instead of failing and leaving a journal behind — whichever journal mode
// the writer left the file in.
func TestOpenSkipsSetupForReadOnlyRecipient(t *testing.T) {
	ctx := context.Background()
	master, masterID, err := keyring.GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	member, memberID, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	trust := []keyring.MasterRecipient{master}
	writer := Options{
		Masters:    trust,
		SignWith:   masterID,
		Writers:    []keyring.WriterRecipient{master},
		WriteAs:    masterID,
		Recipients: []keyring.Recipient{member},
	}
	reader := Options{Identities: []keyring.Identity{memberID}, Masters: trust}
	for _, journal := range []sqlite.JournalMode{sqlite.JournalDelete, sqlite.JournalWAL} {
		t.Run(string(journal), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.dbz")
			db, err := Open(ctx, sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{JournalMode: journal, Extra: map[string]string{"user_version": "3"}}}, writer)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `CREATE TABLE t(x)`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for _, p := range []sqlite.Pragmas{
				{Extra: map[string]string{"user_version": "7"}},
				{AutoVacuum: sqlite.AutoVacuumFull},
				{JournalMode: sqlite.JournalWAL},
				{},
			} {
				db, err := Open(ctx, sqlite.Config{Path: path, Pragmas: p}, reader)
				if err != nil {
					t.Fatalf("Open(%+v): %v", p, err)
				}
				if got := pragmaOn(t, db, "user_version"); got != "3" {
					t.Errorf("Open(%+v): user_version = %s, want the stored 3", p, got)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("Open(%+v) left a journal (stat: %v)", p, err)
				}
			}
		})
	}
}

// TestCompactLogicalUnderQueryOnly: query_only does not stop CompactLogical,
// whose statements are its own, from rebuilding the file and carrying a header
// pragma into it.
func TestCompactLogicalUnderQueryOnly(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range map[string]sqlite.Config{
		"Extra": {Pragmas: sqlite.Pragmas{Extra: map[string]string{"query_only": "1", "user_version": "7"}}},
		"URIParams": {
			Pragmas:   sqlite.Pragmas{Extra: map[string]string{"user_version": "7"}},
			URIParams: url.Values{sqlite.FlagQueryOnly: {"1"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.dbz")
			db, err := Open(ctx, sqlite.Config{Path: path}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `CREATE TABLE t(x); INSERT INTO t VALUES (1)`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.Path = path
			if err := CompactLogical(cfg, Options{}); err != nil {
				t.Fatalf("CompactLogical: %v", err)
			}
			db, err = Open(ctx, sqlite.Config{Path: path}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if got := pragmaOn(t, db, "user_version"); got != "7" {
				t.Errorf("user_version = %s, want 7", got)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
				t.Errorf("rows = (%d, %v), want 1", n, err)
			}
		})
	}
}
