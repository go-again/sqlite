package vault

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/crypto"
	sqlite3 "modernc.org/sqlite/lib"
)

// At-rest encryption reuses vfs/crypto's length-preserving page cipher
// ([crypto.PageCipher]), applied per block-aligned slot extent inside the
// storage engine (compress first, then encrypt — ciphertext is incompressible).
// The cipher adds no nonce, tag or length, so a slot stays the size it would be
// in the clear. The data slots, the directory segments and the segment index are
// encrypted; the superblock is not, as an open reads it to find the key, but
// every encrypted container's superblock carries an HMAC keyed from the data key
// over its fields and the keyslot (the root). Authenticated mode adds a hash of
// each slot and segment below that root; without it, the pages themselves have
// no integrity tag (as in vfs/crypto). The superblock's enc byte records the
// cipher so a reopen knows to decrypt.

// Cipher domain bytes (the file-kind tweak ingredient), distinct per on-disk
// unit so a ciphertext can't be replayed as a different one. Grouped persistent
// (the container's own at-rest extents) then transient (the pass-through journal,
// WAL, and temp files), assigned sequentially.
const (
	// Persistent container extents.
	domainPageData  byte = 1 // a compressed data slot
	domainDirectory byte = 2 // a page-directory segment; cipher tweak = segment index
	domainSegIndex  byte = 3 // the segment index; the root the superblock hashes/signs

	// Transient pass-through files (recreated each session).
	domainJournal     byte = 4 // the rollback journal (-journal)
	domainWAL         byte = 5 // the write-ahead log (-wal)
	domainTempDB      byte = 6 // a temporary database
	domainTempJournal byte = 7 // a temporary database's journal
	domainSubJournal  byte = 8 // a statement sub-journal
	domainTempAux     byte = 9 // anonymous / super-journal / other transient temp files
)

// dirCanary is a known plaintext written at the front of the encrypted segment
// index. After decrypting it, a mismatch means the key is wrong — a crisp signal
// ([ErrWrongKey]) instead of a downstream parse/decompress failure. It is branded
// from (and so versioned with) the container's [superblockMagic], keeping the
// on-disk branding in one place; dirCanaryLen bytes, always present in an
// encrypted container (even an empty one writes a canary-only index).
const dirCanaryLen = 16

// dirCanary is superblockMagic ("VAULTv01") followed by "-canary", NUL-padded to
// dirCanaryLen, e.g. "VAULTv01-canary\0".
var dirCanary = func() (c [dirCanaryLen]byte) {
	copy(c[:], superblockMagic+"-canary")
	return
}()

// ErrWrongKey reports that the supplied key (of the right cipher) is not the
// container's: neither the root's HMAC nor the directory canary matches it. Test
// for it with [errors.Is].
//
// It is not proof that the file is intact. The canary is what tells a wrong key
// from a changed file, and someone without the key can replace it.
var ErrWrongKey = errors.New("vault: wrong encryption key")

// superblock.enc markers. 0 means unencrypted; the cipher kinds are offset by
// one from [crypto.Cipher] so that crypto.Adiantum (value 0) is distinguishable
// from "unencrypted" on disk.
const (
	encNone     uint8 = 0
	encAdiantum uint8 = 1
	encAESXTS   uint8 = 2
)

// ErrEncrypted reports that the container is encrypted but no (matching) key or
// identity was supplied in [Options]. Test for it with [errors.Is].
var ErrEncrypted = errors.New("vault: database is encrypted; a matching key or identity is required")

// ErrNoIdentity reports that none of the supplied [Options.Identities] could
// unwrap the data key of a recipients-encrypted database. Test with [errors.Is].
var ErrNoIdentity = errors.New("vault: no supplied identity matched a keyslot")

// ErrUnauthorized reports a signature that is missing or not by a key the opener
// trusts. It has two causes: the keyslot is not signed by any of the
// [Options.Masters] passed to the open, or the last commit of a writer-signed
// container was made with the data key but not signed by one of the writers the
// keyslot lists. Damage to a keyslot breaks its signature too, and so can look the
// same to an open that pins masters. A directory, page or root changed without the
// data key is [ErrTampered] instead. Test with [errors.Is].
var ErrUnauthorized = errors.New("vault: not signed by a trusted key (keyslot by a master, or commit by a writer)")

