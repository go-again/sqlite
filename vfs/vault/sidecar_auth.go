package vault

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
)

// Sidecar authentication. In an authenticated container the rollback journal,
// the -wal, the super-journal and the temp files are authenticated as the
// container is: every byte SQLite reads from one was written by this session, or
// was sealed by a commit the open verified.
//
//   - In the session, each such file has a [sideState]: a tag per cipher unit,
//     the hash of its ciphertext, kept in memory. A read checks the units it reads
//     against their tags; a write records them.
//   - Across sessions, only the -wal is needed, and the superblock seals it: its
//     length and a digest of its content ([walSeal]), under the root's HMAC and
//     the writer signature. Each sync of the -wal commits a new seal, and a
//     change to sealed bytes (a WAL restart, a truncation, a delete) commits one
//     that stops short of them first. The first open of the -wal in a session
//     checks it against the seal, and never shows SQLite the bytes past it.
//   - A rollback journal or super-journal is never needed across sessions: the
//     container commits each transaction whole, so playing a journal back could
//     only restore what the container holds. One left by an earlier session
//     reads as empty.

// sealChunkUnits is the number of unit tags hashed into one chunk of a seal's
// digest.
const sealChunkUnits = 1024

// walSealLabel domain-separates a seal's digest.
var walSealLabel = []byte("vault-wal-v1")

// walSeal is the -wal a commit vouches for: the first length bytes, as SQLite
// sees them, with this digest (see [sealDigest]). A zero seal needs no -wal
// content.
type walSeal struct {
	length uint64
	digest [walDigestLen]byte
}

// unitTag is the tag of one cipher unit: a hash of its ciphertext on disk. A zero
// tag is a hole, a unit of zeros never written.
type unitTag [16]byte

func tagOf(ciphertext []byte) unitTag {
	if allZero(ciphertext) {
		return unitTag{}
	}
	h := sha256.Sum256(ciphertext)
	return unitTag(h[:16])
}

// sealDigest is the digest of a -wal of length bytes whose whole units have
// these tags (at least length/unit of them), and whose last, partial unit begins
// with partial (length%unit bytes of plaintext): SHA-256 of the label, the
// length, the SHA-256 of each run of sealChunkUnits tags, and the SHA-256 of
// partial when there is one. The partial unit is hashed as plaintext, and only up
// to length, as the next frame rewrites the rest of it, which changes its
// ciphertext but not that prefix.
func sealDigest(length uint64, tags []unitTag, partial []byte) [walDigestLen]byte {
	k := int(length / uint64(auxCryptUnit))
	h := sha256.New()
	h.Write(walSealLabel)
	var lb [8]byte
	binary.LittleEndian.PutUint64(lb[:], length)
	h.Write(lb[:])
	chunk := sha256.New()
	for j := 0; j < k; j += sealChunkUnits {
		chunk.Reset()
		for _, t := range tags[j:min(j+sealChunkUnits, k)] {
			chunk.Write(t[:])
		}
		h.Write(chunk.Sum(nil))
	}
	if len(partial) > 0 {
		p := sha256.Sum256(partial)
		h.Write(p[:])
	}
	var d [walDigestLen]byte
	h.Sum(d[:0])
	return d
}

// sideKind is the kind of an authenticated sidecar.
type sideKind uint8

const (
	sideWAL     sideKind = iota // the -wal, which the superblock seals
	sideJournal                 // a rollback journal or super-journal: never needed across sessions
	sideTemp                    // a file of no database: never reopened
)

// sideState is the in-session record of one authenticated sidecar, shared by
// every handle on it (one per path, held by the container; a temp file has its
// own). mu is held for reading across a read and its check, and for writing
// across a write and its tag update.
type sideState struct {
	mu      sync.RWMutex
	kind    sideKind
	c       *container // nil for a temp file
	name    string
	tags    []unitTag
	size    int64 // the length SQLite sees
	written bool  // a -wal written since its last seal
	initErr error // the first open's check failed: every later use fails too
}

// errSidecarTampered is the error of a sidecar that failed authentication.
func errSidecarTampered(name, why string) error {
	return &vfs.VFSError{Code: sqlite.SQLITE_IOERR_AUTH, Err: fmt.Errorf("vault: %s %s: %w", name, why, ErrTampered)}
}

