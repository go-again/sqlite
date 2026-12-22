package vault

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// TestOpenReturnsTypedErrors: Open returns the container's own error for a
// failed open — not SQLite's bare "unable to open database file" — so a missing
// key, a wrong key and an unmatched identity are distinguishable with errors.Is.
func TestOpenReturnsTypedErrors(t *testing.T) {
	dir := t.TempDir()
	keyed := filepath.Join(dir, "keyed.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: keyed}, Options{Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	r, _, _ := keyring.GeneratePostQuantum()
	_, stranger, _ := keyring.GeneratePostQuantum()
	shared := filepath.Join(dir, "shared.dbz")
	db, err = Open(context.Background(), sqlite.Config{Path: shared}, Options{Recipients: []keyring.Recipient{r}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		path string
		opts Options
		want error
	}{
		{"no key", keyed, Options{}, ErrEncrypted},
		{"wrong key", keyed, Options{Key: bytes.Repeat([]byte{8}, 32)}, ErrWrongKey},
		{"unmatched identity", shared, Options{Identities: []keyring.Identity{stranger}}, ErrNoIdentity},
	} {
		db, err := Open(context.Background(), sqlite.Config{Path: tc.path}, tc.opts)
		if err == nil {
			db.Close()
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}
