package vault

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlite "gosqlite.org"
)

// TestOpenRefusesVaultPragmasInURIParams: the pragmas vault applies itself
// (page_size, mmap_size, the journal, auto_vacuum, the busy timeout) are
// refused in Config.URIParams, before anything is created. In the DSN, a
// journal_mode or auto_vacuum would write the header before page_size takes
// hold and lock the page size at SQLite's default.
func TestOpenRefusesVaultPragmasInURIParams(t *testing.T) {
	cases := map[string]url.Values{
		"auto_vacuum pragma":  {sqlite.FlagPragma: {"auto_vacuum(full)"}},
		"auto_vacuum flag":    {sqlite.FlagVacuum: {"incremental"}},
		"journal_mode pragma": {sqlite.FlagPragma: {"journal_mode(wal)"}},
		"journal_mode flag":   {sqlite.FlagJournalMode: {"truncate"}},
		"page_size":           {sqlite.FlagPragma: {"page_size(4096)"}},
		"mmap_size":           {sqlite.FlagPragma: {"main.mmap_size(1048576)"}},
		"busy_timeout":        {sqlite.FlagTimeout: {"1"}},
		"application_id":      {sqlite.FlagPragma: {"application_id(7)"}},
		"user_version":        {sqlite.FlagPragma: {"user_version(3)"}},
		"schema_version":      {sqlite.FlagPragma: {"schema_version(3)"}},
		"incremental_vacuum":  {sqlite.FlagPragma: {"incremental_vacuum(1)"}},
		"encoding":            {sqlite.FlagPragma: {"encoding('UTF-16le')"}},
		// Bare, it still acts; most bare names only read.
		"incremental_vacuum bare": {sqlite.FlagPragma: {"main.incremental_vacuum;"}},
		// SQLite ignores the schema on these.
		"busy_timeout temp": {sqlite.FlagPragma: {"temp.busy_timeout = 1"}},
		"auto_vacuum temp":  {sqlite.FlagPragma: {"temp.auto_vacuum(full)"}},
		"encoding temp":     {sqlite.FlagPragma: {"temp.encoding('UTF-16le')"}},
	}
	for name, params := range cases {
		t.Run(name, func(t *testing.T) {
			for opener, open := range map[string]func(context.Context, sqlite.Config, Options) (*sqlite.DB, error){
				"Open": Open,
				"CompactLogical": func(ctx context.Context, cfg sqlite.Config, opts Options) (*sqlite.DB, error) {
					return nil, CompactLogical(cfg, opts)
				},
			} {
				path := filepath.Join(t.TempDir(), "x.dbz")
				c := &countingCloser{}
				cfg := sqlite.Config{Path: path, URIParams: params}
				if opener == "Open" {
					cfg.VFSCloser = c
				}
				db, err := open(context.Background(), cfg, Options{})
				if err == nil {
					if db != nil {
						db.Close()
					}
					t.Fatalf("%s accepted URIParams %v", opener, params)
				}
				setting, _, _ := strings.Cut(name, " ")
				if want := "vault: Config.URIParams must not set " + setting; !strings.HasPrefix(err.Error(), want) {
					t.Fatalf("%s: err = %v, want it to start with %q", opener, err, want)
				}
				if opener == "Open" {
					if c.n != 1 {
						t.Fatalf("VFSCloser closed %d times, want 1", c.n)
					}
					if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
					}
				}
			}
		})
	}
}

