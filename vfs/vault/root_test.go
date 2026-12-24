package vault

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
	"gosqlite.org/vfs/crypto"
)

// Tests of the HMAC every encrypted container's root carries, authenticated or
// not, and what an open makes of a root that does not verify.

// authoritativeRoot returns the superblock an open of raw would pick, and its
// offset.
func authoritativeRoot(t *testing.T, raw []byte) (*superblock, uint64) {
	t.Helper()
	bs := uint64(defaultBlockSize)
	if a, err := parseSuperblock(raw[:superblockSize]); err == nil {
		bs = uint64(a.blockSize)
	}
	sb, slot, err := pickSuperblockSlot(raw[:superblockSize], raw[bs:bs+superblockSize])
	if err != nil {
		t.Fatal(err)
	}
	return sb, uint64(slot) * bs
}

// editRoot changes the authoritative superblock of the container at path as
// someone without the key can: any field, with the CRC sealed again and the
// HMAC and signature left as they were, unless edit changes them.
func editRoot(t *testing.T, path string, edit func(*superblock)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sb, off := authoritativeRoot(t, raw)
	edit(sb)
	copy(raw[off:], sb.marshal())
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// openErr opens the container at path and closes it again.
func openErr(path string, opts Options) error {
	db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
	if err != nil {
		return err
	}
	return db.Close()
}

// recipientOptions returns options that create a container for one recipient, and
// the ones that recipient opens it with.
func recipientOptions(t *testing.T) (create, read Options) {
	t.Helper()
	r, id, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	return Options{Recipients: []keyring.Recipient{r}}, Options{Identities: []keyring.Identity{id}}
}

// TestRootIsKeyed: no field of an encrypted container's root can be changed
// without the key, though the container is not authenticated.
func TestRootIsKeyed(t *testing.T) {
	key := randKey(t)
	xtsKey := append(randKey(t), randKey(t)...)
	forRecipient, asRecipient := recipientOptions(t)
	for _, mode := range []struct {
		name         string
		create, read Options
	}{
		{"raw key", Options{Key: key}, Options{Key: key}},
		// An open takes the cipher from the container, whatever Options.Cipher says.
		{"raw key, AES-XTS opened without Cipher", Options{Key: xtsKey, Cipher: crypto.AESXTS}, Options{Key: xtsKey}},
		{"raw key, Adiantum opened with Cipher AES-XTS", Options{Key: key}, Options{Key: key, Cipher: crypto.AESXTS}},
		{"recipients", forRecipient, asRecipient},
	} {
		seed := seedVault(t, mode.create)
		intact, err := os.ReadFile(seed)
		if err != nil {
			t.Fatal(err)
		}
		if err := openErr(seed, mode.read); err != nil {
			t.Fatalf("%s: intact container: %v", mode.name, err)
		}
		for _, tc := range []struct {
			field string
			edit  func(*superblock)
			// A cleared keyslot offset leaves an identity holder with no keyslot and no
			// key to check the root with: it is refused with another error.
			other map[string]error
		}{
			{field: "authenticated", edit: func(s *superblock) { s.authenticated = true }},
			{field: "authenticated and dirHash", edit: func(s *superblock) { s.authenticated = true; s.dirHash[0] = 1 }},
			{field: "dirHash", edit: func(s *superblock) { s.dirHash[0] = 1 }},
			{field: "blockSize", edit: func(s *superblock) { s.blockSize /= 2 }},
			{field: "blockSize, invalid", edit: func(s *superblock) { s.blockSize = 0 }},
			{field: "pageSize", edit: func(s *superblock) { s.pageSize *= 2 }},
			{field: "pageCount", edit: func(s *superblock) { s.pageCount-- }},
			{field: "dirOffset", edit: func(s *superblock) { s.dirOffset += defaultBlockSize }},
			{field: "dirOffset, past the end", edit: func(s *superblock) { s.dirOffset = 1 << 40 }},
			{field: "dirBlocks", edit: func(s *superblock) { s.dirBlocks++ }},
			{field: "segEntries", edit: func(s *superblock) { s.segEntries *= 2 }},
			{field: "generation", edit: func(s *superblock) { s.generation += 10 }},
			{field: "codec", edit: func(s *superblock) { s.codec ^= 1 }},
			{field: "dirChecksum", edit: func(s *superblock) { s.dirChecksum++ }},
			{field: "writerSig", edit: func(s *superblock) { s.writerSig[0]++ }},
			{field: "rootMAC", edit: func(s *superblock) { s.rootMAC[0]++ }},
			{field: "rootMAC, cleared", edit: func(s *superblock) { clear(s.rootMAC[:]) }},
			{field: "enc, another cipher", edit: func(s *superblock) {
				if s.enc == encAESXTS {
					s.enc = encAdiantum
				} else {
					s.enc = encAESXTS
				}
			}},
			{field: "enc, unknown", edit: func(s *superblock) { s.enc = 9 }},
			{field: "enc, none", edit: func(s *superblock) { s.enc = encNone }},
			{field: "enc and rootMAC, none", edit: func(s *superblock) { s.enc = encNone; clear(s.rootMAC[:]) }},
			{field: "keyslotOffset", edit: func(s *superblock) { s.keyslotOffset += 2 * defaultBlockSize }},
			{field: "keyslotOffset, none", edit: func(s *superblock) { s.keyslotOffset = 0 }, other: map[string]error{"recipients": ErrEncrypted}},
		} {
			if tc.field == "keyslotOffset, none" && mode.read.Key != nil {
				continue // it is what the container has
			}
			t.Run(mode.name+"/"+tc.field, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "edited.vault")
				if err := os.WriteFile(path, intact, 0o600); err != nil {
					t.Fatal(err)
				}
				editRoot(t, path, tc.edit)
				err := openErr(path, mode.read)
				switch want := tc.other[mode.name]; {
				case want == nil && !errors.Is(err, ErrTampered):
					t.Errorf("open = %v, want ErrTampered", err)
				case want == errAny && err == nil:
					t.Error("opened")
				case want != nil && want != errAny && !errors.Is(err, want):
					t.Errorf("open = %v, want %v", err, want)
				}
			})
		}
	}
}

