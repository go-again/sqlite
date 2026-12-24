package vault

import (
	"io"

	"gosqlite.org/vfs/crypto"
)

// An encrypted rollback journal keeps its exact length, which SQLite depends on
// after a crash: in a transaction across ATTACHed databases each journal ends in
// the super-journal's name, which SQLite finds by the journal's length, and with
// PERSIST it cuts the journal to journal_size_limit, which can be any length.
// Rounding the length to whole cipher units hid the name, and a committed
// transaction was rolled back.
//
// The length is encoded in the file's: a journal of S bytes, with S = kU + r and
// 0 < r < U for the cipher unit U, is (k+1)U + r bytes on disk — every unit
// whole, the one holding the tail included, then r bytes of padding; a journal
// of whole units is that long on disk. So the length needs no write of its own:
// a write that grows the journal writes its padding in the same pwrite. No
// synced byte is rewritten: SQLite writes after a sync only at sector
// boundaries, which are unit boundaries at or past the tail unit, and the tail
// unit is rewritten only by SQLite's own writes into it before a sync, or by a
// truncation. A crash between a write and the truncation it needs leaves the old
// length, of a state never synced. The WAL and the temp files keep whole units:
// SQLite reads none of them by their length.

// exactOnDisk is the length on disk of a journal of s bytes, laid out as
// [crypto.ExactLengthOnDisk] describes, which vfs/crypto uses for the same files.
func exactOnDisk(s int64) int64 { return crypto.ExactLengthOnDisk(s, auxCryptUnit) }

// exactFromDisk is the length of a journal that is n bytes on disk.
func exactFromDisk(n int64) int64 { return crypto.ExactLengthFromDisk(n, auxCryptUnit) }

func (p *passFile) sizeExact() (int64, error) {
	s, _, err := p.lengthsExact()
	return s, err
}

// lengthsExact returns the journal's length and its length on disk.
func (p *passFile) lengthsExact() (s, onDisk int64, err error) {
	fi, err := p.f.Stat()
	if err != nil {
		return 0, 0, err
	}
	return exactFromDisk(fi.Size()), fi.Size(), nil
}

func (p *passFile) readExact(b []byte, off int64) (int, error) {
	s, err := p.sizeExact()
	if err != nil {
		return 0, err
	}
	if off >= s {
		return 0, io.EOF
	}
	end := min(off+int64(len(b)), s)
	u := auxCryptUnit
	unitStart := off / u * u
	unitEnd := (end + u - 1) / u * u
	bp := getExtent(uint64(unitEnd - unitStart))
	defer putExtent(bp)
	span := *bp
	rn, rerr := p.f.ReadAt(span, unitStart)
	if rerr != nil && rerr != io.EOF {
		return 0, rerr
	}
	whole := rn / int(u) * int(u) // all of span, as the units below s are whole on disk
	clear(span[whole:])
	p.cryptPages(span[:whole], unitStart, false)
	n := copy(b, span[off-unitStart:end-unitStart])
	if n < len(b) {
		return n, io.EOF // short read; the dispatcher zero-fills the tail
	}
	return n, nil
}

func (p *passFile) writeExact(b []byte, off int64) (int, error) {
	s, onDisk, err := p.lengthsExact()
	if err != nil {
		return 0, err
	}
	if tail := (s + auxCryptUnit - 1) / auxCryptUnit * auxCryptUnit; off > tail {
		// Fill the gap, so it reads as zeros. The tail unit's slack past s is
		// zeros already, and the unit is left alone: it may hold bytes SQLite has
		// synced, which is why it writes past them. What lies past the tail unit on
		// disk is padding.
		gap := make([]byte, off-tail, off-tail+int64(len(b)))
		return len(b), p.writeExactFrom(append(gap, b...), tail, s, onDisk)
	}
	return len(b), p.writeExactFrom(b, off, s, onDisk)
}

// writeExactFrom writes b at off, which is at most the end of the unit holding
// the journal's last byte, s its length; onDisk is the file's.
func (p *passFile) writeExactFrom(b []byte, off, s, onDisk int64) error {
	u := auxCryptUnit
	newS := max(s, off+int64(len(b)))
	unitStart := off / u * u
	unitEnd := (off + int64(len(b)) + u - 1) / u * u
	var pad int64
	if newS > s {
		pad = newS % u // unitEnd is the end of the tail unit
	}
	buf := make([]byte, unitEnd-unitStart+pad)
	span := buf[:unitEnd-unitStart]
	if off != unitStart || int64(len(b)) != int64(len(span)) {
		// Read-modify-write the units b covers part of. Those at or past the tail
		// unit's end are the padding, or nothing: zeros.
		whole := min(unitEnd, (s+u-1)/u*u) - unitStart
		if whole > 0 {
			rn, rerr := p.f.ReadAt(span[:whole], unitStart)
			if rerr != nil && rerr != io.EOF {
				return rerr
			}
			clear(span[rn/int(u)*int(u) : whole])
			p.cryptPages(span[:whole], unitStart, false)
		}
	}
	copy(span[off-unitStart:], b)
	p.cryptPages(span, unitStart, true)
	if _, err := p.f.WriteAt(buf, unitStart); err != nil {
		return err
	}
	if want := exactOnDisk(newS); newS > s && max(onDisk, int64(len(buf))+unitStart) > want {
		return p.f.Truncate(want) // the old padding reached past the new length on disk
	}
	return nil
}

// truncateExact cuts the journal to n bytes. The slack of the new tail unit is
// zeroed first, so a later write past n leaves a gap of zeros, as on a plain
// file; then the length on disk is set.
func (p *passFile) truncateExact(n int64) error {
	s, err := p.sizeExact()
	if err != nil {
		return err
	}
	switch tail := (s + auxCryptUnit - 1) / auxCryptUnit * auxCryptUnit; {
	case n == s:
		return nil
	case n > tail:
		_, err := p.writeExact(nil, n) // the gap up to n, as zeros
		return err
	case n > s:
		return p.f.Truncate(exactOnDisk(n)) // the tail unit's slack is zeros already
	}
	u := auxCryptUnit
	if r := n % u; r != 0 {
		k := n / u * u
		unit := make([]byte, u)
		if _, err := p.f.ReadAt(unit, k); err != nil && err != io.EOF {
			return err
		}
		p.cryptPages(unit, k, false)
		clear(unit[r:])
		p.cryptPages(unit, k, true)
		if _, err := p.f.WriteAt(unit, k); err != nil {
			return err
		}
	}
	return p.f.Truncate(exactOnDisk(n))
}