// TestOpenAcceptsOtherURIParams: URIParams that don't touch vault's pragmas
// reach the driver, and the container's page size still holds.
func TestOpenAcceptsOtherURIParams(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, sqlite.Config{
		Path:      filepath.Join(t.TempDir(), "x.dbz"),
		Pragmas:   sqlite.Pragmas{AutoVacuum: sqlite.AutoVacuumFull},
		URIParams: url.Values{sqlite.FlagPragma: {"temp_store(memory)", "user_version"}, sqlite.FlagCacheSize: {"-4321"}, sqlite.FlagTimezone: {"UTC"}},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TABLE t (x)"); err != nil {
		t.Fatal(err)
	}
	var tempStore, pageSize, autoVacuum, cacheSize int
	for q, dst := range map[string]*int{"PRAGMA temp_store": &tempStore, "PRAGMA page_size": &pageSize, "PRAGMA auto_vacuum": &autoVacuum, "PRAGMA cache_size": &cacheSize} {
		if err := db.QueryRowContext(ctx, q).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if tempStore != 2 {
		t.Fatalf("temp_store = %d, want the URIParams memory (2)", tempStore)
	}
	if cacheSize != -4321 {
		t.Fatalf("cache_size = %d, want the URIParams -4321", cacheSize)
	}
	if autoVacuum != 1 {
		t.Fatalf("auto_vacuum = %d, want Config.Pragmas' full (1)", autoVacuum)
	}
	if pageSize <= 4096 {
		t.Fatalf("page_size = %d, want the container's page size", pageSize)
	}
}

// TestOpenersValidateBeforeSetup: a Config that sqlite.Open would refuse is
// refused by every opener before it has any side effect — no working
// directory, no VFS name drawn, no file — with sqlite's own error, and the
// caller's VFSCloser is closed.
func TestOpenersValidateBeforeSetup(t *testing.T) {
	ctx := context.Background()
	// A path OpenSnapshot would inflate: junk, so that reaching the inflation
	// reports a format error instead of the Config's.
	junk := filepath.Join(t.TempDir(), "junk.db.az")
	if err := os.WriteFile(junk, []byte("not a database, not a frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		cfg   sqlite.Config
		want  string
		wraps error
	}{
		"URIParams": {sqlite.Config{URIParams: url.Values{sqlite.FlagTxLock: {"immediate"}}}, "sqlite: Config.URIParams sets _txlock", nil},
		"pragma":    {sqlite.Config{Pragmas: sqlite.Pragmas{Synchronous: "bogus"}}, "sqlite: invalid PRAGMA", sqlite.ErrInvalidPragma},
	} {
		for opener, open := range map[string]func(context.Context, sqlite.Config, Options) (*sqlite.DB, error){
			"Open":         Open,
			"OpenSnapshot": OpenSnapshot,
		} {
			t.Run(name+"/"+opener, func(t *testing.T) {
				tmp := t.TempDir()
				t.Chdir(tmp)
				c := &countingCloser{}
				cfg := tc.cfg
				cfg.Path = junk
				cfg.VFSCloser = c
				// TempDir names a directory that does not exist, so creating the
				// working directory under it would fail with that error instead.
				check := vfsNameProbe(t)
				db, err := open(ctx, cfg, Options{TempDir: filepath.Join(tmp, "missing")})
				if err == nil {
					db.Close()
					t.Fatal("open succeeded, want the Config refused")
				}
				if !strings.HasPrefix(err.Error(), tc.want) {
					t.Fatalf("err = %v, want it to start with %q", err, tc.want)
				}
				if tc.wraps != nil && !errors.Is(err, tc.wraps) {
					t.Fatalf("err = %v, want it to match %v", err, tc.wraps)
				}
				check()
				if _, err := open(ctx, cfg, Options{TempDir: tmp}); err == nil {
					t.Fatal("open succeeded, want the Config refused")
				}
				requireEmptyDir(t, tmp)
				if c.n != 2 {
					t.Fatalf("VFSCloser closed %d times over two opens, want 2", c.n)
				}
			})
		}
	}
}

// TestOpenersRefuseVFSAndModeInURIParams: vault's openers require Config.VFS
// to be empty and an on-disk mode, so they refuse a vfs or mode=memory URI
// parameter in those terms rather than pointing at the Config field.
func TestOpenersRefuseVFSAndModeInURIParams(t *testing.T) {
	for name, tc := range map[string]struct {
		params url.Values
		want   string
	}{
		"vfs":         {url.Values{"vfs": {"unix"}}, "vault: Config.URIParams must not set vfs"},
		"mode=memory": {url.Values{"mode": {"memory"}}, "vault: an on-disk path is required"},
	} {
		for opener, open := range map[string]func(sqlite.Config) (*sqlite.DB, error){
			"Open":         func(cfg sqlite.Config) (*sqlite.DB, error) { return Open(context.Background(), cfg, Options{}) },
			"OpenSnapshot": func(cfg sqlite.Config) (*sqlite.DB, error) { return OpenSnapshot(context.Background(), cfg, Options{}) },
			"CompactLogical": func(cfg sqlite.Config) (*sqlite.DB, error) {
				return nil, CompactLogical(cfg, Options{})
			},
		} {
			t.Run(name+"/"+opener, func(t *testing.T) {
				db, err := open(sqlite.Config{Path: filepath.Join(t.TempDir(), "x.dbz"), URIParams: tc.params})
				if err == nil {
					if db != nil {
						db.Close()
					}
					t.Fatalf("%s accepted URIParams %v", opener, tc.params)
				}
				if !strings.HasPrefix(err.Error(), tc.want) {
					t.Fatalf("err = %v, want it to start with %q", err, tc.want)
				}
			})
		}
	}
	// Any other mode is one Config.Mode takes, so sqlite's advice holds.
	_, err := Open(context.Background(), sqlite.Config{Path: filepath.Join(t.TempDir(), "x.dbz"), URIParams: url.Values{"mode": {"ro"}}}, Options{})
	if err == nil || !strings.Contains(err.Error(), "use Config.Mode") {
		t.Fatalf("mode=ro: err = %v, want the Config.Mode advice", err)
	}
}

// TestCompactLogicalValidatesFirst: CompactLogical refuses a bad Config before
// it creates its temp sibling — here in a directory that does not exist, where
// creating it would fail first.
func TestCompactLogicalValidatesFirst(t *testing.T) {
	err := CompactLogical(sqlite.Config{
		Path:    filepath.Join(t.TempDir(), "missing", "x.dbz"),
		Pragmas: sqlite.Pragmas{Synchronous: "bogus"},
	}, Options{})
	if !errors.Is(err, sqlite.ErrInvalidPragma) {
		t.Fatalf("err = %v, want one matching ErrInvalidPragma", err)
	}
}