// ErrNotAuthenticated reports that [Options.Authenticate] was set on the open of an
// encrypted container that was created without authentication. That is no sign of
// tampering, but nothing would show it if a page had been tampered with. Open
// it without the option to accept that; [Snapshot] with the option in its write
// options makes an authenticated copy. Test with [errors.Is].
var ErrNotAuthenticated = errors.New("vault: container is not authenticated, and Options.Authenticate requires it")

// ErrNotMaster reports that a non-master tried to change the recipient set of a
// master-protected database (use a master identity for [Rewrap]/[Rekey]). Test
// with [errors.Is].
var ErrNotMaster = errors.New("vault: only a master can change the recipient set")

// ErrReadOnlyRecipient reports a write attempt on an authenticated database
// opened without a writer identity ([Options.WriteAs]) — a read-only recipient —
// or an open with one that the database does not list as a writer.
// Test with [errors.Is], which matches a statement's error too: that is a
// [sqlite.Error] carrying the result code vault reports for the refused write
// (an SQLITE_IOERR extended code of vault's own).
var ErrReadOnlyRecipient error = readOnlyRecipientError{}

// readOnlyRecipientError is the type of [ErrReadOnlyRecipient]. SQLite passes on
// only the result code of a failed write, so the sentinel exposes that code for
// [sqlite.Error.Is] to match.
type readOnlyRecipientError struct{}

func (readOnlyRecipientError) Error() string {
	return "vault: read-only recipient; writes require a writer identity (Options.WriteAs)"
}

// codeReadOnlyRecipient is the result code of a write vault refuses to a
// read-only recipient: an SQLITE_IOERR extended code SQLite does not define,
// so it means only this. An I/O error keeps SQLite's handling of a failed
// write (the transaction rolls back) exactly as for any other.
const codeReadOnlyRecipient = sqlite3.SQLITE_IOERR | 0xF0<<8

// ExtendedCode is the SQLite result code of a write refused to a read-only
// recipient.
func (readOnlyRecipientError) ExtendedCode() int { return codeReadOnlyRecipient }

// errRecipientWrite is [ErrReadOnlyRecipient] as a VFS method returns it, so
// SQLite reports codeReadOnlyRecipient for the statement.
var errRecipientWrite = &vfs.VFSError{Code: codeReadOnlyRecipient, Err: ErrReadOnlyRecipient}

// errRoleMismatch rejects a second opener whose write role differs from the
// already-open shared container's (a path is opened under one role per process).
var errRoleMismatch = errors.New("vault: database already open under a different write role")

// ErrTampered reports that a container failed its integrity check (corruption or
// tampering): in any encrypted container the root, which holds the authenticated
// flag, and the keyslot; in an authenticated one the directory and the pages too,
// and so a file cut short. (Damage to a key wrapped in the keyslot can look like no
// match for the identity instead, [ErrNoIdentity].) Damage to a page fails whatever reads it: the open, for
// the first page, or a later query. Any other fails the open, except a superblock
// whose checksum is wrong, which counts as an interrupted commit (see
// [Options.Anchor]). Test with [errors.Is], which matches in each case: a query's
// error is a [sqlite.Error] carrying SQLITE_IOERR_AUTH, the code vault reports for
// both, so a connection the pool opens later matches too.
var ErrTampered error = tamperedError{}

// tamperedError is the type of [ErrTampered]. SQLite passes on only the result
// code of a failed page read, so the sentinel exposes that code for
// [sqlite.Error.Is] to match.
type tamperedError struct{}

func (tamperedError) Error() string {
	return "vault: container failed integrity verification (tampered or corrupt)"
}

// ExtendedCode is the SQLite result code of a page that failed authentication.
func (tamperedError) ExtendedCode() int { return sqlite.SQLITE_IOERR_AUTH }

// macKeyInfo domain-separates the data key when deriving the per-database MAC key
// of the root. Bump the suffix on any breaking change.
var macKeyInfo = []byte("vault-mac-v1")

