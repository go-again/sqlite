package vault

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"path/filepath"
	"testing"

	"filippo.io/age"
	"golang.org/x/crypto/ssh"
	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// sshKeys returns a fresh ed25519 SSH key as an authorized_keys line and an
// unencrypted PEM private key.
func sshKeys(t *testing.T) (authorized, private []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSpace(ssh.MarshalAuthorizedKey(sshPub)), pem.EncodeToMemory(block)
}

// TestPostQuantumMigrationEndToEnd: a classic database (SSH master, SSH member)
// works, refuses a post-quantum recipient mixed into its classic membership —
// at create and on Rewrap — and moves to post-quantum by a Rekey from its SSH
// master to the same SSH signing key paired with a post-quantum key. Readers
// that pinned the classic master still open it; the classic member no longer
// can; the master lists the post-quantum membership.
func TestPostQuantumMigrationEndToEnd(t *testing.T) {
	masterAuth, masterPEM := sshKeys(t)
	classicMaster, err := keyring.SSHMasterRecipient(masterAuth)
	if err != nil {
		t.Fatal(err)
	}
	classicMasterID, err := keyring.SSHMasterIdentity(masterPEM, nil)
	if err != nil {
		t.Fatal(err)
	}
	memberAuth, memberPEM := sshKeys(t)
	sshMember, _ := keyring.SSHRecipient(memberAuth)
	sshMemberID, err := keyring.SSHIdentity(memberPEM, nil)
	if err != nil {
		t.Fatal(err)
	}
	trusted := []keyring.MasterRecipient{classicMaster}

	path := makeMasterDB(t, trusted, classicMasterID, []keyring.Recipient{sshMember})
	if n, err := openCountTrusting(path, sshMemberID, trusted); err != nil || n != 50 {
		t.Fatalf("classic member: count=%d err=%v", n, err)
	}

	pqMember, pqMemberID, _ := keyring.GeneratePostQuantum()
	_, err = Open(context.Background(), sqlite.Config{Path: filepath.Join(t.TempDir(), "mixed.dbz")}, Options{Masters: trusted, SignWith: classicMasterID, Recipients: []keyring.Recipient{pqMember}})
	if !errors.Is(err, keyring.ErrMixedPostQuantum) {
		t.Fatalf("create with a classic master and a post-quantum member: %v, want ErrMixedPostQuantum", err)
	}
	if err := Rewrap(path, classicMasterID, nil, keyring.Membership{Masters: trusted, Members: []keyring.Recipient{sshMember, pqMember}}); !errors.Is(err, keyring.ErrMixedPostQuantum) {
		t.Fatalf("Rewrap adding a post-quantum member: %v, want ErrMixedPostQuantum", err)
	}
	if n, err := openCountTrusting(path, sshMemberID, trusted); err != nil || n != 50 {
		t.Fatalf("after the refused Rewrap: count=%d err=%v", n, err)
	}

	pqKey, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pqMaster, err := keyring.PostQuantumMasterRecipient(masterAuth, []byte(pqKey.Recipient().String()))
	if err != nil {
		t.Fatal(err)
	}
	pqMasterID, err := keyring.PostQuantumMasterIdentity(masterPEM, nil, []byte(pqKey.String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := Rekey(path, classicMasterID, nil, keyring.Membership{Masters: []keyring.MasterRecipient{pqMaster}, Members: []keyring.Recipient{pqMember}}); err != nil {
		t.Fatalf("Rekey to post-quantum: %v", err)
	}

	for name, id := range map[string]keyring.Identity{"post-quantum master": pqMasterID, "post-quantum member": pqMemberID} {
		if n, err := openCountTrusting(path, id, trusted); err != nil || n != 50 {
			t.Errorf("%s pinning the classic master: count=%d err=%v", name, n, err)
		}
	}
	if _, err := openCountTrusting(path, sshMemberID, trusted); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("classic member after the rekey: %v, want ErrNoIdentity", err)
	}
	members, err := Members(path, pqMasterID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 || members[0].Role != "master" || members[0].PostQuantumKey != pqKey.Recipient().String() {
		t.Errorf("members = %.80v, want the master with its post-quantum key", members)
	}
}
