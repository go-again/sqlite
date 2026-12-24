package vault

// vfs.go is the live compressing VFS: a pure-Go, file-backed implementation of
// the public vfs.VFS interface whose main-database file is a compressed
// container (container.go) and whose journal/temp files pass straight through to
// the OS. Unlike the snapshot OpenSnapshot (snapshot.go) — which inflates to a
// plaintext working copy and recompresses at Close — this queries the database
// while it stays compressed on disk, durable per transaction.
//
// Multiple connections that open the same path share one container and
// coordinate through the in-process advisory locks (container.go). The default
// journal is rollback; WAL is available via the ShmFile capability (mainFile
// implements ShmGroup).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite "gosqlite.org"
	"gosqlite.org/internal/cabi"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/crypto"
)

// VFS is a registered live compressing VFS. Its Close unregisters it; wire
// it into [sqlite.Config.VFSCloser] (as [Open] does) so a single
// db.Close() both drains the pool and releases the VFS.
type VFS struct {
	name       string
	blockSize  uint64
	pageSize   uint64
	segEntries uint64
	codec      Compression
	keyCfg     keyConfig // encryption inputs from Options (raw key / recipients / identities)

	// tempEncrypted and tempAuth say whether any database this VFS opened is
	// encrypted, and authenticated: from then on its temp files are encrypted,
	// under ephemeral, and tagged in session (see [VFS.sidecarCipher] and
	// [VFS.authenticateSidecar]). A temp file belongs to no one database, so it
	// gets the strongest treatment of any of them. A journal or -wal takes its own
	// database's cipher and state. Pooled connections can open concurrently (each
	// cold connection triggers its own Open), so these are guarded by cipherMu.
	//
	// preserveNewFiles, when set (only by [CompactLogical]), makes a NEW main-DB file
	// created through this VFS — a VACUUM INTO target — seal to the FIRST-opened
	// database's key and membership, and authenticated if it is, rather than failing
	// (identity-only opts cannot create), re-sealing under a fresh key, or dropping
	// the authentication. preserve is that captured key material,
	// taken from the source open and applied to the target create; both are guarded by
	// cipherMu.
	cipherMu      sync.Mutex
	tempEncrypted bool
	tempAuth      bool
	ephemeral     crypto.PageCipher
	mainReadOnly  bool // resolved read-only state of the main-DB open (guarded by cipherMu)
	// mainOpenErr is the error of the last failed main-DB open (guarded by
	// cipherMu). SQLite reduces it to a result code, so Open returns it from
	// here — ErrNoIdentity, ErrWrongKey and the like stay testable with errors.Is.
	mainOpenErr error
	// openCtx is the context of the [Open] call establishing the first
	// connection, set only for that call's duration (guarded by cipherMu): the
	// main-DB open checks it between the reads that load the container, so a
	// canceled Open stops there. Nil at any other time, so no caller's
	// context outlives its Open.
	openCtx          context.Context
	preserveNewFiles bool
	preserve         *preservedKey
	// held lists the containers this VFS created sealed to Recipients. Its
	// Identities, if any, need not open that keyslot, so it may not be able to load
	// them again. The VFS keeps a reference to each until Close, so they stay in
	// the registry while the pool closes and opens connections (guarded by cipherMu).
	held []*container

	// closeMu serializes Close; closed records that it has succeeded. name
	// itself never changes, so Name stays safe to call concurrently.
	closeMu sync.Mutex
	closed  bool
}

// Name is the registered VFS name, for use as sqlite.Config.VFS.
func (v *VFS) Name() string { return v.name }

// Close unregisters the VFS. It refuses, with an error wrapping
// [vfs.ErrInUse], while the VFS is in use — a database opened through it still
// has files open, or a connection opened on it is still open; the VFS stays
// registered, so close those and call Close again. Once it has succeeded,
// further calls are no-ops. Close is safe for concurrent use.
//
// A container the VFS created from [Options.Recipients] stays open until Close,
// so the pool can open new connections without an identity that opens it:
// [Options.Identities] need not be given at create. Close releases it.
func (v *VFS) Close() error {
	v.closeMu.Lock()
	defer v.closeMu.Unlock()
	if v.closed {
		return nil
	}
	if err := vfs.Unregister(v.name); err != nil {
		return err
	}
	v.closed = true
	v.cipherMu.Lock()
	held := v.held
	v.held = nil
	v.cipherMu.Unlock()
	var err error
	for _, c := range held {
		err = errors.Join(err, c.release())
	}
	return err
}

// Open routes the main database to a compressing File and everything else
// (rollback journal, temp DB/journal, super-/sub-journal) to a pass-through
// File. Journals are sequential and transient, so compressing them buys
// nothing and would only complicate recovery.
func (v *VFS) Open(name string, flags vfs.OpenFlags) (vfs.File, vfs.OpenFlags, error) {
	if flags.Has(vfs.OpenMainDB) {
		kc := v.keyCfg
		kc.owner = v
		v.cipherMu.Lock()
		kc.ctx = v.openCtx
		if v.preserveNewFiles {
			// Seal a VACUUM INTO target to the source's key/membership: nil on the first
			// (source) open, set afterward, so initCipherForCreate preserves it.
			kc.preserve = v.preserve
		}
		v.cipherMu.Unlock()
		f, err := openMain(name, flags, v.blockSize, v.pageSize, v.segEntries, v.codec, kc)
		if err != nil {
			v.cipherMu.Lock()
			v.mainOpenErr = err
			v.cipherMu.Unlock()
			// A connection the pool opens later reports only the result code, so give
			// it the one the error stands for.
			switch {
			case errors.Is(err, ErrTampered):
				err = &vfs.VFSError{Code: sqlite.SQLITE_IOERR_AUTH, Err: err}
			case errors.Is(err, ErrBusy):
				err = &vfs.VFSError{Code: sqlite.SQLITE_BUSY, Err: err}
			}
			return nil, 0, err
		}
		// Note how this database treats its temp files, which SQLite opens after the
		// main DB. When preserving (CompactLogical), capture the first encrypted
		// open's key material for the VACUUM INTO target.
		v.cipherMu.Lock()
		v.tempEncrypted = v.tempEncrypted || f.c.cipher != nil
		v.tempAuth = v.tempAuth || f.c.authenticated
		// Record the resolved read-only state (SQLite has already folded mode=ro,
		// immutable=1, and a path-encoded mode into OpenReadOnly) so openThroughVault
		// can skip the header-writing setup pragmas on a read-only open.
		// A recipient without a writer identity can't commit whatever the flags say.
		v.mainReadOnly = flags.Has(vfs.OpenReadOnly) || f.c.readOnlyRecipient
		if v.preserveNewFiles && v.preserve == nil && f.c.cipher != nil {
			v.preserve = &preservedKey{
				dek: f.c.dek, keyslot: f.c.keyslotBlob, enc: f.c.enc,
				auth: f.c.authenticated, writers: f.c.writers, writeAs: f.c.writeAs,
			}
		}
		// A container in recipients mode can only be loaded with an identity that
		// opens its keyslot. This VFS created it from Recipients, and its Identities
		// (if any) were never checked against them, so once its last connection
		// closed it might not open the file again. Keep it open until Close.
		if !v.preserveNewFiles && f.c.owner == v && f.c.created && f.c.keyslotOffset != 0 && !slices.Contains(v.held, f.c) {
			f.c.retain()
			v.held = append(v.held, f.c)
		}
		v.cipherMu.Unlock()
		return f, flags, nil
	}
	// Cleaning up after a transaction across ATTACHed databases, SQLite opens each
	// one's rollback journal with the super-journal flag: it is that journal.
	kind := flags
	if flags.Has(openSuperJournal) && strings.HasSuffix(name, "-journal") {
		kind = kind&^openSuperJournal | vfs.OpenMainJournal
	}
	cipher, err := v.sidecarCipher(name, kind)
	if err != nil {
		return nil, 0, err
	}
	f, err := openPass(name, kind, cipher)
	if err != nil {
		return nil, 0, err
	}
	if err := v.authenticateSidecar(f, name, kind); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, flags, nil
}