// deriveMacKey derives the symmetric root-MAC key from the data key. The cipher
// uses the data key directly; the MAC key is an independent, domain-separated
// derivative (HMAC as a KDF), so the two never share key material.
func deriveMacKey(dek []byte) []byte { return macTag(dek, macKeyInfo) }

// macTag is HMAC-SHA256 of key over the concatenated msg — both the KDF above and
// the MAC of a superblock.
func macTag(key []byte, msg ...[]byte) []byte {
	h := hmac.New(sha256.New, key)
	for _, m := range msg {
		h.Write(m)
	}
	return h.Sum(nil)
}

// mapKeyslotErr translates keyring's keyslot errors to the typed vault errors
// (no match → ErrNoIdentity, unsigned/forged under pinning → ErrUnauthorized,
// non-master administering → ErrNotMaster).
func mapKeyslotErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, keyring.ErrNoMatch):
		return ErrNoIdentity
	case errors.Is(err, keyring.ErrUnauthorizedKeyslot):
		return ErrUnauthorized
	case errors.Is(err, keyring.ErrNotMaster):
		return ErrNotMaster
	default:
		return err
	}
}

// useKey installs the data key: the page cipher built from it, the key of the
// root's HMAC, and whether ed25519 writers sign the root too. Every path that sets
// or replaces the data key goes through here, so none can commit a root under the
// MAC key of another. dek is copied, as a raw key is the caller's slice.
func (c *container) useKey(cph crypto.PageCipher, enc uint8, dek []byte, writerSigned bool) {
	c.cipher, c.enc, c.dek = cph, enc, append([]byte(nil), dek...)
	c.macKey, c.writerSigned = deriveMacKey(c.dek), writerSigned
}

// verifyRoot checks the proofs an encrypted container's root carries, once its key
// is resolved. The HMAC comes first: a root that fails it was changed by someone
// without the key, and nothing in it means anything. The writer signature then
// keeps out those who have the key but may not write.
func (c *container) verifyRoot(sb *superblock) error {
	if !hmac.Equal(sb.computeMAC(c.macKey, c.keyslotBlob), sb.rootMAC[:]) {
		return c.rootMismatch(sb)
	}
	if !c.writerSigned {
		return nil
	}
	// A keyslot that authorizes writers requires authenticated mode. Clearing the
	// flag would strip the per-slot hashes, and with them all the signature vouches
	// for below the root. The HMAC above passed, so whoever cleared it had the data
	// key but did not sign as a writer.
	if !c.authenticated {
		return ErrUnauthorized
	}
	// c.writers is what the keyslot pins, which is only as good as the signature on
	// that: see [Options.Masters].
	if !keyring.VerifyState(c.writers, sb.signedState(), sb.writerSig[:]) {
		return ErrUnauthorized
	}
	return checkWriter(c.writers, c.writeAs)
}

// checkWriter refuses an identity to write as that is not one of the keyslot's
// writers, removed since perhaps: its first commit would leave a root nobody
// accepts.
func checkWriter(writers []ed25519.PublicKey, id keyring.WriterIdentity) error {
	probe := []byte("vault: writer check") // shorter than any signed state
	if id != nil && !keyring.VerifyState(writers, probe, keyring.SignState(id, probe)) {
		return fmt.Errorf("%w; Options.WriteAs is not one of this database's writers", ErrReadOnlyRecipient)
	}
	return nil
}

// rootMismatch explains a root whose HMAC does not verify: with the right key the
// file was changed, otherwise the key is wrong.
//
// An unwrapped keyslot has already proved its data key. A raw key is proved by the
// canary at the front of the segment index — provided the index is the one the
// superblock describes. An index that is missing or fails its checksum is damage
// whatever the key: every commit of an encrypted container writes one, even for an
// empty database.
func (c *container) rootMismatch(sb *superblock) error {
	if sb.keyslotOffset != 0 || sb.dirBlocks == 0 {
		return ErrTampered
	}
	buf := make([]byte, uint64(sb.dirBlocks)*c.blockSize)
	if _, err := c.back.ReadAt(buf, int64(sb.dirOffset)); err != nil {
		return fmt.Errorf("read segment index: %w", err)
	}
	if c.readVerifyDecrypt(buf, sb.dirChecksum, 0, domainSegIndex) && !bytes.Equal(buf[:dirCanaryLen], dirCanary[:]) {
		return ErrWrongKey
	}
	return ErrTampered
}

