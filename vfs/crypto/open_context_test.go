package crypto_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/crypto"
)

type countingCloser struct{ n int }

func (c *countingCloser) Close() error { c.n++; return nil }

// registeredVFSNames lists every VFS SQLite has registered, walking its list
// from the default. Tests in this package do not run in parallel, so nothing
// registers or unregisters during the walk.
func registeredVFSNames() []string {
	tls := libc.NewTLS()
	defer tls.Close()
	var names []string
	for p := sqlite3.Xsqlite3_vfs_find(tls, 0); p != 0; p = (*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(p)).FpNext {
		names = append(names, libc.GoString((*sqlite3.Tsqlite3_vfs)(unsafe.Pointer(p)).FzName))
	}
	slices.Sort(names)
	return names
}

// TestOpenDoneContext: under a context that is already done, crypto.Open
// returns before it registers a VFS or creates the file, the error matches
// ctx.Err(), and a caller-supplied VFSCloser is closed.
func TestOpenDoneContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	path := filepath.Join(t.TempDir(), "secret.db")
	c := &countingCloser{}
	before := registeredVFSNames()
	db, err := crypto.Open(ctx, sqlite.Config{Path: path, VFSCloser: c}, crypto.Options{Key: make([]byte, 32)})
	if err == nil {
		db.Close()
		t.Fatal("Open succeeded under a done context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want one matching context.Canceled", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Open left a file at cfg.Path (stat: %v)", statErr)
	}
	if after := registeredVFSNames(); !slices.Equal(before, after) {
		t.Fatalf("registered VFSes changed: before %v, after %v", before, after)
	}
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times, want 1", c.n)
	}
}

// TestOpenOwnsCallerVFSCloser: crypto.Open keeps a caller-supplied VFSCloser
// alongside its own VFS — closed once by db.Close after the crypto VFS, and
// closed on an error return.
func TestOpenOwnsCallerVFSCloser(t *testing.T) {
	ctx := context.Background()
	c := &countingCloser{}
	before := registeredVFSNames()
	db, err := crypto.Open(ctx, sqlite.Config{Path: filepath.Join(t.TempDir(), "secret.db"), VFSCloser: c}, crypto.Options{Key: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if c.n != 0 {
		t.Fatalf("VFSCloser closed %d times while the handle is open", c.n)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times by db.Close, want 1", c.n)
	}
	if after := registeredVFSNames(); !slices.Equal(before, after) {
		t.Fatalf("db.Close left a VFS registered: before %v, after %v", before, after)
	}

	c = &countingCloser{}
	if _, err := crypto.Open(ctx, sqlite.Config{Path: filepath.Join(t.TempDir(), "bad.db"), VFSCloser: c}, crypto.Options{Key: []byte("short")}); err == nil {
		t.Fatal("Open accepted a short key")
	}
	if c.n != 1 {
		t.Fatalf("VFSCloser closed %d times on an error return, want 1", c.n)
	}
}

// TestOpenContextNotRetained: cancelling the open's context afterwards leaves
// the encrypted handle usable, including connections opened later.
func TestOpenContextNotRetained(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	db, err := crypto.Open(ctx, sqlite.Config{Path: filepath.Join(t.TempDir(), "secret.db")}, crypto.Options{Key: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cancel()

	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("exec after cancel: %v", err)
	}
	bg := context.Background()
	var conns []interface{ Close() error }
	for range 3 {
		sc, err := db.Conn(bg)
		if err != nil {
			t.Fatalf("new conn after cancel: %v", err)
		}
		var n int
		if err := sc.QueryRowContext(bg, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("query on new conn after cancel: n=%d err=%v", n, err)
		}
		conns = append(conns, sc)
	}
	for _, sc := range conns {
		sc.Close()
	}
}

// TestOpenValidatesBeforeSetup: a Config that sqlite.Open would refuse, or
// that conflicts with the crypto VFS, is refused before crypto.Open builds and
// registers its VFS, and a caller-supplied VFSCloser is closed. The invalid
// key makes reaching New visible: its error would come first.
func TestOpenValidatesBeforeSetup(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  sqlite.Config
		want string
	}{
		"no path":            {sqlite.Config{}, "sqlite: Config.Path is required"},
		"bad URIParams":      {sqlite.Config{Path: "x.db", URIParams: url.Values{sqlite.FlagTxLock: {"immediate"}}}, "sqlite: Config.URIParams sets _txlock"},
		"bad pragma":         {sqlite.Config{Path: "x.db", Pragmas: sqlite.Pragmas{Synchronous: "bogus"}}, "sqlite: invalid PRAGMA"},
		"vfs param":          {sqlite.Config{Path: "x.db", URIParams: url.Values{"vfs": {"unix"}}}, "crypto: Config.URIParams must not set vfs"},
		"mode=memory":        {sqlite.Config{Path: "x.db", URIParams: url.Values{"mode": {"memory"}}}, "crypto: encryption requires an on-disk path"},
		"mode=ro as a param": {sqlite.Config{Path: "x.db", URIParams: url.Values{"mode": {"ro"}}}, "sqlite: Config.URIParams sets mode; use Config.Mode"},
	} {
		for keyName, key := range map[string][]byte{"valid key": make([]byte, 32), "invalid key": []byte("short")} {
			t.Run(name+"/"+keyName, func(t *testing.T) {
				dir := t.TempDir()
				t.Chdir(dir)
				c := &countingCloser{}
				cfg := tc.cfg
				cfg.VFSCloser = c
				before := registeredVFSNames()
				db, err := crypto.Open(context.Background(), cfg, crypto.Options{Key: key})
				if err == nil {
					db.Close()
					t.Fatal("Open succeeded, want the Config refused")
				}
				if !strings.HasPrefix(err.Error(), tc.want) {
					t.Fatalf("err = %v, want it to start with %q", err, tc.want)
				}
				if after := registeredVFSNames(); !slices.Equal(before, after) {
					t.Fatalf("registered VFSes changed: before %v, after %v", before, after)
				}
				if c.n != 1 {
					t.Fatalf("VFSCloser closed %d times, want 1", c.n)
				}
				if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
					t.Fatalf("Open left files behind: %v (%v)", ents, err)
				}
			})
		}
	}
}