// passDomain maps an auxiliary file's open flags to its cipher domain byte. The
// aux files share the container's cipher and data key, so each file kind needs a
// distinct domain — otherwise two concurrent temp files (e.g. a temp DB and a
// sub-journal) would encrypt the same offset to identical ciphertext, the
// cross-unit replay the (tweak, domain) split exists to prevent. The values are
// vault's own (disjoint from the persistent domainPageData/domainDirectory),
// not crypto.FileKind*, which would collide with those.
func passDomain(flags vfs.OpenFlags) byte {
	switch {
	case flags.Has(vfs.OpenMainJournal):
		return domainJournal
	case flags.Has(vfs.OpenWAL):
		return domainWAL
	case flags.Has(vfs.OpenTempDB):
		return domainTempDB
	case flags.Has(vfs.OpenTempJournal):
		return domainTempJournal
	case flags.Has(vfs.OpenSubJournal):
		return domainSubJournal
	default:
		return domainTempAux
	}
}

// Delete removes a file (a journal, typically). A missing file is not an error.
func (v *VFS) Delete(name string, _ bool) error {
	if testHookDeleted != nil {
		defer testHookDeleted(name)
	}
	if c, kind := authSidecar(name); c != nil {
		return c.deleteSidecar(name, kind)
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// testHookDeleted, when set, runs after each [VFS.Delete], with the name.
var testHookDeleted func(name string)

// Access reports whether name exists / is accessible.
//
// A sidecar of an authenticated container that this session has not opened is
// there only if it is needed: a -wal when the container seals some of it, a
// rollback journal never (see sideState).
func (v *VFS) Access(name string, _ vfs.AccessOp) (bool, error) {
	if c, kind := authSidecar(name); c != nil && c.existingSidecar(name) == nil {
		return kind == sideWAL && c.sealReach() > 0, nil
	}
	switch _, err := os.Stat(name); {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// FullPathname canonicalizes to an absolute path so a database and its journal
// siblings share a cache key.
func (v *VFS) FullPathname(name string) (string, error) { return filepath.Abs(name) }

// containers is the process-global registry of open compressed databases, keyed
// by canonical path. Every connection that opens the same path shares one
// container, so they observe the same committed state with no disk re-read.
var containers = struct {
	mu sync.Mutex
	m  map[string]*container
	// locked holds the canonical paths reserved by an offline operation, each with
	// the VFS allowed to open it meanwhile (nil for none).
	locked map[string]*VFS
}{m: map[string]*container{}, locked: map[string]*VFS{}}

// reservePath marks a canonical path as exclusively held by an offline operation
// so a concurrent Open cannot register a live container over it mid-rewrite. It
// returns false if the path is already open or already reserved. Pair with
// releasePath. This closes the check-then-open race in Compact/Rewrap/Rekey: the
// check and the take are atomic under containers.mu.
func reservePath(abs string) bool { return reservePathFor(abs, nil) }

// reservePathFor is reservePath for an operation that opens the database itself,
// through owner: owner's opens go through, every other one fails with [ErrBusy].
func reservePathFor(abs string, owner *VFS) bool {
	containers.mu.Lock()
	defer containers.mu.Unlock()
	if containers.m[abs] != nil {
		return false
	}
	if _, ok := containers.locked[abs]; ok {
		return false
	}
	containers.locked[abs] = owner
	return true
}

// busyErr is the error of an operation refused because path is open or reserved
// in this process.
func busyErr(path, why string) error {
	return fmt.Errorf("%w: %q %s", ErrBusy, path, why)
}

func releasePath(abs string) {
	containers.mu.Lock()
	delete(containers.locked, abs)
	containers.mu.Unlock()
}

// requireOnDiskPath validates the precondition shared by Open, OpenSnapshot, and
// Compact: a non-empty on-disk path, and no caller-supplied VFS (vault sets its
// own). It covers the URI parameters for both too: sqlite.Config.Validate would
// refuse them, but by pointing at Config.VFS and Config.Mode, which can't take
// them here either.
func requireOnDiskPath(cfg sqlite.Config) error {
	if cfg.VFS != "" {
		return errors.New("vault: Config.VFS must be empty (vault sets its own VFS)")
	}
	if _, ok := cfg.URIParams["vfs"]; ok {
		return errors.New("vault: Config.URIParams must not set vfs (vault sets its own VFS)")
	}
	if cfg.Path == sqlite.InMemory || cfg.Mode == sqlite.ModeMemory || slices.Contains(cfg.URIParams["mode"], string(sqlite.ModeMemory)) {
		return errors.New("vault: an on-disk path is required (refusing :memory: / mode=memory)")
	}
	if cfg.Path == "" {
		return errors.New("vault: Config.Path is required")
	}
	return nil
}

// openMain opens or creates the compressed main-database container at path and
// returns a connection handle that shares the (possibly already-open) container
// with other connections on the same path.
//
//   - empty file (size 0): a fresh container is initialized and an empty
//     committed superblock is persisted immediately, so the file always carries
//     a valid superblock — a crash before the first real commit reopens as an
//     empty database, and a foreign file is never mistaken for ours.
//   - existing container: the authoritative superblock is selected, the
//     directory loaded, and the allocator rebuilt by scanning it.
//   - existing non-container (e.g. a raw .db someone pointed us at): rejected,
//     so the file is never clobbered.
func openMain(path string, flags vfs.OpenFlags, blockSize, pageSize, segEntries uint64, codec Compression, kc keyConfig) (*mainFile, error) {
	if err := kc.interrupted(); err != nil {
		return nil, fmt.Errorf("vault: open %q: %w", path, err)
	}
	containers.mu.Lock()
	defer containers.mu.Unlock()

	if owner, busy := containers.locked[path]; busy && (owner == nil || owner != kc.owner) {
		// An offline operation (Compact/Rewrap/Rekey) is rewriting this file; opening
		// a live container over it now would race two writers onto the same bytes,
		// and joining the one CompactLogical reads would lose the writes to its
		// rename.
		return nil, busyErr(path, "is being rewritten (offline maintenance in progress)")
	}
	readOnly := flags.Has(vfs.OpenReadOnly)
	if ct := containers.m[path]; ct != nil {
		// A second opener shares the live container, so it must hold the same key
		// — otherwise a wrong/absent key would silently inherit the first opener's
		// cipher (or a key would attach to a plaintext database).
		if err := ct.matchesKeyConfig(kc); err != nil {
			return nil, err
		}
		if ct.readOnly && !readOnly {
			// The container was opened read-only, and refuses every write.
			return nil, busyErr(path, "is open read-only in this process")
		}
		// A replay anchor of this opener's is held to the same floor as the first's,
		// and kept up to date by every durable commit while this handle is open,
		// whoever makes it.
		held, err := ct.joinAnchor(kc.anchor)
		if err != nil {
			return nil, err
		}
		ct.refs++
		return &mainFile{c: ct, anchor: held}, nil
	}

	oflag := os.O_RDWR
	if readOnly {
		oflag = os.O_RDONLY
	}
	if flags.Has(vfs.OpenCreate) {
		oflag |= os.O_CREATE
	}
	// The advisory lock keeps the database to this process (shared among readers
	// when it is opened read-only); it goes when the backing is closed.
	file, err := openLocked(path, oflag, readOnly)
	if err != nil {
		return nil, err // dispatcher maps a not-exist error to SQLITE_CANTOPEN
	}
	ct, err := newContainerOver(fileBacking{file}, readOnly, blockSize, pageSize, segEntries, codec, kc)
	if err != nil {
		return nil, fmt.Errorf("vault: open %q: %w", path, err)
	}
	ct.name = path
	ct.refs = 1
	ct.owner = kc.owner
	containers.m[path] = ct
	f := &mainFile{c: ct}
	if kc.anchor != nil {
		ct.mu.Lock()
		f.anchor = ct.holdAnchor(kc.anchor)
		ct.mu.Unlock()
	}
	return f, nil
}

// retain adds a reference to a shared container, which a matching release drops.
func (c *container) retain() {
	containers.mu.Lock()
	c.refs++
	containers.mu.Unlock()
}

// release drops one handle's reference. When the last handle on a shared
// container closes, the backing is closed and the registry entry removed; an
// unshared container (tests / anonymous) just closes its backing.
func (c *container) release() error {
	if c.name == "" {
		// An unshared container (tests / anonymous / offline ops) is single-handle —
		// never in the registry, so no second goroutine can reach it; the refs dance
		// here needs no containers.mu (the shared branch below holds it).
		c.refs--
		if c.refs > 0 {
			return nil
		}
		return c.back.Close()
	}
	containers.mu.Lock()
	defer containers.mu.Unlock()
	c.refs--
	if c.refs > 0 {
		return nil
	}
	delete(containers.m, c.name)
	return c.back.Close()
}

// openMainOver builds a single-handle, unshared mainFile over an already-open
// backing — the seam tests use to drive the storage engine over an in-memory,
// fault-injecting store.
func openMainOver(back backing, readOnly bool, blockSize, pageSize, segEntries uint64, codec Compression) (*mainFile, error) {
	ct, err := newContainerOver(back, readOnly, blockSize, pageSize, segEntries, codec, keyConfig{})
	if err != nil {
		return nil, err
	}
	ct.refs = 1
	return &mainFile{c: ct}, nil
}

// newContainerOver loads or initializes a container over an already-open
// backing. It closes back on any error.
func newContainerOver(back backing, readOnly bool, cfgBlockSize, cfgPageSize, cfgSegEntries uint64, codec Compression, kc keyConfig) (*container, error) {
	size, err := back.Size()
	if err != nil {
		_ = back.Close()
		return nil, err
	}

	c := &container{back: back, blockSize: cfgBlockSize, pageSize: cfgPageSize, segEntries: cfgSegEntries, codec: codec, readOnly: readOnly}

	// kc.ctx (an [Open] in progress) is checked between the steps that read an
	// existing container; each step runs to completion once begun. An empty file's
	// initialization is never interrupted, so a canceled open does not leave
	// behind a file it created but did not initialize.
	interrupted := func() error {
		if size == 0 {
			return nil
		}
		if err := kc.interrupted(); err != nil {
			_ = back.Close()
			return err
		}
		return nil
	}
	if err := interrupted(); err != nil {
		return nil, err
	}

	// The external replay floor (if any). Loaded once: it gates an empty file
	// (truncation/rollback to before any commit) here, and the committed generation
	// of a real container after its signed root is verified below.
	var anchorFloor uint64
	if kc.anchor != nil {
		f, err := kc.anchor.LoadGeneration()
		if err != nil {
			_ = back.Close()
			return nil, fmt.Errorf("vault: replay anchor load: %w", err)
		}
		anchorFloor = f
	}

	if err := interrupted(); err != nil {
		return nil, err
	}

	if size == 0 {
		if anchorFloor > 0 {
			// The anchor records a committed generation, but the file is empty — it
			// was rolled back (or truncated) to before that state.
			_ = back.Close()
			return nil, ErrRolledBack
		}
		c.alloc = newAllocator(nil, superblockBlocks)
		if readOnly {
			if kc.encrypting() {
				// A key was supplied for an empty, read-only file: there is nothing to
				// decrypt and we cannot initialize it. Fail loudly rather than hand back
				// a silent plaintext container that ignored the key.
				_ = back.Close()
				return nil, errors.New("vault: cannot open an empty database read-only with a key or identity")
			}
			return c, nil // empty read-only database: behaves as empty, never written
		}
		if err := c.initCipherForCreate(kc); err != nil { // resolve/generate the data key, write any keyslot
			_ = back.Close()
			return nil, fmt.Errorf("vault: init encryption: %w", err)
		}
		if err := c.commit(); err != nil { // persist an empty committed container
			_ = back.Close()
			return nil, fmt.Errorf("initialize container: %w", err)
		}
		c.created = true
		return c, nil
	}

	// Superblock A is always at offset 0; read it first to learn the on-disk
	// block size, then read superblock B at that block size. The two copies are
	// fixed-location once the block size is known, so ping-pong recovery does
	// not depend on A being intact: when it isn't, B is looked for at every block
	// size a container can have (see findSuperblockB).
	sbA, err := readSuperblockAt(back, 0)
	if err != nil {
		_ = back.Close()
		return nil, err
	}
	var sbB []byte
	if a, e := parseSuperblock(sbA); e == nil {
		sbB, err = readSuperblockAt(back, int64(a.blockSize))
	} else {
		sbB, err = findSuperblockB(back, cfgBlockSize, size)
	}
	if err != nil {
		_ = back.Close()
		return nil, err
	}

	sb, slot, err := pickSuperblockSlot(sbA, sbB)
	if err != nil {
		_ = back.Close()
		if err == errBadVersion { // it is a container, only not one this code reads
			return nil, err
		}
		return nil, fmt.Errorf("not a compressed container: %w", err)
	}
	// Bound the superblock fields before using them: the container may be
	// untrusted, and the CRC alone does not stop an adversary choosing hostile
	// values (a crafted file would otherwise panic or exhaust memory here).
	if err := sb.validate(size); err != nil {
		_ = back.Close()
		if sb.enc != encNone {
			// No commit writes fields that do not fit the file, so it was changed or
			// cut short. The key is not needed to tell, nor yet available.
			return nil, fmt.Errorf("%w: %w", ErrTampered, err)
		}
		return nil, err
	}
	c.blockSize = uint64(sb.blockSize)
	c.pageSize = uint64(sb.pageSize)
	c.pageCount = sb.pageCount
	c.segEntries = uint64(sb.segEntries)
	c.committedGen = sb.generation
	c.committedDirOffset = sb.dirOffset
	c.committedDirBlocks = sb.dirBlocks
	c.nextSlot = int64(1 - slot)

	// Resolve the cipher (a raw key, or unwrap a keyslot) now that the block size
	// is known; reserve the keyslot block in the allocator below.
	if err := interrupted(); err != nil {
		return nil, err
	}
	keyslotBlocks, err := c.resolveCipherForOpen(kc, sb, size)
	if err != nil {
		_ = back.Close()
		return nil, err
	}
	if c.cipher != nil {
		if err := c.verifyRoot(sb); err != nil {
			_ = back.Close()
			return nil, err
		}
	}
	// Without a writer identity a writer-signed container is read-only.
	c.readOnlyRecipient = c.writerSigned && c.writeAs == nil
	// The flag can be believed now, so a clear one means the container was created
	// without authentication: the opener asked to be told.
	if kc.authenticate && !c.authenticated {
		_ = back.Close()
		return nil, ErrNotAuthenticated
	}

	// Anti-replay: the committed generation is now authenticated (verified above),
	// so an external floor can reject a complete-but-stale earlier image.
	if c.committedGen < anchorFloor {
		_ = back.Close()
		return nil, ErrRolledBack
	}

	if sb.dirBlocks > 0 {
		nSegs := segmentCount(sb.pageCount, uint64(sb.segEntries))
		idxLen := int(nSegs) * segDescSize

		// Read, verify, and decrypt the segment index (in authenticated mode the
		// superblock's dirHash covers it). The root has verified by now, so the key
		// is right and a canary that does not match is damage.
		if err := interrupted(); err != nil {
			return nil, err
		}
		idxBuf := make([]byte, uint64(sb.dirBlocks)*c.blockSize)
		if _, err := back.ReadAt(idxBuf, int64(sb.dirOffset)); err != nil {
			_ = back.Close()
			return nil, fmt.Errorf("read segment index: %w", err)
		}
		var idxContent []byte
		if c.cipher != nil {
			if c.authenticated && sha256.Sum256(idxBuf) != sb.dirHash {
				_ = back.Close()
				return nil, c.damaged(errors.New("segment index hash mismatch"))
			}
			if !c.readVerifyDecrypt(idxBuf, sb.dirChecksum, 0, domainSegIndex) {
				_ = back.Close()
				return nil, c.damaged(errors.New("segment index checksum mismatch (corruption)"))
			}
			if !bytes.Equal(idxBuf[:dirCanaryLen], dirCanary[:]) {
				_ = back.Close()
				return nil, c.damaged(errors.New("segment index canary mismatch (corruption)"))
			}
			if dirCanaryLen+idxLen > len(idxBuf) {
				_ = back.Close()
				return nil, c.damaged(errors.New("vault: segment index too small for its segment count (corruption)"))
			}
			idxContent = idxBuf[dirCanaryLen : dirCanaryLen+idxLen]
		} else {
			if idxLen > len(idxBuf) {
				_ = back.Close()
				return nil, errors.New("vault: segment index too small for its segment count (corruption)")
			}
			idxContent = idxBuf[:idxLen]
			if crc32.Checksum(idxContent, crc32C) != sb.dirChecksum {
				_ = back.Close()
				return nil, errors.New("segment index checksum mismatch (corruption)")
			}
		}
		segIndex, err := parseSegmentIndex(idxContent, int(nSegs))
		if err != nil {
			_ = back.Close()
			return nil, c.damaged(fmt.Errorf("parse segment index: %w", err))
		}

		// Read each (non-sparse) segment, verify it against its index descriptor,
		// decrypt, and assemble the directory.
		dir := make([]dirEntry, sb.pageCount)
		for s := range nSegs {
			d := segIndex[s]
			if d.physOffset == 0 {
				continue // an all-sparse segment: its entries stay zero
			}
			if err := interrupted(); err != nil {
				return nil, err
			}
			span := uint64(d.blocks) * c.blockSize
			if d.physOffset%c.blockSize != 0 || d.blocks == 0 || d.physOffset+span < d.physOffset || d.physOffset+span > uint64(size) {
				_ = back.Close()
				return nil, c.damaged(fmt.Errorf("vault: directory segment %d extent out of bounds", s))
			}
			lo, hi := segmentBounds(s, uint64(sb.segEntries), sb.pageCount)
			n := int(hi - lo)
			need := n * dirEntryBytes(sb.authenticated)
			segBuf := make([]byte, span)
			if _, err := back.ReadAt(segBuf, int64(d.physOffset)); err != nil {
				_ = back.Close()
				return nil, fmt.Errorf("read directory segment %d: %w", s, err)
			}
			if need > len(segBuf) {
				_ = back.Close()
				return nil, c.damaged(fmt.Errorf("vault: directory segment %d too small (corruption)", s))
			}
			if c.cipher != nil {
				if c.authenticated {
					var h [slotHashLen]byte
					full := sha256.Sum256(segBuf)
					copy(h[:], full[:slotHashLen])
					if h != d.hash {
						_ = back.Close()
						return nil, c.damaged(fmt.Errorf("vault: directory segment %d hash mismatch", s))
					}
				}
				if !c.readVerifyDecrypt(segBuf, d.checksum, s, domainDirectory) {
					_ = back.Close()
					return nil, c.damaged(fmt.Errorf("vault: directory segment %d checksum mismatch (corruption)", s))
				}
			} else if crc32.Checksum(segBuf[:need], crc32C) != d.checksum {
				_ = back.Close()
				return nil, fmt.Errorf("vault: directory segment %d checksum mismatch (corruption)", s)
			}
			segDir, err := parseDirectory(segBuf[:need], n, sb.authenticated)
			if err != nil {
				_ = back.Close()
				return nil, c.damaged(fmt.Errorf("parse directory segment %d: %w", s, err))
			}
			copy(dir[lo:hi], segDir)
		}
		if err := validateDirectory(dir, segIndex, sb, size, keyslotBlocks); err != nil {
			_ = back.Close()
			return nil, c.damaged(err)
		}
		c.dir = dir
		c.segIndex = segIndex
	}
	c.alloc = rebuildAllocator(c.dir, c.segIndex, sb, size, keyslotBlocks)
	return c, nil
}

// readSuperblockAt reads the superblock at byte offset off, tolerating the end of
// the file (the alternate copy may not have been written yet) by leaving the unread
// bytes zero — which parses as an invalid superblock. Any other error is returned:
// a copy that cannot be read may be the newest, and passing over it would quietly
// open the commit before.
func readSuperblockAt(back backing, off int64) ([]byte, error) {
	buf := make([]byte, superblockSize)
	if _, err := back.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("vault: read superblock: %w", err)
	}
	return buf, nil
}

// findSuperblockB reads superblock B of a container whose superblock A can't
// say where B is: B sits at the container's block size, which the opener need not
// know (the offline operations pass the default). It tries cfgBlockSize first,
// then every other block size, and takes the first copy that parses, names that
// block size, and fits the file. With none, it returns the bytes at cfgBlockSize,
// for the caller to reject.
func findSuperblockB(back backing, cfgBlockSize uint64, fileSize int64) ([]byte, error) {
	fits := func(b []byte, bs uint64) bool {
		s, err := parseSuperblock(b)
		return err == nil && uint64(s.blockSize) == bs && s.validate(fileSize) == nil
	}
	first, err := readSuperblockAt(back, int64(cfgBlockSize))
	if err != nil || fits(first, cfgBlockSize) {
		return first, err
	}
	for bs := uint64(512); bs <= 65536; bs *= 2 { // see isPow2InRange
		if bs == cfgBlockSize || int64(bs) >= fileSize {
			continue
		}
		b, err := readSuperblockAt(back, int64(bs))
		if err != nil {
			return nil, err
		}
		if fits(b, bs) {
			return b, nil
		}
	}
	return first, nil
}

// fileBacking adapts *os.File to the backing interface.
type fileBacking struct{ *os.File }

// Sync uses a write barrier (F_BARRIERFSYNC on darwin) rather than the full
// device-cache flush os.File.Sync issues (F_FULLFSYNC). The container's copy-on-write
// commit needs write ORDERING, not a platter flush, for crash consistency; the barrier
// is ~30x cheaper on macOS. See syncBacking (sync_darwin.go) for the durability rationale.
func (f fileBacking) Sync() error { return syncBacking(f.File) }

func (f fileBacking) Size() (int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (f fileBacking) Truncate(size int64) error { return f.File.Truncate(size) }

// auxCryptUnit is the cipher alignment unit for the transient aux files
// (journal / WAL / temp). It is deliberately SMALL and decoupled from the DB page
// size: SQLite writes the WAL as stride-(24+pageSize) frames whose 24-byte frame
// headers never land on a page boundary, so aligning the cipher to the page size
// turned every header write into a full-page read-modify-write (measured ~8× cipher
// and ~5× write amplification on a large sequential write). A 512-byte unit bounds
// each RMW to one sector and leaves the bulk of a frame's page data on whole-unit
// boundaries, so the aux path runs at close to the plaintext rate. 512 is also
// Adiantum's design sector size, so the wide-block guarantee is unweakened. The
// unit is a code constant, never stored: aux files are recreated each session (and
// crash-recovered by the same build), so there is no on-disk compatibility concern.
//
// Mirrors vfs/crypto's auxCryptUnit (same small-unit + sparse-hole-skip scheme on an
// independent VFS); keep the unit and the cryptPages/allZero skip semantics in sync.
const auxCryptUnit int64 = 512

// passFile is a thin *os.File wrapper for journals and temp files: no
// compression. It embeds NoLock (single-connection). When the database is
// encrypted it also encrypts these auxiliaries at rest, aligned to auxCryptUnit by
// absolute offset with read-modify-write for sub-unit writes, so a transaction's
// page images never hit disk in the clear.
type passFile struct {
	vfs.NoLock
	f      *os.File
	temp   bool
	cipher crypto.PageCipher // nil = plain passthrough
	domain byte
	side   *sideState // the file's authentication, in an authenticated container (see sideState)
	exact  bool       // an encrypted rollback journal: its exact length is kept (see exactOnDisk)
}

func openPass(name string, flags vfs.OpenFlags, cipher crypto.PageCipher) (*passFile, error) {
	if name == "" { // anonymous temp file: never shared, never reopened
		f, err := os.CreateTemp("", "gosqlitez-")
		if err != nil {
			return nil, err
		}
		return &passFile{f: f, temp: true, cipher: cipher, domain: passDomain(flags)}, nil
	}
	oflag := os.O_RDWR
	if flags.Has(vfs.OpenReadOnly) {
		oflag = os.O_RDONLY
	}
	if flags.Has(vfs.OpenCreate) {
		oflag |= os.O_CREATE
	}
	if flags.Has(vfs.OpenExclusive) {
		oflag |= os.O_EXCL
	}
	f, err := os.OpenFile(name, oflag, 0o600)
	if err != nil {
		return nil, err
	}
	return &passFile{f: f, cipher: cipher, domain: passDomain(flags), exact: cipher != nil && flags.Has(vfs.OpenMainJournal)}, nil
}

// cryptPages encrypts or decrypts each whole auxCryptUnit-sized unit in span (a
// unit-aligned run starting at baseOffset), tweaked by the unit number and the
// file's domain.
//
// On decrypt it skips a unit whose on-disk bytes are all zero: that is a sparse
// hole (a region the file never wrote, e.g. a gap an extending write left behind),
// which must read back as zeros — decrypting it would yield garbage. Real
// ciphertext is pseudo-random, so an all-zero unit is never genuine encrypted data
// (a coincidental all-zero ciphertext has ~2^-4096 probability). This restores the
// "unwritten regions read as zeros" property that page-granularity materialization
// gave before the unit shrank, with no extra I/O.
//
// A file with no cipher (a super-journal) is left as it is: the authenticated
// paths, which tag any sidecar of an authenticated database, call it for one too.
func (p *passFile) cryptPages(span []byte, baseOffset int64, encrypt bool) {
	if p.cipher == nil {
		return
	}
	u := auxCryptUnit
	for i := int64(0); i+u <= int64(len(span)); i += u {
		unit := span[i : i+u]
		if !encrypt && allZero(unit) {
			continue // sparse hole: leave it zero rather than decrypt to garbage
		}
		unitNum := uint64((baseOffset + i) / u)
		if encrypt {
			p.cipher.Encrypt(unit, unitNum, p.domain)
		} else {
			p.cipher.Decrypt(unit, unitNum, p.domain)
		}
	}
}

// allZero reports whether b is entirely zero bytes, early-exiting on the first
// non-zero (so a real ciphertext unit costs ~one byte to reject).
func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

func (p *passFile) ReadAt(b []byte, off int64) (int, error) {
	if p.side != nil {
		return p.readAuth(b, off)
	}
	if p.cipher == nil {
		return p.f.ReadAt(b, off)
	}
	if p.exact {
		return p.readExact(b, off)
	}
	u := auxCryptUnit
	unitStart := (off / u) * u
	unitEnd := (off + int64(len(b)) + u - 1) / u * u
	bp := getExtent(uint64(unitEnd - unitStart)) // pooled; only [0,rn) is read back below
	defer putExtent(bp)
	span := *bp
	rn, rerr := p.f.ReadAt(span, unitStart)
	if rerr != nil && rerr != io.EOF {
		return 0, rerr
	}
	rn = rn / int(u) * int(u) // a unit cut short is past the end (see [passFile.Size])
	p.cryptPages(span[:rn], unitStart, false)
	lo := off - unitStart
	avail := int64(rn) - lo
	if avail <= 0 {
		return 0, io.EOF
	}
	n := min(int64(len(b)), avail)
	copy(b[:n], span[lo:lo+n])
	if n < int64(len(b)) {
		return int(n), io.EOF // short read; the dispatcher zero-fills the tail
	}
	return int(n), nil
}

func (p *passFile) WriteAt(b []byte, off int64) (int, error) {
	if p.side != nil {
		return p.writeAuth(b, off)
	}
	if p.cipher == nil {
		return p.f.WriteAt(b, off)
	}
	if p.exact {
		return p.writeExact(b, off)
	}
	u := auxCryptUnit
	unitStart := (off / u) * u
	unitEnd := (off + int64(len(b)) + u - 1) / u * u
	bp := getExtent(uint64(unitEnd - unitStart))
	defer putExtent(bp)
	span := *bp
	if off == unitStart && int64(len(b)) == int64(len(span)) {
		copy(span, b) // unit-aligned span: overwrite entirely (no read, no pre-clear)
	} else {
		// Read-modify-write: fetch the enclosing units, decrypt, splice in b. The
		// pooled buffer is not pre-zeroed, so clear it first to reproduce make()'s
		// zero padding for any hole/tail the read and b do not cover.
		clear(span)
		rn, rerr := p.f.ReadAt(span, unitStart)
		if rerr != nil && rerr != io.EOF {
			return 0, rerr
		}
		whole := rn / int(u) * int(u)
		clear(span[whole:rn]) // a unit cut short is past the end: rewritten from zeros
		p.cryptPages(span[:whole], unitStart, false)
		copy(span[off-unitStart:], b)
	}
	p.cryptPages(span, unitStart, true)
	if _, err := p.f.WriteAt(span, unitStart); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Truncate resizes the file. An encrypted one is cut at the next whole cipher
// unit at or above n, never inside one, which could no longer be decrypted. The
// few bytes kept past n are ones SQLite already ignores: frames of an earlier
// WAL generation. An encrypted rollback journal keeps n exactly (see
// [exactOnDisk]).
func (p *passFile) Truncate(n int64) error {
	if p.side != nil {
		return p.truncateAuth(n)
	}
	if p.exact {
		return p.truncateExact(n)
	}
	if p.cipher != nil {
		n = (n + auxCryptUnit - 1) / auxCryptUnit * auxCryptUnit
	}
	return p.f.Truncate(n)
}

// Sync uses a write barrier, not F_FULLFSYNC (see syncBacking). The sync of an
// authenticated -wal seals it into the container (see sideState).
func (p *passFile) Sync(vfs.SyncFlags) error {
	if p.side != nil {
		return p.syncAuth()
	}
	return syncBacking(p.f)
}

func (p *passFile) SectorSize() int { return defaultBlockSize }

// DeviceCharacteristics claims nothing, powersafe overwrite included: a write
// rewrites whole cipher units, so it can tear bytes around it that were already
// synced (see [mainFile.DeviceCharacteristics]).
func (p *passFile) DeviceCharacteristics() vfs.DeviceFlags { return 0 }

// Size is the file's length; for an encrypted one other than a rollback journal,
// its whole cipher units. The VFS writes only whole units, so a unit cut short
// is the tail of a write torn by a crash. It can't be decrypted, and is reported
// as past the end, where SQLite ignores an incomplete WAL frame. An encrypted
// rollback journal reports its exact length (see [exactOnDisk]).
func (p *passFile) Size() (int64, error) {
	if st := p.side; st != nil {
		st.mu.RLock()
		defer st.mu.RUnlock()
		return st.size, st.initErr
	}
	if p.exact {
		return p.sizeExact()
	}
	fi, err := p.f.Stat()
	if err != nil {
		return 0, err
	}
	if p.cipher != nil {
		return fi.Size() / auxCryptUnit * auxCryptUnit, nil
	}
	return fi.Size(), nil
}

func (p *passFile) Close() error {
	err := p.f.Close()
	if p.temp {
		_ = os.Remove(p.f.Name())
	}
	return err
}

// NewVFS registers a live compressing VFS configured by opts and returns it.
// The caller is responsible for using the returned name as sqlite.Config.VFS,
// for ensuring the database's page_size equals the resolved page size, and for
// calling Close to unregister. A database it creates from Recipients stays
// open until Close (see [VFS.Close]), so without Close its file stays busy for
// key management for the life of the process. Most callers want [Open], which
// wires all of that up.
func NewVFS(opts Options) (*VFS, error) {
	blockSize, pageSize, segEntries, err := opts.resolveLive()
	if err != nil {
		return nil, err
	}
	kc, err := keyConfigFromOptions(opts)
	if err != nil {
		return nil, err
	}
	v := &VFS{
		name:       cabi.UniqueName("vault"),
		blockSize:  blockSize,
		pageSize:   pageSize,
		segEntries: segEntries,
		codec:      opts.Level,
		keyCfg:     kc,
	}
	if err := vfs.Register(v.name, v); err != nil {
		return nil, err
	}
	return v, nil
}

// Open opens cfg.Path as a database that stays compressed on disk, queried
// in place and durable per transaction (the ZIPVFS use case), pure Go.
//
//	db, err := vault.Open(ctx, sqlite.Config{Path: "app.db.az"}, vault.Options{})
//	if err != nil { ... }
//	defer db.Close()
//
// It registers a live compressing VFS, routes cfg through it, and — via
// cfg.VFSCloser — unregisters it when the returned handle closes. Multiple
// pooled connections are supported: they share one in-memory container and
// coordinate through the VFS's in-process advisory locks (many readers, one
// writer). Open sets the page size to match the container, disables mmap,
// defaults a busy timeout, and selects a rollback journal unless
// cfg.Pragmas.JournalMode asks for another. cfg.VFS must be empty and the path
// must be on disk.
//
// The journal, auto_vacuum and busy timeout come from their cfg.Pragmas fields
// only; Open refuses them, and page_size and mmap_size, in cfg.Pragmas.Extra
// and cfg.URIParams. A pragma in Extra that writes the database header
// (application_id, user_version, …) is applied once, after auto_vacuum, not by
// every pooled connection; cfg.URIParams can't carry one. An open that can't
// write — read-only, or a recipient without Options.WriteAs — skips those, the
// journal and auto_vacuum. encoding, which SQLite stores only once the
// database is first written, by the connection that writes it, stays a setting
// of every connection. A
// cfg.VFSCloser the caller sets is kept: Open closes it on every error return,
// and the returned handle's Close closes it after unregistering the VFS.
//
// ctx bounds the open only: no deadline is added, and neither the returned
// handle nor the VFS keeps ctx, so connections the pool opens later never see
// it. A ctx that is already done makes Open return before it registers the VFS
// or creates the file, with an error matching ctx.Err(). After that, ctx is
// checked:
//   - before the first connection is made, and by the ping that confirms it
//     (see [gosqlite.org.Open]);
//   - while that connection opens the container — before the file is opened
//     and, for an existing container, before the replay anchor is loaded,
//     before the superblocks are read, before the key is resolved, before the
//     segment index is read, and before each directory segment is read;
//   - by the statements that set auto_vacuum, the header-writing pragmas and
//     the journal mode after the open, which ctx interrupts as it would any
//     statement.
//
// Not interruptible once begun: a single read of the container, the key
// resolution (a keyslot unwrap), the anchor's LoadGeneration, a new file's
// initialization (key generation, keyslot and first commit), and SQLite's own
// work inside the connection open after the container has loaded (reading the
// header, applying the connection PRAGMAs, rolling back a hot journal). An
// error caused by ctx matches ctx.Err() with [errors.Is]; every other failed
// main-database open still returns the container's own error (ErrWrongKey,
// ErrNoIdentity and the rest).
//
// Every transaction commits the container when it ends, whatever
// cfg.Pragmas.Synchronous says. Under SynchronousOff the commit skips its fsyncs,
// as SQLite skips its own: it survives the process crashing, but a power loss can
// leave a container that no longer opens.
//
// Open is distinct from the snapshot [OpenSnapshot]: OpenSnapshot trades
// per-transaction durability and an at-rest-only footprint for simplicity (a
// plaintext working copy, recompressed at Close); Open keeps the on-disk file
// compressed throughout and never materializes the whole database in the clear.
func Open(ctx context.Context, cfg sqlite.Config, opts Options) (*sqlite.DB, error) {
	if err := checkLiveConfig(cfg); err != nil {
		closeCallerCloser(cfg.VFSCloser)
		return nil, err
	}
	return openThroughVault(ctx, ctx, cfg, opts, nil)
}

// openThroughVault registers a vault VFS for opts, wires it into cfg with the
// standard pragmas (page size, no mmap, a default busy timeout and journal), and
// opens the database under ctx; the statements that follow the open — auto_vacuum,
// the header-writing pragmas, journal_mode — run under setupCtx ([Open] passes ctx
// for both). The caller has already run [checkLiveConfig] on cfg. cfg.VFSCloser, if
// set, is closed on every error return and otherwise after the VFS when the handle
// closes.
//
// Only [CompactLogical] passes compacting. It is called with the VFS before the
// open, and makes a NEW main-DB file created through the VFS — a VACUUM INTO target
// — seal to the first-opened database's key and membership.
func openThroughVault(ctx, setupCtx context.Context, cfg sqlite.Config, opts Options, compacting func(*VFS) error) (*sqlite.DB, error) {
	callerCloser := cfg.VFSCloser
	if err := ctx.Err(); err != nil {
		closeCallerCloser(callerCloser)
		return nil, fmt.Errorf("vault: open: %w", err)
	}
	v, err := NewVFS(opts)
	if err != nil {
		closeCallerCloser(callerCloser)
		return nil, err
	}
	if compacting != nil {
		v.preserveNewFiles = true
		if err := compacting(v); err != nil {
			_ = v.Close()
			closeCallerCloser(callerCloser)
			return nil, err
		}
	}
	// Let the first connection's container load see ctx, and drop it before
	// returning so connections opened later never do.
	v.cipherMu.Lock()
	v.openCtx = ctx
	v.cipherMu.Unlock()
	defer func() {
		v.cipherMu.Lock()
		v.openCtx = nil
		v.cipherMu.Unlock()
	}()

	cfg.VFS = v.name
	closer := chainClosers(v, callerCloser)
	cfg.VFSCloser = closer
	// The container serves whole logical pages of v.pageSize, so SQLite MUST use that
	// page_size — otherwise every SQLite write is a sub-page read-modify-write of a
	// container slot, and the page-number addressing the cipher and the freelist reader
	// rely on no longer lines up. page_size and auto_vacuum only take hold before the
	// header is first written, and journal_mode = WAL and the pragmas in
	// vaultHeaderPragmas write it. The driver runs the _pragma flags on every connection,
	// so keep only page_size and the per-connection pragmas in the DSN, and run the rest
	// as statements after the open, once, in the order that lets each one stick —
	// auto_vacuum (which writes the header at the pending page size), the header pragmas,
	// then the journal.
	journal := cfg.Pragmas.JournalMode
	if journal == "" {
		journal = sqlite.JournalDelete
	}
	setup := make([]string, 0, 2)
	if av := cfg.Pragmas.AutoVacuum; av != "" {
		setup = append(setup, "PRAGMA auto_vacuum = "+string(av))
	}
	extra, header := splitHeaderPragmas(cfg.Pragmas.Extra)
	setup = append(setup, header...)
	setup = append(setup, "PRAGMA journal_mode = "+string(journal))
	cfg.Pragmas.JournalMode = ""
	cfg.Pragmas.AutoVacuum = ""

	if cfg.Pragmas.BusyTimeout == 0 {
		cfg.Pragmas.BusyTimeout = 5 * time.Second
	}
	extra["page_size"] = strconv.FormatUint(v.pageSize, 10)
	extra["mmap_size"] = "0"
	cfg.Pragmas.Extra = extra

	db, err := sqlite.Open(ctx, cfg)
	if err != nil {
		// SQLite reports a failed main-DB open as a bare result code; return the
		// container's own error instead, so callers can match ErrNoIdentity,
		// ErrWrongKey, keyring.ErrMixedPostQuantum and the rest.
		v.cipherMu.Lock()
		if v.mainOpenErr != nil {
			err = v.mainOpenErr
		}
		v.cipherMu.Unlock()
		// sqlite.Open closes cfg.VFSCloser on its error paths; Close again
		// defensively (idempotent) in case it didn't.
		_ = closer.Close()
		return nil, err
	}
	// Skip the setup statements on an open that can't write: they all write the database
	// header, which a read-only connection cannot do (it fails with SQLITE_READONLY —
	// the symptom a previously-mounted encrypted image, left at-rest in WAL, would hit on
	// the next `ls`/`cat`/`stat`). A read-only reader neither can nor needs to change
	// them: SQLite reads whatever the file holds. PingContext in sqlite.Open already
	// opened the main DB, so mainReadOnly is set.
	v.cipherMu.Lock()
	readOnly := v.mainReadOnly
	v.cipherMu.Unlock()
	if !readOnly {
		if err := runSetup(setupCtx, db, setup); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

// runSetup runs stmts on one connection of db. A query_only the caller asked for
// is already in force there, from the DSN, and would refuse them; it is meant for
// the caller's statements, so it is lifted for these and then restored.
func runSetup(ctx context.Context, db *sqlite.DB, stmts []string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("vault: set up database: %w", err)
	}
	defer conn.Close()
	var queryOnly bool
	if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil {
		return fmt.Errorf("vault: PRAGMA query_only: %w", err)
	}
	if queryOnly {
		stmts = slices.Concat([]string{"PRAGMA query_only = 0"}, stmts, []string{"PRAGMA query_only = 1"})
	}
	for _, p := range stmts {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("vault: %s: %w", p, err)
		}
	}
	return nil
}

// checkLiveConfig reports everything [Open] and [CompactLogical] refuse in cfg,
// so both can call it before any side effect. [openThroughVault] takes pragmas
// out of cfg and runs them as SQL text, outside sqlite.Open's own check, so the
// whole set is validated here: a value such as "delete; DROP TABLE t" must fail,
// not run.
func checkLiveConfig(cfg sqlite.Config) error {
	if err := requireOnDiskPath(cfg); err != nil {
		return err
	}
	// vault's own rules first, so a pragma vault refuses, or one set twice that it
	// applies itself, gets vault's reason rather than a generic one.
	if err := checkExtra(cfg.Pragmas); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	return checkURIPragmas(cfg.URIParams)
}

// pragmaRefusals says, for each pragma vault can take neither from
// Config.Pragmas.Extra nor from Config.URIParams, why or what to use instead:
// the ones vault applies itself, and would overwrite or run ahead of.
var pragmaRefusals = map[string]string{
	"page_size":    "the container's page size comes from Options.PageSize",
	"mmap_size":    "vault does not support memory-mapped I/O",
	"journal_mode": "use Config.Pragmas.JournalMode",
	"auto_vacuum":  "use Config.Pragmas.AutoVacuum",
	"busy_timeout": "use Config.Pragmas.BusyTimeout",
}

// vaultHeaderPragmas are the pragmas, besides auto_vacuum and journal_mode, that
// write the database header, and so end the time in which page_size and
// auto_vacuum take hold. From Config.Pragmas.Extra, [openThroughVault] runs them
// once after auto_vacuum; Config.URIParams must not set them. What they set is
// stored in the file, so once per open is enough for every connection
// (incremental_vacuum is an action, and legacy_file_format does nothing in the
// SQLite this driver ships, but is accepted like the rest).
var vaultHeaderPragmas = []string{"application_id", "default_cache_size", "incremental_vacuum", "legacy_file_format", "schema_version", "user_version"}

// uriShorthands maps the DSN shorthands for a pragma in pragmaRefusals to it;
// no pragma in vaultHeaderPragmas has one.
var uriShorthands = map[string]string{
	sqlite.FlagJournalMode: "journal_mode",
	sqlite.FlagJournal:     "journal_mode",
	sqlite.FlagAutoVacuum:  "auto_vacuum",
	sqlite.FlagVacuum:      "auto_vacuum",
	sqlite.FlagBusyTimeout: "busy_timeout",
	sqlite.FlagTimeout:     "busy_timeout",
}

// checkExtra refuses the p.Extra entries vault can't honor: those in
// pragmaRefusals, one header pragma under two spellings, and default_cache_size
// next to a cache_size. The former runs once and the latter on every
// connection, and both set the cache size, so the connection that ran the setup
// would differ from the rest of the pool.
func checkExtra(p sqlite.Pragmas) error {
	seen := map[string]bool{"cache_size": p.CacheSize != 0}
	for _, k := range slices.Sorted(maps.Keys(p.Extra)) {
		name := pragmaSetting(k)
		if why, ok := pragmaRefusals[name]; ok {
			return fmt.Errorf("vault: Config.Pragmas.Extra must not set %s: %s", name, why)
		}
		if seen[name] && slices.Contains(vaultHeaderPragmas, name) {
			return fmt.Errorf("vault: Config.Pragmas.Extra sets %s more than once", name)
		}
		seen[name] = true
	}
	if seen["cache_size"] && seen["default_cache_size"] {
		return errors.New("vault: Config.Pragmas sets both cache_size and default_cache_size; set one")
	}
	return nil
}

// checkURIPragmas refuses the pragmas in params that vault has to apply itself:
// params only reach the DSN, where they would run before auto_vacuum, or
// override vault's own.
func checkURIPragmas(params url.Values) error {
	for _, k := range slices.Sorted(maps.Keys(params)) {
		if name, ok := uriShorthands[k]; ok {
			return fmt.Errorf("vault: Config.URIParams must not set %s: %s", name, pragmaRefusals[name])
		}
		if k != sqlite.FlagPragma {
			continue
		}
		for _, v := range params[k] {
			i := strings.IndexAny(v, "(=;")
			if i < 0 {
				i = len(v)
			}
			name := pragmaSetting(v[:i])
			// A bare name only reads the pragma, but incremental_vacuum acts.
			if bare := i == len(v) || v[i] == ';'; bare && name != "incremental_vacuum" {
				continue
			}
			if why, ok := pragmaRefusals[name]; ok {
				return fmt.Errorf("vault: Config.URIParams must not set %s: %s", name, why)
			}
			if slices.Contains(vaultHeaderPragmas, name) {
				return fmt.Errorf("vault: Config.URIParams must not set %s, which writes the database header: use Config.Pragmas.Extra", name)
			}
		}
	}
	return nil
}

// splitHeaderPragmas divides extra into the pragmas every connection runs and
// the statements, in key order, for those in vaultHeaderPragmas. The map it
// returns is the caller's to modify.
func splitHeaderPragmas(extra map[string]string) (perConn map[string]string, setup []string) {
	perConn = map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		if slices.Contains(vaultHeaderPragmas, pragmaSetting(k)) {
			setup = append(setup, "PRAGMA "+strings.TrimSpace(k)+" = "+extra[k])
		} else {
			perConn[k] = extra[k]
		}
	}
	return perConn, setup
}

// pragmaSetting is the setting a pragma name addresses, as pragmaRefusals and
// vaultHeaderPragmas spell it: lower-cased, without the default main schema.
// Another schema's prefix stays, as that is a different setting, except on the
// pragmas that reach the main database whatever schema they name: busy_timeout
// at once, page_size and auto_vacuum at its next VACUUM.
func pragmaSetting(name string) string {
	name = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "main.")
	if _, base, ok := strings.Cut(name, "."); ok {
		switch base {
		case "auto_vacuum", "busy_timeout", "page_size":
			return base
		}
	}
	return name
}