// damaged classifies err, a fault in the directory of a container whose root has
// verified. In an authenticated container the root vouches for the directory, and
// so for how long the file is: a fault is [ErrTampered], whichever kind of root it
// is and whichever check found it. In any other it is only corruption.
func (c *container) damaged(err error) error {
	if !c.authenticated {
		return err
	}
	return fmt.Errorf("%w: %w", ErrTampered, err)
}

func encByte(c crypto.Cipher) (uint8, error) {
	switch c {
	case crypto.Adiantum:
		return encAdiantum, nil
	case crypto.AESXTS:
		return encAESXTS, nil
	default:
		return 0, fmt.Errorf("vault: unknown cipher %v", c)
	}
}

func cipherForEnc(enc uint8) (crypto.Cipher, bool) {
	switch enc {
	case encAdiantum:
		return crypto.Adiantum, true
	case encAESXTS:
		return crypto.AESXTS, true
	default:
		return 0, false
	}
}

// keyConfig carries the encryption inputs from [Options] to the container, which
// resolves the data key — directly (a raw key) or by unwrapping a keyslot (for
// recipients) — and builds the page cipher at open.
type keyConfig struct {
	cipher       crypto.Cipher
	rawKey       []byte
	recipients   []keyring.Recipient
	identities   []keyring.Identity
	masters      []keyring.MasterRecipient // create: pinned admins; open: trusted admins
	signWith     keyring.MasterIdentity    // create: who signs the keyslot
	writers      []keyring.WriterRecipient // create: authorized writers (authenticated mode)
	writeAs      keyring.WriterIdentity    // who signs commits on this connection
	authenticate bool                      // symmetric (MAC'd) authenticated mode, without ed25519 writers
	anchor       ReplayAnchor              // external monotonic replay floor (requires authenticated mode)

	// preserve, when set, makes a fresh container reproduce a SOURCE container's
	// encryption verbatim — the same data key and sealed keyslot, not a new key or a
	// re-seal to a new recipient set. It is what lets [Compact] run with only a read
	// identity (no write creds): the densely-repacked copy keeps the existing
	// membership. Set only by the rewrite path; mutually exclusive with the create
	// inputs above.
	preserve *preservedKey

	// ctx, when set, is the context of an [Open] in progress: loading the
	// container checks it between reads (see newContainerOver). It never
	// outlives that Open, and the offline paths leave it nil.
	ctx context.Context

	// owner is the VFS opening the main database, set by [VFS.Open]. A container
	// that VFS loaded or created lets its later connections in without checking
	// the key again (see [container.matchesKeyConfig]).
	owner *VFS
}

// interrupted reports why loading the container should stop: kc.ctx's error
// once it is done, else nil.
func (kc keyConfig) interrupted() error {
	if kc.ctx == nil {
		return nil
	}
	return kc.ctx.Err()
}

// preservedKey is a source container's resolved encryption state, copied into a
// rewrite's destination so it keeps the same data key and membership (see
// [keyConfig.preserve]).
type preservedKey struct {
	dek     []byte
	keyslot []byte // empty for a raw-key source
	enc     uint8
	auth    bool                   // source authenticated mode
	writers []ed25519.PublicKey    // writer mode: the authorized writer set (empty ⇒ symmetric/none)
	writeAs keyring.WriterIdentity // writer mode: who re-signs the copy's commits (nil ⇒ cannot rewrite)
}

func (kc keyConfig) encrypting() bool {
	return len(kc.rawKey) > 0 || len(kc.recipients) > 0 || len(kc.identities) > 0 || len(kc.masters) > 0
}