// sidecarState returns the state of the authenticated sidecar name of c, made
// and checked by its first open in the session (see [sideState.load]) through
// f, which writable says may be cut.
func (c *container) sidecarState(name string, kind sideKind, f *os.File, writable bool) (*sideState, error) {
	c.sideMu.Lock()
	st := c.sides[name]
	if st != nil {
		c.sideMu.Unlock()
		st.mu.RLock()
		err := st.initErr
		st.mu.RUnlock()
		return st, err
	}
	st = &sideState{kind: kind, c: c, name: name}
	st.mu.Lock()
	if c.sides == nil {
		c.sides = map[string]*sideState{}
	}
	c.sides[name] = st
	c.sideMu.Unlock()
	defer st.mu.Unlock()
	if err := st.load(f, writable); err != nil {
		st.initErr = err
		c.sideMu.Lock()
		delete(c.sides, name)
		c.sideMu.Unlock()
		return nil, err
	}
	return st, nil
}

// existingSidecar returns the state of name if this session has one.
func (c *container) existingSidecar(name string) *sideState {
	c.sideMu.Lock()
	defer c.sideMu.Unlock()
	return c.sides[name]
}

// load sets up the state of a sidecar opened for the first time in the session.
// A -wal is checked against the container's seal: the sealed bytes must be
// there, unchanged, and only they are shown to SQLite; a writable open cuts the
// rest. A journal reads as empty. Caller holds st.mu (write).
func (st *sideState) load(f *os.File, writable bool) error {
	cut := func(n int64) error {
		if !writable {
			return nil
		}
		return f.Truncate(roundUnit(n))
	}
	if st.kind != sideWAL {
		return cut(0)
	}
	st.c.mu.RLock()
	seal := st.c.sealCommitted
	st.c.mu.RUnlock()
	if seal.length == 0 {
		return cut(0)
	}
	if seal.length > uint64(1)<<46 {
		return errSidecarTampered(st.name, "is sealed at an impossible length")
	}
	n := roundUnit(int64(seal.length))
	buf := make([]byte, n)
	if rn, err := f.ReadAt(buf, 0); int64(rn) < n {
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return errSidecarTampered(st.name, "is shorter than the container's seal of it")
	}
	tags := make([]unitTag, n/auxCryptUnit)
	for i := range tags {
		tags[i] = tagOf(buf[int64(i)*auxCryptUnit:][:auxCryptUnit])
	}
	partial, err := st.c.sidecarPlain(st, buf, seal.length)
	if err != nil {
		return err
	}
	if d := sealDigest(seal.length, tags, partial); subtle.ConstantTimeCompare(d[:], seal.digest[:]) != 1 {
		return errSidecarTampered(st.name, "does not match the container's seal of it")
	}
	st.tags, st.size = tags, int64(seal.length)
	return cut(n)
}

// sidecarPlain decrypts, from units (the sidecar's ciphertext from offset 0, in
// whole units), the plaintext prefix of the partial unit at length: what a seal
// of length hashes after the tags.
func (c *container) sidecarPlain(st *sideState, units []byte, length uint64) ([]byte, error) {
	r := int64(length % uint64(auxCryptUnit))
	if r == 0 {
		return nil, nil
	}
	k := int64(length / uint64(auxCryptUnit))
	if int64(len(units)) < (k+1)*auxCryptUnit {
		return nil, errSidecarTampered(st.name, "is shorter than the container's seal of it")
	}
	u := make([]byte, auxCryptUnit)
	copy(u, units[k*auxCryptUnit:])
	if cph := c.cipher; cph != nil && !allZero(u) {
		cph.Decrypt(u, uint64(k), domainWAL)
	}
	return u[:r], nil
}

// roundUnit rounds n up to a whole cipher unit.
func roundUnit(n int64) int64 { return (n + auxCryptUnit - 1) / auxCryptUnit * auxCryptUnit }

// tagAt is the tag of unit i, zero past the table. Caller holds st.mu.
func (st *sideState) tagAt(i int64) unitTag {
	if i < int64(len(st.tags)) {
		return st.tags[i]
	}
	return unitTag{}
}

// check verifies the ciphertext of unit i against its tag. Caller holds st.mu.
func (st *sideState) check(i int64, ct []byte) error {
	if tagOf(ct) != st.tagAt(i) {
		return errSidecarTampered(st.name, fmt.Sprintf("unit %d was changed outside the session", i))
	}
	return nil
}