var errAny = errors.New("any error")

// TestWrongKeyBeforeTampered: a wrong key is reported as one, not as tampering,
// whether or not the container is authenticated and however little it holds.
func TestWrongKeyBeforeTampered(t *testing.T) {
	key, wrong := randKey(t), randKey(t)
	for _, authenticated := range []bool{false, true} {
		empty := filepath.Join(t.TempDir(), "empty.vault")
		if err := openErr(empty, Options{Key: key, Authenticate: authenticated}); err != nil {
			t.Fatal(err)
		}
		for name, path := range map[string]string{
			"empty": empty,
			"full":  seedVault(t, Options{Key: key, Authenticate: authenticated}),
		} {
			for _, authenticate := range []bool{false, true} {
				err := openErr(path, Options{Key: wrong, Authenticate: authenticate})
				if !errors.Is(err, ErrWrongKey) || errors.Is(err, ErrTampered) {
					t.Errorf("%s container, authenticated %v, opened with Authenticate %v: %v, want ErrWrongKey", name, authenticated, authenticate, err)
				}
			}
		}
	}
}

// TestMissingDirectoryIsTampering: every commit of an encrypted container writes a
// directory, an empty database's included, so a root that names none was changed.
// With no canary to test a key against, that holds for any key.
func TestMissingDirectoryIsTampering(t *testing.T) {
	key := randKey(t)
	path := filepath.Join(t.TempDir(), "empty.vault")
	if err := openErr(path, Options{Key: key}); err != nil {
		t.Fatal(err)
	}
	c := loadAtRest(t, path, Options{Key: key})
	if c.committedDirBlocks == 0 {
		t.Fatal("an empty encrypted container has no directory")
	}
	editRoot(t, path, func(s *superblock) { s.pageCount, s.dirOffset, s.dirBlocks, s.dirChecksum = 0, 0, 0, 0 })
	for name, k := range map[string][]byte{"right key": key, "wrong key": randKey(t)} {
		if err := openErr(path, Options{Key: k}); !errors.Is(err, ErrTampered) {
			t.Errorf("%s: %v, want ErrTampered", name, err)
		}
	}
}