// keyConfigFromOptions validates and extracts the encryption inputs. Key and
// Recipients/Masters/Writers are mutually exclusive.
func keyConfigFromOptions(opts Options) (keyConfig, error) {
	if len(opts.Key) > 0 && (len(opts.Recipients) > 0 || len(opts.Masters) > 0 || len(opts.Writers) > 0) {
		return keyConfig{}, errors.New("vault: set either Options.Key or Options.Recipients/Masters/Writers, not both")
	}
	kc := keyConfig{
		cipher:       opts.Cipher,
		rawKey:       opts.Key,
		recipients:   opts.Recipients,
		identities:   opts.Identities,
		masters:      opts.Masters,
		signWith:     opts.SignWith,
		writers:      opts.Writers,
		writeAs:      opts.WriteAs,
		authenticate: opts.Authenticate,
		anchor:       opts.Anchor,
	}
	if opts.Authenticate && !kc.encrypting() {
		return keyConfig{}, errors.New("vault: Options.Authenticate requires encryption (set Options.Key or Options.Recipients)")
	}
	if opts.Anchor != nil && !opts.Authenticate && len(opts.Writers) == 0 {
		return keyConfig{}, errors.New("vault: Options.Anchor requires authenticated mode (set Options.Authenticate or Options.Writers)")
	}
	return kc, nil
}

// initCipherForCreate resolves the cipher for a brand-new container: a raw key
// directly, or a random data key wrapped to the recipients (writing the keyslot
// block). It sets c.cipher/c.enc/c.keyslotOffset; the caller holds the allocator
// ready and commits afterward.
func (c *container) initCipherForCreate(kc keyConfig) error {
	// Reproduce a source container's encryption verbatim (Compact -identity): same
	// data key, same sealed keyslot, no re-seal. Handled before the guards below
	// because it legitimately carries identities but no create creds.
	if kc.preserve != nil {
		return c.initCipherFromPreserved(kc.preserve)
	}
	// Identities alone open an EXISTING encrypted container; they carry no material
	// to create one with. Without this guard such a create would fall through the
	// switch and silently produce a plaintext container (a data-exposure footgun,
	// e.g. via Compact passed only Identities).
	if len(kc.rawKey) == 0 && len(kc.recipients) == 0 && len(kc.masters) == 0 && len(kc.identities) > 0 {
		return errors.New("vault: creating an encrypted container needs Options.Key or Options.Recipients (Options.Identities alone only opens an existing one)")
	}
	switch {
	case len(kc.rawKey) > 0:
		cph, err := crypto.NewCipher(kc.cipher, kc.rawKey)
		if err != nil {
			return err
		}
		enc, err := encByte(kc.cipher)
		if err != nil {
			return err
		}
		c.useKey(cph, enc, kc.rawKey, false)
		c.authenticated = kc.authenticate
	case len(kc.recipients) > 0 || len(kc.masters) > 0:
		dek := make([]byte, crypto.KeyLen(kc.cipher))
		if _, err := rand.Read(dek); err != nil {
			return err
		}
		cph, err := crypto.NewCipher(kc.cipher, dek)
		if err != nil {
			return err
		}
		enc, err := encByte(kc.cipher)
		if err != nil {
			return err
		}
		if len(kc.writers) > 0 {
			if len(kc.masters) == 0 {
				return errors.New("vault: Options.Writers requires Options.Masters (an admin authorizes the writer list)")
			}
			if !keyring.WriterAuthorized(kc.writers, kc.writeAs) {
				return errors.New("vault: Options.WriteAs must be one of Options.Writers")
			}
		}
		blob, err := keyring.SealKeyslot(dek, keyring.Membership{Masters: kc.masters, Writers: kc.writers, Members: kc.recipients}, kc.signWith)
		if err != nil {
			return err
		}
		off, err := c.writeKeyslot(blob)
		if err != nil {
			return err
		}
		writerSigned := len(kc.writers) > 0
		c.useKey(cph, enc, dek, writerSigned)
		c.keyslotOffset, c.keyslotBlob = off, blob
		c.authenticated = writerSigned || kc.authenticate
		if writerSigned {
			c.writeAs = kc.writeAs
		}
	}
	return nil
}