// record sets the tags of the whole units in span, which starts at unit first.
// Caller holds st.mu (write).
func (st *sideState) record(first int64, span []byte) {
	end := first + int64(len(span))/auxCryptUnit
	if int64(len(st.tags)) < end {
		st.tags = append(st.tags, make([]unitTag, end-int64(len(st.tags)))...)
	}
	for i := first; i < end; i++ {
		st.tags[i] = tagOf(span[(i-first)*auxCryptUnit:][:auxCryptUnit])
	}
}

// writable refuses a write to a sidecar of a container this opener can't write.
func (st *sideState) writable() error {
	if st.c != nil && st.c.readOnlyRecipient {
		return ErrReadOnlyRecipient
	}
	return nil
}

// readAuth is ReadAt for an authenticated sidecar.
func (p *passFile) readAuth(b []byte, off int64) (int, error) {
	st := p.side
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.initErr != nil {
		return 0, st.initErr
	}
	if off >= st.size {
		return 0, io.EOF
	}
	n := min(int64(len(b)), st.size-off)
	u := auxCryptUnit
	unitStart := off / u * u
	unitEnd := roundUnit(off + n)
	span := make([]byte, unitEnd-unitStart)
	if _, err := p.f.ReadAt(span, unitStart); err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	for i := int64(0); i < int64(len(span)); i += u {
		if err := st.check((unitStart+i)/u, span[i:i+u]); err != nil {
			return 0, err
		}
	}
	p.cryptPages(span, unitStart, false)
	copy(b[:n], span[off-unitStart:])
	if n < int64(len(b)) {
		return int(n), io.EOF // past the length SQLite sees; the dispatcher zero-fills it
	}
	return int(n), nil
}

// writeAuth is WriteAt for an authenticated sidecar. A write into the sealed part
// of a -wal commits a seal that stops at it first.
func (p *passFile) writeAuth(b []byte, off int64) (int, error) {
	st := p.side
	if err := st.writable(); err != nil {
		return 0, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.initErr != nil {
		return 0, st.initErr
	}
	if err := p.resealBelow(off); err != nil {
		return 0, err
	}
	u := auxCryptUnit
	unitStart := off / u * u
	unitEnd := roundUnit(off + int64(len(b)))
	span := make([]byte, unitEnd-unitStart)
	// The units the write covers only in part keep the rest of their bytes: read,
	// check and decrypt them. A unit past the length SQLite sees holds nothing.
	end := off + int64(len(b))
	edges := []int64{unitStart}
	if last := unitEnd - u; last != unitStart {
		edges = append(edges, last)
	}
	for _, i := range edges {
		if (off <= i && end >= i+u) || i >= st.size {
			continue // covered whole, or past the end
		}
		unit := span[i-unitStart:][:u]
		if _, err := p.f.ReadAt(unit, i); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if err := st.check(i/u, unit); err != nil {
			return 0, err
		}
		p.cryptPages(unit, i, false)
	}
	copy(span[off-unitStart:], b)
	p.cryptPages(span, unitStart, true)
	if _, err := p.f.WriteAt(span, unitStart); err != nil {
		return 0, err
	}
	st.record(unitStart/u, span)
	st.size = max(st.size, off+int64(len(b)))
	st.written = true
	return len(b), nil
}

// truncateAuth is Truncate for an authenticated sidecar.
func (p *passFile) truncateAuth(n int64) error {
	st := p.side
	if err := st.writable(); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.initErr != nil {
		return st.initErr
	}
	if err := p.resealBelow(n); err != nil {
		return err
	}
	if err := p.f.Truncate(roundUnit(n)); err != nil {
		return err
	}
	if k := roundUnit(n) / auxCryptUnit; int64(len(st.tags)) > k {
		st.tags = st.tags[:k]
	}
	st.size = n
	return nil
}

// syncAuth makes a -wal's writes durable, then seals them into the container.
func (p *passFile) syncAuth() error {
	if err := syncBacking(p.f); err != nil {
		return err
	}
	st := p.side
	if st.kind != sideWAL {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.initErr != nil {
		return st.initErr
	}
	if !st.written {
		return nil
	}
	if err := p.seal(st.size); err != nil {
		return err
	}
	st.written = false
	return nil
}

// resealBelow keeps the seal true of the disk ahead of a change at offset off: if
// the container's seal of this -wal reaches past off, it commits, durably, one
// that stops there. Caller holds st.mu (write).
func (p *passFile) resealBelow(off int64) error {
	st := p.side
	if st.kind != sideWAL {
		return nil
	}
	if uint64(off) >= st.c.sealReach() {
		return nil
	}
	return p.seal(off)
}

// seal commits, durably, a seal of the first length bytes of this -wal. Caller
// holds st.mu (write).
func (p *passFile) seal(length int64) error {
	st := p.side
	s := walSeal{length: uint64(length)}
	if length > 0 {
		var partial []byte
		if r := length % auxCryptUnit; r != 0 {
			k := length / auxCryptUnit
			unit := make([]byte, auxCryptUnit)
			if _, err := p.f.ReadAt(unit, k*auxCryptUnit); err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if err := st.check(k, unit); err != nil {
				return err
			}
			p.cryptPages(unit, k*auxCryptUnit, false)
			partial = unit[:r]
		}
		tags := st.tags
		if k := length / auxCryptUnit; int64(len(tags)) < k {
			tags = append(tags[:len(tags):len(tags)], make([]unitTag, k-int64(len(tags)))...)
		}
		s.digest = sealDigest(s.length, tags, partial)
	}
	return st.c.commitSeal(s)
}

// sealReach is how far into the -wal a seal of this container reaches: the
// committed one, or one a failed commit left to write.
func (c *container) sealReach() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return max(c.seal.length, c.sealCommitted.length)
}

// commitSeal commits s as the container's seal of its -wal, durably.
func (c *container) commitSeal(s walSeal) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readOnly || c.readOnlyRecipient {
		return ErrReadOnlyRecipient
	}
	c.seal = s
	return c.commitWith(true)
}

