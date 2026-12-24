package crypto_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/cksm"
	"gosqlite.org/vfs/crypto"
)

// chainKey is the key the chaining tests encrypt under.
var chainKey = freshKey(30)

// writeChecksummed opens path through the VFS named top, turns checksums on,
// writes 30 rows and closes.
func writeChecksummed(t *testing.T, path, top string) {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, "file:"+path+"?vfs="+top)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	sc, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	if err := sc.Raw(func(dc any) error {
		c, ok := sqlite.AsConn(dc)
		if !ok {
			return errors.New("not a gosqlite connection")
		}
		return c.EnableChecksums("main")
	}); err != nil {
		t.Fatalf("EnableChecksums: %v", err)
	}
	if _, err := sc.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if _, err := sc.ExecContext(ctx, `INSERT INTO t (v) VALUES (?)`, i); err != nil {
			t.Fatal(err)
		}
	}
}

// flipAndRead flips one byte inside page 2 of the file at path, then reads the
// table through the VFS named top and returns the error.
func flipAndRead(t *testing.T, path, top string) error {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(raw, []byte("SQLite format 3\x00")) {
		t.Fatal("the file on disk is plaintext; the crypto layer did not engage")
	}
	raw[4096+100] ^= 0x01
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqlite.DriverName, "file:"+path+"?vfs="+top)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	return db.QueryRow(`SELECT count(*) FROM t`).Scan(&n)
}

// TestChain_CksmOverCrypto: the checksummed and encrypted stack is cksm on top,
// wrapping crypto. cksm checksums the plaintext page before crypto encrypts it,
// so a byte flipped on disk garbles the decrypted page, and cksm reports
// SQLITE_IOERR_DATA. (This test lives in the crypto module because it imports
// cksm; cksm must not import crypto.)
func TestChain_CksmOverCrypto(t *testing.T) {
	cryptoName, cryptoFS, err := crypto.New(crypto.Options{Key: chainKey})
	if err != nil {
		t.Fatal(err)
	}
	cksmName, cksmFS, err := cksm.New(cksm.Options{WrapVFS: cryptoName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cksmFS.Close()
		_ = cryptoFS.Close()
	})

	path := filepath.Join(t.TempDir(), "chained.db")
	writeChecksummed(t, path, cksmName)
	err = flipAndRead(t, path, cksmName)
	if code := extendedCode(err); code != sqlite3.SQLITE_IOERR_DATA {
		t.Errorf("read after a flipped byte: %v (code %d), want SQLITE_IOERR_DATA", err, code)
	}
}

// TestChain_CryptoOverCksmDoesNotChecksum pins why the reverse stack is not
// offered: crypto on top hands cksm ciphertext, which never carries the
// plaintext header cksm switches itself on by, so cksm checks nothing and a
// flipped byte surfaces only as whatever corruption SQLite sees in the garbled
// page.
func TestChain_CryptoOverCksmDoesNotChecksum(t *testing.T) {
	cksmName, cksmFS, err := cksm.New(cksm.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cryptoName, cryptoFS, err := crypto.New(crypto.Options{Key: chainKey, WrapVFS: cksmName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cryptoFS.Close()
		_ = cksmFS.Close()
	})

	path := filepath.Join(t.TempDir(), "chained.db")
	writeChecksummed(t, path, cryptoName)
	err = flipAndRead(t, path, cryptoName)
	if err == nil {
		t.Fatal("read after a flipped byte succeeded")
	}
	if extendedCode(err) == sqlite3.SQLITE_IOERR_DATA {
		t.Errorf("crypto over cksm reported SQLITE_IOERR_DATA; cksm is checking after all, so the docs that say it does not are wrong")
	}
}
