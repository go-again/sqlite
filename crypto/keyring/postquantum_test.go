package keyring

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"filippo.io/age"
	"golang.org/x/crypto/ssh"
)

// pqStanza is the age header stanza type of a post-quantum (ML-KEM-768 +
// X25519) recipient.
const pqStanza = "-> mlkem768x25519 "

// sshKeyPair returns a fresh ed25519 key as an authorized_keys line and an
// unencrypted PEM private key.
func sshKeyPair(t *testing.T, comment string) (authorized, private []byte) {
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
	line := bytes.TrimSpace(ssh.MarshalAuthorizedKey(sshPub))
	return append(line, " "+comment...), pem.EncodeToMemory(block)
}

// pqKeyFile returns a fresh age post-quantum key as `age-keygen -pq` writes it
// (comment lines, then the secret key) and its public key line.
func pqKeyFile(t *testing.T) (secret, public []byte) {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pub := id.Recipient().String()
	return []byte("# created: 2026-12-18T00:00:00Z\n# public key: " + pub + "\n" + id.String() + "\n"), []byte(pub + "\n")
}

// TestPostQuantumWrap: post-quantum recipients, generated or loaded from
// age-keygen style key files, wrap a data key that each identity unwraps; the
// envelope uses post-quantum stanzas only.
func TestPostQuantumWrap(t *testing.T) {
	genR, genID, err := GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	secret, public := pqKeyFile(t)
	fileR, err := PostQuantumRecipient(public)
	if err != nil {
		t.Fatal(err)
	}
	fileID, err := PostQuantumIdentity(secret)
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := fileR.publicForm(); k != strings.TrimSpace(string(public)) || !strings.HasPrefix(k, "age1pq1") {
		t.Errorf("public form %q, want the age1pq1 key", k)
	}

	dek := freshDEK(t)
	blob, err := Wrap(dek, genR, fileR)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(blob, []byte(pqStanza)); n != 2 {
		t.Errorf("envelope has %d post-quantum stanzas, want 2", n)
	}
	for name, id := range map[string]Identity{"generated": genID, "file": fileID} {
		got, err := Unwrap(blob, id)
		if err != nil || !bytes.Equal(got, dek) {
			t.Errorf("%s: unwrap = %x, %v", name, got, err)
		}
	}
	_, otherID, _ := GeneratePostQuantum()
	if _, err := Unwrap(blob, otherID); !errors.Is(err, ErrNoMatch) {
		t.Errorf("stranger: %v, want ErrNoMatch", err)
	}
}

// TestPostQuantumParseErrors: the loaders reject classic keys, empty input and
// a key file with two keys.
func TestPostQuantumParseErrors(t *testing.T) {
	//lint:ignore SA1019 a classic key, to be rejected (staticcheck CLI)
	x, err := age.GenerateX25519Identity() //nolint:staticcheck // golangci-lint
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PostQuantumRecipient([]byte(x.Recipient().String())); err == nil {
		t.Error("PostQuantumRecipient accepted an X25519 key")
	}
	if _, err := PostQuantumIdentity([]byte(x.String())); err == nil {
		t.Error("PostQuantumIdentity accepted an X25519 key")
	}
	if _, err := PostQuantumIdentity([]byte("# only a comment\n\n")); err == nil {
		t.Error("PostQuantumIdentity accepted input with no key")
	}
	a, _ := pqKeyFile(t)
	b, _ := pqKeyFile(t)
	if _, err := PostQuantumIdentity(append(a, b...)); err == nil {
		t.Error("PostQuantumIdentity accepted two keys")
	}
}

