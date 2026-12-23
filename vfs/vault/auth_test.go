package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// TestAuthenticatedReadOnly drives the full authenticated-writers / read-only
// model: a writer creates and signs the database, a read-only member reads and
// verifies it but cannot write, the writer appends more (signed), and a reader
// pinning the wrong master is rejected.
func TestAuthenticatedReadOnly(t *testing.T) {
	master, masterID, _ := keyring.GeneratePostQuantumMaster() // master is also the writer here
	reader, readerID, _ := keyring.GeneratePostQuantum()       // read-only member
	wrong, _, _ := keyring.GeneratePostQuantumMaster()
	path := filepath.Join(t.TempDir(), "auth.dbz")

	create := Options{
		Masters:    []keyring.MasterRecipient{master},
		SignWith:   masterID,
		Writers:    []keyring.WriterRecipient{master},
		WriteAs:    masterID,
		Recipients: []keyring.Recipient{reader},
	}
	db, err := Open(context.Background(), sqlite.Config{Path: path}, create)
	if err != nil {
		t.Fatalf("create authenticated: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE t(v TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if _, err := db.Exec(`INSERT INTO t VALUES(?)`, "row"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	trust := []keyring.MasterRecipient{master}

	// The read-only member reads (the writer signature verifies) but cannot write.
	rdb, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Identities: []keyring.Identity{readerID}, Masters: trust})
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	var n int
	if err := rdb.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 30 {
		t.Fatalf("read-only count = %d, err = %v", n, err)
	}
	if _, err := rdb.Exec(`INSERT INTO t VALUES('nope')`); err == nil {
		t.Error("read-only recipient write: want error")
	}
	_ = rdb.Close()

	// The writer reopens and appends (signed); the count grows.
	wdb, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Identities: []keyring.Identity{masterID}, Masters: trust, WriteAs: masterID})
	if err != nil {
		t.Fatalf("reopen as writer: %v", err)
	}
	if _, err := wdb.Exec(`INSERT INTO t VALUES('more')`); err != nil {
		t.Fatalf("writer append: %v", err)
	}
	if err := wdb.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 31 {
		t.Fatalf("after writer append: count = %d, err = %v", n, err)
	}
	_ = wdb.Close()

	// A reader pinning the WRONG master is rejected (the keyslot is not signed by it).
	err = openErr(path, Options{Identities: []keyring.Identity{readerID}, Masters: []keyring.MasterRecipient{wrong}})
	if !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrTampered) {
		t.Errorf("pinning the wrong master: %v, want ErrUnauthorized", err)
	}
}

// TestWriterSignedTampering: a writer-signed container changed without the data key
// is ErrTampered, wherever the change is. A read-only recipient has that key, and so
// can seal a changed root, but not sign it: that is ErrUnauthorized.
func TestWriterSignedTampering(t *testing.T) {
	create, read := writerOptions(t)
	seed := seedVault(t, create)
	intact, err := os.ReadFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	c := loadAtRest(t, seed, read)
	flip := func(off uint64) func(*testing.T, string) {
		return func(t *testing.T, path string) { flipByte(t, path, off) }
	}
	root := func(edit func(*superblock)) func(*testing.T, string) {
		return func(t *testing.T, path string) { editRoot(t, path, edit) }
	}
	seal := func(edit func(*superblock)) func(*superblock) {
		return func(s *superblock) {
			edit(s)
			copy(s.rootMAC[:], s.computeMAC(c.macKey, c.keyslotBlob))
		}
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		want   error
	}{
		{"segment index", flip(c.committedDirOffset), ErrTampered},
		{"directory segment", flip(c.segIndex[0].physOffset), ErrTampered},
		{"page", flip(c.dir[0].physOffset + 20), ErrTampered},
		{"keyslot banner", flip(c.keyslotOffset), ErrTampered},
		{"authenticated flag", root(func(s *superblock) { s.authenticated = false }), ErrTampered},
		{"generation", root(func(s *superblock) { s.generation += 10 }), ErrTampered},
		{"directory hash", root(func(s *superblock) { s.dirHash[0]++ }), ErrTampered},
		{"signature", root(func(s *superblock) { s.writerSig[0]++ }), ErrTampered},
		{"generation, sealed again", root(seal(func(s *superblock) { s.generation += 10 })), ErrUnauthorized},
		{"no signature, sealed again", root(seal(func(s *superblock) { clear(s.writerSig[:]) })), ErrUnauthorized},
		// The keyslot lists writers, so a clear flag contradicts it, and the one who
		// cleared it had the data key but was not a writer.
		{"authenticated flag, sealed again", root(seal(func(s *superblock) { s.authenticated = false })), ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "changed.vault")
			if err := os.WriteFile(path, intact, 0o600); err != nil {
				t.Fatal(err)
			}
			tc.change(t, path)
			err := openErr(path, read)
			for _, sentinel := range []error{ErrTampered, ErrUnauthorized} {
				if got := errors.Is(err, sentinel); got != (sentinel == tc.want) {
					t.Errorf("errors.Is(%v, %q) = %v", err, sentinel, got)
				}
			}
		})
	}
}

// TestRoleMismatchConcurrent confirms a read-only recipient opening a path a
// writer already has open is refused, rather than inheriting the writer's role
// through the shared container registry.
func TestRoleMismatchConcurrent(t *testing.T) {
	master, masterID, _ := keyring.GeneratePostQuantumMaster()
	reader, readerID, _ := keyring.GeneratePostQuantum()
	path := filepath.Join(t.TempDir(), "role.dbz")

	wdb, err := Open(context.Background(), sqlite.Config{Path: path}, Options{
		Masters:    []keyring.MasterRecipient{master},
		SignWith:   masterID,
		Writers:    []keyring.WriterRecipient{master},
		WriteAs:    masterID,
		Recipients: []keyring.Recipient{reader},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wdb.Exec(`CREATE TABLE t(v)`); err != nil { // force the container open + registered
		t.Fatal(err)
	}
	defer wdb.Close()

	// A read-only opener (no WriteAs) must not share the writer's open container.
	rdb, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Identities: []keyring.Identity{readerID}, Masters: []keyring.MasterRecipient{master}})
	if err == nil {
		var n int
		if qerr := rdb.QueryRow(`SELECT count(*) FROM t`).Scan(&n); qerr == nil {
			t.Error("read-only open shared the writer's container: want role-mismatch rejection")
		}
		_ = rdb.Close()
	}
}
