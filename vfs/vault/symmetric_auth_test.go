package vault

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	sqlite "gosqlite.org"
)

// TestSymmetricAuthRoundTrip: Options{Key, Authenticate} authenticates with a
// symmetric MAC'd root (no ed25519 writers). It round-trips, and a reopen with
// only the Key still verifies.
func TestSymmetricAuthRoundTrip(t *testing.T) {
	key := randKey(t)
	path := filepath.Join(t.TempDir(), "sa.db")

	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key, Authenticate: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(v TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if _, err := db.Exec(`INSERT INTO t VALUES(?)`, "row"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var n int
	if err := db2.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 40 {
		t.Fatalf("count = (%d, %v), want 40", n, err)
	}
	var ic string
	if err := db2.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
		t.Fatalf("integrity_check = (%q, %v)", ic, err)
	}
}

// TestSymmetricAuthRequiresKey: Authenticate without a key/recipients has no
// secret to key the MAC, so it is rejected at open.
func TestSymmetricAuthRequiresKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "noauth.db")
	if _, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Authenticate: true}); err == nil {
		t.Fatal("Authenticate without a key: want an error")
	}
}

// TestAuthenticateRefusesUnauthenticated: Options.Authenticate on an open refuses
// an intact container created without authentication, with an error that is not
// about tampering, and leaves it usable without the option.
func TestAuthenticateRefusesUnauthenticated(t *testing.T) {
	key := randKey(t)
	forRecipient, asRecipient := recipientOptions(t)
	for name, mode := range map[string]struct{ create, read Options }{
		"raw key":    {Options{Key: key}, Options{Key: key}},
		"recipients": {forRecipient, asRecipient},
	} {
		t.Run(name, func(t *testing.T) {
			path := seedVault(t, mode.create)
			strict := mode.read
			strict.Authenticate = true
			check := func(when string, err error) {
				t.Helper()
				if !errors.Is(err, ErrNotAuthenticated) || errors.Is(err, ErrTampered) || errors.Is(err, ErrUnauthorized) {
					t.Errorf("%s: %v, want ErrNotAuthenticated alone", when, err)
				}
			}
			check("closed", openErr(path, strict))

			// A container already open in the process is shared, and is no more
			// authenticated for that.
			db, err := Open(context.Background(), sqlite.Config{Path: path}, mode.read)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.Ping(); err != nil {
				t.Fatal(err)
			}
			check("already open", openErr(path, strict))
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			// Snapshot is the way to an authenticated copy.
			sealed := mode.create
			sealed.Authenticate = true
			if err := Snapshot(path+".copy", path, mode.read, sealed); err != nil {
				t.Fatal(err)
			}
			if _, err := readVault(path+".copy", strict); err != nil {
				t.Errorf("authenticated copy: %v", err)
			}
		})
	}
}

// TestSymmetricAuthFlagStripDetected: clearing the authenticated flag and
// re-sealing the superblock's CRC takes no key, but the root's HMAC covers the
// flag, so the open fails with ErrTampered whether or not it asks for
// authentication. That includes a container with next to nothing in it, where no
// page or directory entry would otherwise look wrong.
func TestSymmetricAuthFlagStripDetected(t *testing.T) {
	key := randKey(t)
	for _, rows := range []int{-1, 0, 1, 30} { // -1: no table either
		t.Run(strconv.Itoa(rows)+" rows", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "strip.db")
			db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: key, Authenticate: true})
			if err != nil {
				t.Fatal(err)
			}
			if rows >= 0 {
				if _, err := db.Exec(`CREATE TABLE t(v TEXT)`); err != nil {
					t.Fatal(err)
				}
			}
			for i := range rows {
				if _, err := db.Exec(`INSERT INTO t VALUES(?)`, "row"+strconv.Itoa(i)); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			editRoot(t, path, func(sb *superblock) { sb.authenticated = false })
			for _, authenticate := range []bool{true, false} {
				if err := openErr(path, Options{Key: key, Authenticate: authenticate}); !errors.Is(err, ErrTampered) {
					t.Errorf("Authenticate %v: %v, want ErrTampered", authenticate, err)
				}
			}
		})
	}
}

// TestSymmetricAuthDirectoryTamper: corrupting the on-disk directory of a
// symmetric-authenticated container makes reopen fail with ErrTampered (the
// directory no longer matches the MAC'd dirHash).
func TestSymmetricAuthDirectoryTamper(t *testing.T) {
	opts := Options{Key: randKey(t), Authenticate: true}
	path := seedVault(t, opts)
	flipByte(t, path, loadAtRest(t, path, opts).committedDirOffset)
	// By the hash: the checksum would do for an accident, but not for an attacker.
	if err := openErr(path, opts); !errors.Is(err, ErrTampered) || !strings.Contains(err.Error(), "hash mismatch") {
		t.Errorf("open = %v, want ErrTampered from the hash", err)
	}
}
