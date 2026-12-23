package vault

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// TestCreatorWithoutIdentityKeepsItsPool: a database created from Recipients
// without Identities, or with Identities that don't open it, has no identity to
// load it with, so the VFS that created it keeps it open. Its pool can open a second connection, and new ones after every
// connection has closed. Once the handle closes the file is released: a recipient
// opens it and a key-management operation can take it. Another Open with the same
// creating options still needs an identity.
func TestCreatorWithoutIdentityKeepsItsPool(t *testing.T) {
	forRecipient, asRecipient := recipientOptions(t)
	forWriter, asReader := writerOptions(t)
	_, stranger, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	withStranger := forRecipient
	withStranger.Identities = []keyring.Identity{stranger}
	for _, mode := range []struct {
		name         string
		create, read Options
	}{
		{"recipients", forRecipient, asRecipient},
		{"recipients, identity that opens nothing", withStranger, asRecipient},
		{"writers", forWriter, asReader},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "created.vault")
			db, err := Open(ctx, sqlite.Config{Path: path}, mode.create)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
				t.Fatal(err)
			}
			first, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			second, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("second connection: %v", err)
			}
			var n int
			if err := second.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("second connection: count = (%d, %v), want 1", n, err)
			}
			_ = first.Close()
			_ = second.Close()

			// Drop every idle connection, so the next query opens a new one.
			db.SetMaxIdleConns(0)
			if _, err := db.Exec(`INSERT INTO t VALUES (2)`); err != nil {
				t.Fatalf("after every connection closed: %v", err)
			}

			want := ErrEncrypted
			if len(mode.create.Identities) > 0 {
				want = ErrNoIdentity
			}
			if _, err := Open(ctx, sqlite.Config{Path: path}, mode.create); !errors.Is(err, want) {
				t.Errorf("another Open with the creating options: %v, want %v", err, want)
			}

			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			rdb, err := Open(ctx, sqlite.Config{Path: path}, mode.read)
			if err != nil {
				t.Fatalf("recipient open after Close: %v", err)
			}
			if err := rdb.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
				t.Errorf("recipient: count = (%d, %v), want 2", n, err)
			}
			if err := rdb.Close(); err != nil {
				t.Fatal(err)
			}
			if mode.name == "recipients" {
				r, _, err := keyring.GeneratePostQuantum()
				if err != nil {
					t.Fatal(err)
				}
				if err := Rewrap(path, asRecipient.Identities[0], nil, keyring.Membership{Members: append(forRecipient.Recipients, r)}); err != nil {
					t.Errorf("Rewrap after Close: %v (the file is still held)", err)
				}
			}
		})
	}
}