// deleteSidecar is VFS.Delete for a sidecar of an authenticated container: a
// sealed -wal is unsealed first, and the session's state of the file is reset.
// A journal's state goes with it: each super-journal has a name of its own, and
// a journal opened again starts empty (see [sideState.load]).
func (c *container) deleteSidecar(name string, kind sideKind) error {
	st := c.existingSidecar(name)
	if st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		if kind != sideWAL {
			defer func() {
				c.sideMu.Lock()
				if c.sides[name] == st {
					delete(c.sides, name)
				}
				c.sideMu.Unlock()
			}()
		}
	}
	if kind == sideWAL && c.sealReach() > 0 {
		if err := c.commitSeal(walSeal{}); err != nil {
			return err
		}
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if st != nil {
		st.tags, st.size, st.written = nil, 0, false
	}
	return nil
}

// authSidecar returns the authenticated container a -wal, rollback journal or
// super-journal named name belongs to, and its kind; nil for any other file.
func authSidecar(name string) (*container, sideKind) {
	var db string
	var kind sideKind
	switch {
	case strings.HasSuffix(name, "-wal"):
		db, kind = strings.TrimSuffix(name, "-wal"), sideWAL
	case strings.HasSuffix(name, "-journal"):
		db, kind = strings.TrimSuffix(name, "-journal"), sideJournal
	default:
		i := strings.LastIndex(name, "-mj")
		if i <= 0 {
			return nil, 0
		}
		db, kind = name[:i], sideJournal
	}
	containers.mu.Lock()
	c := containers.m[db]
	containers.mu.Unlock()
	if c == nil {
		return nil, 0
	}
	c.mu.RLock()
	auth := c.authenticated
	c.mu.RUnlock()
	if !auth {
		return nil, 0
	}
	return c, kind
}

// authenticateSidecar gives f, just opened, its authentication: the state of
// its database's sidecar when that container is authenticated, or a state of
// its own for a temp file once any database this VFS opened is.
func (v *VFS) authenticateSidecar(f *passFile, name string, flags vfs.OpenFlags) error {
	if name == "" {
		v.cipherMu.Lock()
		auth := v.tempAuth
		v.cipherMu.Unlock()
		if auth && f.cipher != nil {
			f.side = &sideState{kind: sideTemp, name: "a temp file"}
		}
		return nil
	}
	if _, ok := sidecarOf(name, flags); !ok {
		return nil
	}
	c, kind := authSidecar(name)
	if c == nil {
		return nil
	}
	writable := !flags.Has(vfs.OpenReadOnly) && !c.readOnly && !c.readOnlyRecipient
	st, err := c.sidecarState(name, kind, f.f, writable)
	if err != nil {
		return err
	}
	f.side = st
	return nil
}