// TestPostQuantumMixedRejected: a post-quantum recipient cannot share a Wrap or
// a keyslot with a classic one — SSH, X25519, passphrase, or a classic master.
func TestPostQuantumMixedRejected(t *testing.T) {
	pqR, _, _ := GeneratePostQuantum()
	authorized, _ := sshKeyPair(t, "alice")
	sshR, err := SSHRecipient(authorized)
	if err != nil {
		t.Fatal(err)
	}
	xR, _, _ := GenerateX25519()
	passR, _ := PassphraseRecipient([]byte("hunter2"))
	for name, classic := range map[string]Recipient{"ssh": sshR, "x25519": xR, "passphrase": passR} {
		if _, err := Wrap(freshDEK(t), pqR, classic); !errors.Is(err, ErrMixedPostQuantum) {
			t.Errorf("%s: %v, want ErrMixedPostQuantum", name, err)
		}
	}

	classicM, classicMID, _ := GenerateMaster()
	if _, err := SealKeyslot(freshDEK(t), Membership{Masters: []MasterRecipient{classicM}, Members: []Recipient{pqR}}, classicMID); !errors.Is(err, ErrMixedPostQuantum) {
		t.Errorf("classic master + post-quantum member: %v, want ErrMixedPostQuantum", err)
	}
	pqM, pqMID, _ := GeneratePostQuantumMaster()
	if _, err := SealKeyslot(freshDEK(t), Membership{Masters: []MasterRecipient{pqM}, Members: []Recipient{sshR}}, pqMID); !errors.Is(err, ErrMixedPostQuantum) {
		t.Errorf("post-quantum master + SSH member: %v, want ErrMixedPostQuantum", err)
	}
}

