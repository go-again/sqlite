package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// seedVault creates a container at a fresh path holding a table that spans many
// pages, and returns the path.
func seedVault(t *testing.T, opts Options) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seed.vault")
	opts.PageSize = 4096
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 60)
		INSERT INTO t SELECT i, randomblob(1000) FROM n`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// readVault opens the container and reads every row of [seedVault]'s table. It
// reports whether the error came from the open or from the query.
func readVault(path string, opts Options) (atOpen bool, err error) {
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		return true, err
	}
	defer db.Close()
	var n int
	return false, db.QueryRow(`SELECT count(*) FROM t WHERE length(v) = 1000`).Scan(&n)
}

// loadAtRest loads the closed container at path without SQLite, for a test to
// inspect.
func loadAtRest(t *testing.T, path string, opts Options) *container {
	t.Helper()
	kc, err := keyConfigFromOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newContainerOver(fileBacking{f}, true, defaultBlockSize, defaultPageSize, defaultSegEntries, CompressionNone, kc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.back.Close() })
	return c
}

// flipByte inverts the byte at off in the file at path.
func flipByte(t *testing.T, path string, off uint64) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[off] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writerOptions returns the options that create a writer-signed container and
// the ones its read-only member opens it with.
func writerOptions(t *testing.T) (create, read Options) {
	t.Helper()
	master, masterID, err := keyring.GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	reader, readerID, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	masters := []keyring.MasterRecipient{master}
	return Options{
			Masters:    masters,
			SignWith:   masterID,
			Writers:    []keyring.WriterRecipient{master},
			WriteAs:    masterID,
			Recipients: []keyring.Recipient{reader},
		},
		Options{Identities: []keyring.Identity{readerID}, Masters: masters}
}

// TestDamagedPage: a page whose stored bytes changed is reported as what it is,
// at the open for the first page and at the query for a later one: ErrTampered
// in an authenticated container, SQLITE_IOERR_DATA in any other. SQLite must not
// see it as zeros, which it calls a foreign or malformed database.
func TestDamagedPage(t *testing.T) {
	key := randKey(t)
	writerCreate, writerRead := writerOptions(t)
	for _, tc := range []struct {
		name         string
		create, read Options
		code         int
	}{
		{"authenticated", Options{Key: key, Authenticate: true}, Options{Key: key, Authenticate: true}, sqlite.SQLITE_IOERR_AUTH},
		{"authenticated, reopened with the key alone", Options{Key: key, Authenticate: true}, Options{Key: key}, sqlite.SQLITE_IOERR_AUTH},
		{"writer-signed", writerCreate, writerRead, sqlite.SQLITE_IOERR_AUTH},
		{"encrypted only", Options{Key: key}, Options{Key: key}, sqlite.SQLITE_IOERR_DATA},
		{"plain", Options{}, Options{}, sqlite.SQLITE_IOERR_DATA},
		{"compressed", Options{Level: CompressionDefault}, Options{}, sqlite.SQLITE_IOERR_DATA},
	} {
		for _, page := range []int{0, 5} {
			t.Run(tc.name+map[int]string{0: "/first page", 5: "/later page"}[page], func(t *testing.T) {
				path := seedVault(t, tc.create)
				if _, err := readVault(path, tc.read); err != nil {
					t.Fatalf("intact container: %v", err)
				}
				flipByte(t, path, loadAtRest(t, path, tc.read).dir[page].physOffset+20)

				atOpen, err := readVault(path, tc.read)
				if atOpen != (page == 0) {
					t.Errorf("failed at open = %v (%v)", atOpen, err)
				}
				var se *sqlite.Error
				if !errors.As(err, &se) || se.ExtendedCode() != tc.code {
					t.Errorf("error = %v, want extended code %d", err, tc.code)
				}
				if got, want := errors.Is(err, ErrTampered), tc.code == sqlite.SQLITE_IOERR_AUTH; got != want {
					t.Errorf("errors.Is(%v, ErrTampered) = %v, want %v", err, got, want)
				}
			})
		}
	}
}

// TestTamperedReloadByPool: once every pooled connection has closed, the next one
// loads the container again. Damage it finds then, in the directory as in a page,
// is ErrTampered as it is from Open.
func TestTamperedReloadByPool(t *testing.T) {
	opts := Options{Key: randKey(t), Authenticate: true}
	path := seedVault(t, opts)
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxIdleConns(0) // close each connection as it is returned
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 60 {
		t.Fatalf("intact container: count = %d, %v", n, err)
	}
	flipByte(t, path, loadAtRest(t, path, opts).segIndex[0].physOffset)
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); !errors.Is(err, ErrTampered) {
		t.Fatalf("query over a tampered directory = %v, want ErrTampered", err)
	}
}

// TestDamagedPageOffline: the operations that read pages without SQLite report a
// tampered one as ErrTampered too, and leave the file as it was.
func TestDamagedPageOffline(t *testing.T) {
	opts := Options{Key: randKey(t), Authenticate: true}
	path := seedVault(t, opts)
	flipByte(t, path, loadAtRest(t, path, opts).dir[5].physOffset+20)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := sqlite.Config{Path: path}
	for name, op := range map[string]func() error{
		"Compact":        func() error { return Compact(cfg, opts) },
		"CompactLogical": func() error { return CompactLogical(cfg, opts) },
		"Snapshot":       func() error { return Snapshot(path+".copy", path, opts, opts) },
	} {
		if err := op(); !errors.Is(err, ErrTampered) {
			t.Errorf("%s = %v, want ErrTampered", name, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("the container changed")
	}
}

// unreadableAt is a backing whose reads at one offset fail.
type unreadableAt struct {
	backing
	off int64
}

var errUnreadable = errors.New("unreadable")

func (b unreadableAt) ReadAt(p []byte, off int64) (int, error) {
	if off == b.off {
		return 0, errUnreadable
	}
	return b.backing.ReadAt(p, off)
}

// TestUnreadableSuperblock: a superblock that cannot be read fails the open. It may
// be the newest, and the other copy is the commit before.
func TestUnreadableSuperblock(t *testing.T) {
	image, err := os.ReadFile(seedVault(t, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int64{0, defaultBlockSize} {
		back := unreadableAt{newCrashBacking(image), off}
		if _, err := newContainerOver(back, true, defaultBlockSize, defaultPageSize, defaultSegEntries, CompressionNone, keyConfig{}); !errors.Is(err, errUnreadable) {
			t.Errorf("superblock at %d unreadable: open = %v", off, err)
		}
	}
}