// initCipherFromPreserved builds the cipher for a fresh container from a source's
// resolved key material: the same data key and, unless it is a raw key, a verbatim
// copy of its sealed keyslot, so the rewrite keeps the source's membership and
// whether it is authenticated. In writer mode the source's writers carry over and
// the commits re-sign with p.writeAs (which the caller has verified is present).
func (c *container) initCipherFromPreserved(p *preservedKey) error {
	kind, ok := cipherForEnc(p.enc)
	if !ok {
		return fmt.Errorf("vault: unknown on-disk cipher marker %d", p.enc)
	}
	cph, err := crypto.NewCipher(kind, p.dek)
	if err != nil {
		return err
	}
	if len(p.keyslot) > 0 {
		if c.keyslotOffset, err = c.writeKeyslot(p.keyslot); err != nil {
			return err
		}
		c.keyslotBlob = p.keyslot
	}
	c.useKey(cph, p.enc, p.dek, len(p.writers) > 0)
	c.authenticated = p.auth
	c.writers = p.writers
	c.writeAs = p.writeAs
	return nil
}

// resolveCipherForOpen resolves the cipher for an existing container from its
// superblock: validates the supplied key/identities against the on-disk enc and
// keyslot, builds the cipher, and returns the keyslot's block count (0 if none)
// so the caller can reserve it in the allocator.
//
// The enc marker and the keyslot offset are read before the root's HMAC can be
// checked, since they say how to get the key it is checked with. A value no
// commit writes is still [ErrTampered] whenever that can be told: an unencrypted
// superblock that carries any encryption field, a raw key under which the
// segment index still decrypts to the canary, and a keyslot whose data key does
// not verify the root.
func (c *container) resolveCipherForOpen(kc keyConfig, sb *superblock, fileSize int64) (keyslotBlocks uint32, err error) {
	if sb.enc == encNone {
		if sb.keyslotOffset != 0 || sb.authenticated || sb.dirHash != ([dirHashLen]byte{}) || sb.seal != (walSeal{}) || sb.writerSig != ([writerSigLen]byte{}) || sb.rootMAC != ([macTagLen]byte{}) {
			return 0, fmt.Errorf("%w: an unencrypted superblock carries encryption fields", ErrTampered)
		}
		if kc.encrypting() {
			if c.rawKeyFits(kc, sb) {
				return 0, fmt.Errorf("%w: the superblock says unencrypted, but the key decrypts the container", ErrTampered)
			}
			return 0, errors.New("vault: database is not encrypted, but a key or recipients were supplied")
		}
		return 0, nil
	}
	kind, known := cipherForEnc(sb.enc)
	var dek []byte
	if sb.keyslotOffset != 0 { // recipients mode
		if len(kc.identities) == 0 {
			if c.rawKeyFits(kc, sb) {
				return 0, fmt.Errorf("%w: the superblock names a keyslot, but the key decrypts the container", ErrTampered)
			}
			return 0, ErrEncrypted
		}
		blob, nb, rerr := c.readKeyslot(sb.keyslotOffset, fileSize)
		if rerr != nil {
			return 0, rerr
		}
		keyslotBlocks = nb
		c.keyslotBlob = blob
		var ws []ed25519.PublicKey
		dek, ws, err = keyring.OpenKeyslot(blob, kc.masters, kc.identities...)
		switch {
		case errors.Is(err, keyring.ErrNoMatch), errors.Is(err, keyring.ErrUnauthorizedKeyslot):
			return 0, mapKeyslotErr(err)
		case err != nil: // not a keyslot any seal writes
			return 0, fmt.Errorf("%w: %w", ErrTampered, err)
		}
		c.writers = ws
		if !known || crypto.KeyLen(kind) != len(dek) {
			// The keyslot's key was made for the container's cipher, and proves
			// whether the root, enc marker included, is as a commit wrote it.
			if !hmac.Equal(sb.computeMAC(deriveMacKey(dek), blob), sb.rootMAC[:]) {
				return 0, fmt.Errorf("%w: the cipher marker %d was changed", ErrTampered, sb.enc)
			}
		}
	} else { // raw-key mode
		if len(kc.rawKey) == 0 {
			return 0, ErrEncrypted
		}
		dek = kc.rawKey
	}
	if !known {
		if sb.keyslotOffset == 0 && c.rawKeyFits(kc, sb) {
			return 0, fmt.Errorf("%w: the cipher marker %d was changed", ErrTampered, sb.enc)
		}
		return 0, fmt.Errorf("vault: unknown on-disk cipher marker %d", sb.enc)
	}
	cph, err := crypto.NewCipher(kind, dek)
	if err != nil {
		if sb.keyslotOffset != 0 || c.rawKeyFits(kc, sb) {
			// The key was made for the container's cipher, so a superblock naming
			// one it does not fit was changed.
			err = fmt.Errorf("%w: %w", ErrTampered, err)
		}
		return 0, err
	}
	c.useKey(cph, sb.enc, dek, len(c.writers) > 0)
	c.keyslotOffset = sb.keyslotOffset
	// In authenticated mode the opener may sign commits (writeAs) or, without one,
	// is a read-only recipient. The writer set verified against is c.writers above.
	c.authenticated = sb.authenticated
	if c.authenticated {
		c.seal, c.sealCommitted = sb.seal, sb.seal
	} else if sb.seal != (walSeal{}) {
		// Only an authenticated commit seals a -wal.
		return 0, fmt.Errorf("%w: a container that is not authenticated seals a -wal", ErrTampered)
	}
	c.writeAs = kc.writeAs
	return keyslotBlocks, nil
}