// TestPostQuantumMasterKeyslot: a keyslot whose master, writer and member are
// all post-quantum — the master loaded from an SSH signing key plus an age
// post-quantum key file — seals, opens for every party, lists its membership
// for the master by signing key, and can only be changed by that master.
func TestPostQuantumMasterKeyslot(t *testing.T) {
	authorized, private := sshKeyPair(t, "admin@example")
	secret, public := pqKeyFile(t)
	masterR, err := PostQuantumMasterRecipient(authorized, public)
	if err != nil {
		t.Fatal(err)
	}
	masterID, err := PostQuantumMasterIdentity(private, nil, secret)
	if err != nil {
		t.Fatal(err)
	}
	writerR, writerID, err := GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	memberR, memberID, _ := GeneratePostQuantum()

	dek := freshDEK(t)
	m := Membership{Masters: []MasterRecipient{masterR}, Writers: []WriterRecipient{writerR}, Members: []Recipient{memberR}}
	blob, err := SealKeyslot(dek, m, masterID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("-> ssh-ed25519 ")) || bytes.Contains(blob, []byte("-> X25519 ")) {
		t.Error("post-quantum keyslot carries a classic stanza")
	}
	trusted := []MasterRecipient{masterR}
	for name, id := range map[string]Identity{"master": masterID, "writer": writerID, "member": memberID} {
		got, writers, err := OpenKeyslot(blob, trusted, id)
		if err != nil || !bytes.Equal(got, dek) {
			t.Fatalf("%s: open = %x, %v", name, got, err)
		}
		if len(writers) != 1 || !VerifyState(writers, []byte("state"), SignState(writerID, []byte("state"))) {
			t.Errorf("%s: writer key does not verify the writer's signature", name)
		}
	}

	members, err := Members(blob, masterID)
	if err != nil {
		t.Fatal(err)
	}
	wantKey := strings.TrimSuffix(string(authorized), " admin@example")
	if len(members) != 3 || members[0].Role != "master" || members[0].Key != wantKey || members[0].Label != "admin@example" {
		t.Errorf("members = %+v, want the master listed by its signing key %q", members, wantKey)
	}
	if got := members[0].PostQuantumKey; got != strings.TrimSpace(string(public)) {
		t.Errorf("master's PostQuantumKey = %.20q…, want its age1pq1 key", got)
	}
	if !strings.HasPrefix(members[1].PostQuantumKey, "age1pq1") || members[1].Role != "writer" {
		t.Errorf("writer = %+.40v, want a PostQuantumKey", members[1])
	}
	if !strings.HasPrefix(members[2].Key, "age1pq1") || members[2].PostQuantumKey != "" {
		t.Errorf("member key %.20q… / PostQuantumKey %.20q…, want age1pq1… and empty", members[2].Key, members[2].PostQuantumKey)
	}
	// The listing rebuilds the post-quantum master, so a reseal from it works.
	rebuilt, err := PostQuantumMasterRecipient([]byte(members[0].Key), []byte(members[0].PostQuantumKey))
	if err != nil {
		t.Fatal(err)
	}
	resealed, err := ResealKeyslot(blob, masterID, dek, Membership{Masters: []MasterRecipient{rebuilt}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := OpenKeyslot(resealed, trusted, masterID); err != nil || !bytes.Equal(got, dek) {
		t.Errorf("rebuilt master: open = %x, %v", got, err)
	}

	if _, err := ResealKeyslot(blob, writerID, dek, Membership{Masters: []MasterRecipient{writerR}}); !errors.Is(err, ErrNotMaster) {
		t.Errorf("writer resealing: %v, want ErrNotMaster", err)
	}
	if _, err := ResealKeyslot(blob, masterID, dek, Membership{Masters: []MasterRecipient{masterR}}); err != nil {
		t.Errorf("master resealing: %v", err)
	}
}

// TestPostQuantumMigration: a classic keyslot whose master is an SSH key moves
// to post-quantum by resealing to the same SSH signing key paired with an age
// post-quantum key — the pinned master key stays the same, so readers that trust
// it keep opening the keyslot.
func TestPostQuantumMigration(t *testing.T) {
	authorized, private := sshKeyPair(t, "admin")
	classicR, err := SSHMasterRecipient(authorized)
	if err != nil {
		t.Fatal(err)
	}
	classicID, err := SSHMasterIdentity(private, nil)
	if err != nil {
		t.Fatal(err)
	}
	memberAuth, _ := sshKeyPair(t, "member")
	classicMember, _ := SSHRecipient(memberAuth)
	dek := freshDEK(t)
	old, err := SealKeyslot(dek, Membership{Masters: []MasterRecipient{classicR}, Members: []Recipient{classicMember}}, classicID)
	if err != nil {
		t.Fatal(err)
	}

	secret, public := pqKeyFile(t)
	pqR, err := PostQuantumMasterRecipient(authorized, public)
	if err != nil {
		t.Fatal(err)
	}
	pqID, err := PostQuantumMasterIdentity(private, nil, secret)
	if err != nil {
		t.Fatal(err)
	}
	memberR, memberID, _ := GeneratePostQuantum()
	newDEK := freshDEK(t) // a rekey: the classic keyslot's data key may have been recorded
	migrated, err := ResealKeyslot(old, classicID, newDEK, Membership{Masters: []MasterRecipient{pqR}, Members: []Recipient{memberR}})
	if err != nil {
		t.Fatal(err)
	}
	// Two for the data key (master, member), one for the membership record
	// sealed to the master; no classic stanza is left.
	if n := bytes.Count(migrated, []byte(pqStanza)); n != 3 || bytes.Contains(migrated, []byte("-> ssh-ed25519 ")) {
		t.Errorf("migrated keyslot has %d post-quantum stanzas (want 3) or a classic one", n)
	}
	for name, id := range map[string]Identity{"master": pqID, "member": memberID} {
		// Readers that pinned the classic master recipient still trust the keyslot:
		// the signing key did not change.
		got, _, err := OpenKeyslot(migrated, []MasterRecipient{classicR}, id)
		if err != nil || !bytes.Equal(got, newDEK) {
			t.Errorf("%s: open = %x, %v", name, got, err)
		}
	}
	if _, _, err := OpenKeyslot(migrated, nil, classicID); !errors.Is(err, ErrNoMatch) {
		t.Errorf("classic identity on the migrated keyslot: %v, want ErrNoMatch", err)
	}
}