// TestOtherFormatVersionRefused: a file in another version of the format is
// refused as such, by every way in, and left alone. One copy of another version
// beside a valid one is damage to that copy: the open uses the other, as it does
// for a failed checksum.
func TestOtherFormatVersionRefused(t *testing.T) {
	forRecipient, asRecipient := recipientOptions(t)
	seed := seedVault(t, forRecipient)
	relabel := func(t *testing.T, slots ...int) string {
		raw, err := os.ReadFile(seed)
		if err != nil {
			t.Fatal(err)
		}
		for _, slot := range slots {
			b := raw[slot*defaultBlockSize:][:superblockSize]
			// The CRC is left wrong: another version may have it elsewhere.
			binary.LittleEndian.PutUint16(b[8:10], containerVersion-1)
		}
		path := filepath.Join(t.TempDir(), "old.vault")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, slot := range map[string]int{"first copy": 0, "second copy": 1} {
		t.Run(name, func(t *testing.T) {
			if err := openErr(relabel(t, slot), asRecipient); err != nil {
				t.Errorf("Open = %v, want the other copy to open", err)
			}
		})
	}
	t.Run("both copies", func(t *testing.T) {
		{
			path := relabel(t, 0, 1)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg := sqlite.Config{Path: path}
			for name, op := range map[string]func() error{
				"Open":           func() error { return openErr(path, asRecipient) },
				"Compact":        func() error { return Compact(cfg, asRecipient) },
				"CompactLogical": func() error { return CompactLogical(cfg, asRecipient) },
				"Snapshot":       func() error { return Snapshot(path+".copy", path, asRecipient, forRecipient) },
				"Rewrap": func() error {
					return Rewrap(path, asRecipient.Identities[0], nil, keyring.Membership{Members: forRecipient.Recipients})
				},
				"Rekey": func() error {
					return Rekey(path, asRecipient.Identities[0], nil, keyring.Membership{Members: forRecipient.Recipients})
				},
			} {
				if err := op(); !errors.Is(err, errBadVersion) {
					t.Errorf("%s = %v, want errBadVersion", name, err)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Error("the file changed")
			}
		}
	})
}

// TestEveryCommitProvesItsRoot: whatever rewrites a container leaves one whose
// root verifies under its data key, and which is as authenticated as before.
func TestEveryCommitProvesItsRoot(t *testing.T) {
	key := randKey(t)
	forRecipient, asRecipient := recipientOptions(t)
	asWriter, _ := writerOptions(t)
	writer := Options{Identities: []keyring.Identity{asWriter.SignWith}, WriteAs: asWriter.WriteAs}
	online := func(path string, read Options, pragma string, op func(db *sqlite.DB) error) error {
		db, err := Open(context.Background(), sqlite.Config{Path: path, Pragmas: sqlite.Pragmas{JournalMode: sqlite.JournalMode(pragma)}}, read)
		if err != nil {
			return err
		}
		defer db.Close()
		if _, err := db.Exec(`DELETE FROM t WHERE id % 2 = 0`); err != nil {
			return err
		}
		return op(db)
	}
	for _, mode := range []struct {
		name          string
		create, read  Options
		authenticated bool
	}{
		{"raw key", Options{Key: key}, Options{Key: key}, false},
		{"raw key, authenticated", Options{Key: key, Authenticate: true}, Options{Key: key}, true},
		{"recipients", forRecipient, asRecipient, false},
		{"recipients, authenticated", Options{Recipients: forRecipient.Recipients, Authenticate: true}, asRecipient, true},
		{"writer-signed", asWriter, writer, true},
	} {
		type op struct {
			name string
			run  func(path string) error
		}
		ops := []op{
			{"write", func(p string) error { return online(p, mode.read, "", func(*sqlite.DB) error { return nil }) }},
			{"write under WAL", func(p string) error {
				return online(p, mode.read, "WAL", func(db *sqlite.DB) error { _, err := Checkpoint(db, p); return err })
			}},
			{"CompactLogicalOnline", func(p string) error {
				return online(p, mode.read, "", func(*sqlite.DB) error { _, err := CompactLogicalOnline(p); return err })
			}},
			{"CompactOnline", func(p string) error {
				return online(p, mode.read, "", func(db *sqlite.DB) error {
					if _, err := db.Exec(`VACUUM`); err != nil {
						return err
					}
					_, err := CompactOnline(p, 0, nil)
					return err
				})
			}},
			{"Compact", func(p string) error { return Compact(sqlite.Config{Path: p}, mode.read) }},
			{"CompactLogical", func(p string) error { return CompactLogical(sqlite.Config{Path: p}, mode.read) }},
			{"Snapshot", func(p string) error {
				if err := Snapshot(p+".copy", p, mode.read, mode.create); err != nil {
					return err
				}
				return os.Rename(p+".copy", p)
			}},
		}
		if len(mode.create.Recipients) > 0 {
			ops = append(ops, op{"Compact, sealed again", func(p string) error {
				again := mode.create
				again.Identities, again.Authenticate = mode.read.Identities, false
				return Compact(sqlite.Config{Path: p}, again)
			}})
			members := keyring.Membership{Masters: mode.create.Masters, Writers: mode.create.Writers, Members: mode.create.Recipients}
			ops = append(ops,
				op{"Rewrap", func(p string) error { return Rewrap(p, mode.read.Identities[0], mode.read.WriteAs, members) }},
				op{"Rekey", func(p string) error { return Rekey(p, mode.read.Identities[0], mode.read.WriteAs, members) }})
		}
		for _, op := range ops {
			t.Run(mode.name+"/"+op.name, func(t *testing.T) {
				path := seedVault(t, mode.create)
				if err := op.run(path); err != nil {
					t.Fatal(err)
				}
				if _, err := readVault(path, mode.read); err != nil {
					t.Fatalf("read back: %v", err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				sb, _ := authoritativeRoot(t, raw)
				c := loadAtRest(t, path, mode.read)
				if !hmac.Equal(sb.rootMAC[:], sb.computeMAC(deriveMacKey(c.dek), c.keyslotBlob)) {
					t.Error("the root's HMAC is not keyed by the container's data key")
				}
				if signed := keyring.VerifyState(c.writers, sb.signedState(), sb.writerSig[:]); signed != (len(mode.create.Writers) > 0) {
					t.Errorf("signed by a writer = %v", signed)
				}
				if sb.authenticated != mode.authenticated {
					t.Errorf("authenticated = %v, was %v", sb.authenticated, mode.authenticated)
				}
			})
		}
	}
}

// TestCipherChangeWithRecipientsIsTampering: an unwrapped data key that does not
// fit the cipher the root names shows that the root was changed, in either
// direction.
func TestCipherChangeWithRecipientsIsTampering(t *testing.T) {
	create, read := recipientOptions(t)
	for cipher, other := range map[crypto.Cipher]uint8{crypto.Adiantum: encAESXTS, crypto.AESXTS: encAdiantum} {
		create.Cipher = cipher
		path := seedVault(t, create)
		editRoot(t, path, func(s *superblock) { s.enc = other })
		if err := openErr(path, read); !errors.Is(err, ErrTampered) {
			t.Errorf("%v container relabeled: %v, want ErrTampered", cipher, err)
		}
	}
}

// TestKeyslotSwapIsTampering: who may write or administer is listed in the keyslot,
// in the clear, next to a data key wrapped for the recipients. Someone without the
// key can put that wrapped key in a keyslot with a list of their own. An open that
// pins no masters takes the list as it is, but not the root over it.
func TestKeyslotSwapIsTampering(t *testing.T) {
	forger, forgerID, err := keyring.GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	// A flat keyslot starts with its version and the numbers of masters and writers,
	// each followed by that many ed25519 keys. Take the forger's from one of theirs.
	theirs, err := keyring.SealKeyslot(randKey(t), keyring.Membership{Masters: []keyring.MasterRecipient{forger}}, forgerID)
	if err != nil {
		t.Fatal(err)
	}
	pub := theirs[2:][:ed25519.PublicKeySize]

	create, read := recipientOptions(t)
	create.Authenticate = true
	seed := seedVault(t, create)
	c := loadAtRest(t, seed, read)
	blob := append([]byte{c.keyslotBlob[0], 0, 1}, pub...)
	blob = append(blob, c.keyslotBlob[3:]...)
	if _, writers, err := keyring.OpenKeyslot(blob, nil, read.Identities...); err != nil || len(writers) != 1 {
		t.Fatalf("the forged keyslot: %d writers, %v", len(writers), err)
	}
	framed := binary.LittleEndian.AppendUint32([]byte(keyslotBanner), uint32(len(blob)))
	framed = append(framed, blob...)
	if len(framed) > defaultBlockSize {
		t.Fatalf("the forged keyslot takes %d bytes, more than its block", len(framed))
	}
	framed = append(framed, make([]byte, defaultBlockSize-len(framed))...)
	intact, err := os.ReadFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	end := (len(intact) + defaultBlockSize - 1) / defaultBlockSize * defaultBlockSize

	for _, tc := range []struct {
		name string
		off  int
		edit func(*superblock)
	}{
		{"in place, root untouched", int(c.keyslotOffset), nil},
		{"at another offset, root signed by the forger", end, func(s *superblock) {
			s.keyslotOffset = uint64(end)
			s.generation = 1 << 40 // past any anchor
			copy(s.writerSig[:], keyring.SignState(forgerID, s.signedState()))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append([]byte(nil), intact...)
			raw = append(raw, make([]byte, max(0, tc.off+defaultBlockSize-len(raw)))...)
			copy(raw[tc.off:], framed)
			path := filepath.Join(t.TempDir(), "swapped.vault")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.edit != nil {
				editRoot(t, path, tc.edit)
			}
			if err := openErr(path, read); !errors.Is(err, ErrTampered) {
				t.Errorf("open = %v, want ErrTampered", err)
			}
			// Key management pins no masters, and would act on the forged list.
			err := Rewrap(path, read.Identities[0], nil, keyring.Membership{Members: create.Recipients})
			if !errors.Is(err, ErrTampered) {
				t.Errorf("Rewrap = %v, want ErrTampered", err)
			}
		})
	}
}

// TestOnlyWritersSign: the data key, which a read-only recipient has, is enough for
// the HMAC but not for the signature. And an identity that is not a listed writer
// is refused at the open, rather than sign a commit nobody then accepts.
func TestOnlyWritersSign(t *testing.T) {
	create, read := writerOptions(t)
	path := seedVault(t, create)
	_, stranger, err := keyring.GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	asStranger := read
	asStranger.WriteAs = stranger
	if err := openErr(path, asStranger); !errors.Is(err, ErrReadOnlyRecipient) {
		t.Errorf("open to write as a stranger = %v, want ErrReadOnlyRecipient", err)
	}
	// Nor may it borrow the role of a writer who has the database open here; and next
	// to a reader the reason is the same.
	for name, opts := range map[string]Options{
		"writer": {Identities: []keyring.Identity{create.SignWith}, WriteAs: create.WriteAs},
		"reader": read,
	} {
		db, err := Open(context.Background(), sqlite.Config{Path: path}, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.Ping(); err != nil {
			t.Fatal(err)
		}
		if err := openErr(path, asStranger); !errors.Is(err, ErrReadOnlyRecipient) {
			t.Errorf("open as a stranger next to a %s = %v, want ErrReadOnlyRecipient", name, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	c := loadAtRest(t, path, read)
	editRoot(t, path, func(s *superblock) {
		s.generation++
		copy(s.rootMAC[:], s.computeMAC(c.macKey, c.keyslotBlob))
	})
	if err := openErr(path, read); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("open of a root its reader sealed = %v, want ErrUnauthorized", err)
	}
}

// TestCompactRotatesWriter: Compact under a new key can hand the container to a new
// writer, which the old keyslot does not list.
func TestCompactRotatesWriter(t *testing.T) {
	create, read := writerOptions(t)
	path := seedVault(t, create)
	writer, writerID, err := keyring.GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	next := create
	next.Identities = []keyring.Identity{create.SignWith}
	// With no one to seal to, the keyslot is kept, and WriteAs is its writer.
	keep := Options{Identities: next.Identities, Writers: create.Writers, WriteAs: create.WriteAs}
	if err := Compact(sqlite.Config{Path: path}, keep); err != nil {
		t.Fatalf("keeping the keyslot: %v", err)
	}
	next.Writers, next.WriteAs = []keyring.WriterRecipient{writer}, writerID
	if err := Compact(sqlite.Config{Path: path}, next); err != nil {
		t.Fatal(err)
	}
	if _, err := readVault(path, read); err != nil {
		t.Errorf("read back: %v", err)
	}
	if err := openErr(path, Options{Identities: []keyring.Identity{writerID}, WriteAs: writerID}); err != nil {
		t.Errorf("open as the new writer: %v", err)
	}
	if err := openErr(path, Options{Identities: []keyring.Identity{create.SignWith}, WriteAs: create.WriteAs}); !errors.Is(err, ErrReadOnlyRecipient) {
		t.Errorf("open as the old writer = %v, want ErrReadOnlyRecipient", err)
	}
}

// TestNewWriterSignedPool: a second connection to a writer-signed container this
// process has only just created writes as the first does.
func TestNewWriterSignedPool(t *testing.T) {
	create, _ := writerOptions(t)
	create.Identities = []keyring.Identity{create.SignWith} // a later connection unwraps the keyslot
	ctx := context.Background()
	db, err := Open(ctx, sqlite.Config{Path: filepath.Join(t.TempDir(), "new.vault")}, create)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := first.ExecContext(ctx, `CREATE TABLE t(v)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
		t.Errorf("second connection: %v", err)
	}
}

// TestModeKeptByKeyManagement: nothing that changes the keyslot in place can turn a
// container into a writer-signed one or back, which would leave a root its keyslot
// contradicts. Each refuses, and leaves the file usable.
func TestModeKeptByKeyManagement(t *testing.T) {
	asWriter, _ := writerOptions(t)
	id := asWriter.SignWith
	symmetric := Options{Masters: asWriter.Masters, SignWith: id, Recipients: asWriter.Recipients, Authenticate: true}
	withWriters := keyring.Membership{Masters: asWriter.Masters, Writers: asWriter.Writers}
	noWriters := keyring.Membership{Masters: asWriter.Masters}
	reseal := asWriter
	reseal.Identities, reseal.Writers = []keyring.Identity{id}, nil
	for _, tc := range []struct {
		name   string
		create Options
		op     func(path string) error
	}{
		{"Rewrap adds writers", symmetric, func(p string) error { return Rewrap(p, id, asWriter.WriteAs, withWriters) }},
		{"Rekey adds writers", symmetric, func(p string) error { return Rekey(p, id, asWriter.WriteAs, withWriters) }},
		{"Rewrap drops writers", asWriter, func(p string) error { return Rewrap(p, id, asWriter.WriteAs, noWriters) }},
		{"Rekey drops writers", asWriter, func(p string) error { return Rekey(p, id, asWriter.WriteAs, noWriters) }},
		{"Compact drops writers", asWriter, func(p string) error { return Compact(sqlite.Config{Path: p}, reseal) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := seedVault(t, tc.create)
			if err := tc.op(path); err == nil {
				t.Error("not refused")
			}
			if _, err := readVault(path, Options{Identities: []keyring.Identity{id}, Masters: asWriter.Masters}); err != nil {
				t.Errorf("read back: %v", err)
			}
		})
	}
}