// rawKeyFits reports whether kc's raw key, under either cipher, decrypts the
// segment index sb names to the canary: proof that the container was encrypted
// under that key, whatever the superblock now says. Every cipher the key fits is
// tried, as an open takes the cipher from the superblock, not from
// [Options.Cipher].
func (c *container) rawKeyFits(kc keyConfig, sb *superblock) bool {
	if len(kc.rawKey) == 0 || sb.dirBlocks == 0 {
		return false
	}
	ct := make([]byte, uint64(sb.dirBlocks)*c.blockSize)
	if _, err := c.back.ReadAt(ct, int64(sb.dirOffset)); err != nil {
		return false
	}
	buf := make([]byte, len(ct))
	for _, kind := range []crypto.Cipher{crypto.Adiantum, crypto.AESXTS} {
		cph, err := crypto.NewCipher(kind, kc.rawKey)
		if err != nil {
			continue // the key is not that cipher's length
		}
		copy(buf, ct)
		cph.Decrypt(buf, 0, domainSegIndex)
		if bytes.Equal(buf[:dirCanaryLen], dirCanary[:]) {
			return true
		}
	}
	return false
}

// matchesKeyConfig reports whether kc unlocks this already-open container with
// the same data key it was opened under. It is the guard on the container
// registry: a second opener of the same path (a different VFS / Open call)
// shares the live in-memory container, so it must prove it holds the right key
// rather than silently inheriting the first opener's cipher. Connections of the
// VFS that loaded or created the container pass without a check (same kc); a
// mismatched key/identity, or a key supplied for a plaintext database (or vice
// versa), is rejected.
//
// For recipients mode this re-unwraps the cached keyslot with kc's identities;
// a passphrase recipient therefore re-runs its KDF here, but only once per
// pooled connection's first open, never per query.
func (c *container) matchesKeyConfig(kc keyConfig) error {
	if kc.owner != nil && kc.owner == c.owner {
		// The same VFS, so the same key configuration, which was checked when this
		// container was loaded, or which created it. Checking again would fail a
		// creator that gave Recipients but no Identities: it has nothing to unwrap
		// the keyslot with.
		return nil
	}
	encrypted := c.cipher != nil
	if encrypted != kc.encrypting() {
		if encrypted {
			return ErrEncrypted // live container is encrypted; caller gave no key/identity
		}
		return errors.New("vault: database is not encrypted, but a key or recipients were supplied")
	}
	if !encrypted {
		return nil // both plaintext: nothing to match
	}
	var dek []byte
	var writers []ed25519.PublicKey
	if c.keyslotOffset != 0 { // recipients mode
		if len(kc.identities) == 0 {
			return ErrEncrypted
		}
		d, ws, err := keyring.OpenKeyslot(c.keyslotBlob, kc.masters, kc.identities...)
		if err != nil {
			return mapKeyslotErr(err)
		}
		dek, writers = d, ws
	} else { // raw-key mode
		if len(kc.rawKey) == 0 {
			return ErrEncrypted
		}
		dek = kc.rawKey
	}
	if subtle.ConstantTimeCompare(dek, c.dek) != 1 {
		return ErrWrongKey
	}
	if kc.authenticate && !c.authenticated {
		return ErrNotAuthenticated
	}
	// The write role is a property of the shared container (set by the first
	// opener). A second opener must match it, so a read-only recipient cannot
	// inherit a writer's in-memory signing identity through the registry (nor a
	// writer be wedged behind a read-only container). Within one process a path is
	// opened under a single write role. This is a writer-mode (ed25519) concept:
	// without writers there is no per-connection role, so any key holder shares the
	// container freely.
	if !c.writerSigned {
		return nil
	}
	if err := checkWriter(writers, kc.writeAs); err != nil {
		return err
	}
	if (kc.writeAs == nil) != c.readOnlyRecipient {
		return errRoleMismatch
	}
	return nil
}

// maxKeyslotLen bounds the wrapped-data-key blob read from disk (untrusted): an
// age header for many recipients is well under this.
const maxKeyslotLen = 1 << 20

// keyslotBanner brands the on-disk keyslot block as a gosqlite vault container,
// so the file plainly identifies itself right beside the age envelope it wraps
// (which carries age's own "age-encryption.org/v1"). It is vault's own framing
// around the opaque keyring blob; keyring/age supply no such marker.
const keyslotBanner = "gosqlite.org/vault/v1\n"

// keyslotHeaderLen is the banner plus the 4-byte blob length that precede the
// keyring keyslot blob in the on-disk block.
const keyslotHeaderLen = len(keyslotBanner) + 4

// writeKeyslot allocates a block run and writes the banner-and-length-prefixed
// blob, returning its physical byte offset. The block is referenced only by the
// superblock's keyslotOffset, never the directory.
func (c *container) writeKeyslot(blob []byte) (uint64, error) {
	framed := make([]byte, keyslotHeaderLen+len(blob))
	n := copy(framed, keyslotBanner)
	binary.LittleEndian.PutUint32(framed[n:n+4], uint32(len(blob)))
	copy(framed[keyslotHeaderLen:], blob)
	nb := blocksFor(uint64(len(framed)), c.blockSize)
	off := c.alloc.alloc(nb) * c.blockSize
	buf := make([]byte, nb*c.blockSize)
	copy(buf, framed)
	if _, err := c.back.WriteAt(buf, int64(off)); err != nil {
		return 0, err
	}
	return off, nil
}

// readKeyslot reads the keyslot blob at off — the banner, then the blob length,
// then the keyring blob — returning the blob and the blocks it occupies. The
// banner and length are bounded against the file and maxKeyslotLen (untrusted);
// a block that fails them is no keyslot, so the superblock naming it, or the
// block, was changed.
func (c *container) readKeyslot(off uint64, fileSize int64) (blob []byte, blocks uint32, err error) {
	head := make([]byte, keyslotHeaderLen)
	if _, err := c.back.ReadAt(head, int64(off)); err != nil {
		return nil, 0, fmt.Errorf("vault: read keyslot header: %w", err)
	}
	if string(head[:len(keyslotBanner)]) != keyslotBanner {
		return nil, 0, fmt.Errorf("%w: keyslot banner mismatch", ErrTampered)
	}
	n := binary.LittleEndian.Uint32(head[len(keyslotBanner):])
	if n == 0 || n > maxKeyslotLen || off+uint64(keyslotHeaderLen)+uint64(n) > uint64(fileSize) {
		return nil, 0, fmt.Errorf("%w: keyslot length out of range", ErrTampered)
	}
	blob = make([]byte, n)
	if _, err := c.back.ReadAt(blob, int64(off)+int64(keyslotHeaderLen)); err != nil {
		return nil, 0, fmt.Errorf("vault: read keyslot: %w", err)
	}
	return blob, uint32(blocksFor(uint64(keyslotHeaderLen)+uint64(n), c.blockSize)), nil
}
