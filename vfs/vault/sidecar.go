package vault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"

	"gosqlite.org/vfs"
	"gosqlite.org/vfs/crypto"
)

// sidecarCipher returns the cipher a pass-through file opened by name is
// encrypted under. A database's rollback journal and -wal take the data key of
// that database's container, found by name: in recipients mode every container
// has its own key, and the one this VFS opened last need not be the right one (an
// ATTACHed database, or another connection's). A file of no database — a temp
// database or journal, a sub-journal, a transient file — lives only as long as
// the connection, and takes the VFS's ephemeral key, under [Options.Cipher],
// once any database this VFS opened is encrypted.
//
// A super-journal, which ties together the journals of one transaction across
// ATTACHed databases, is not encrypted. It holds only the names of those
// journals, which the directory shows anyway, and each of the databases, which
// may each have a key of its own, must be able to read it when it recovers
// alone.
func (v *VFS) sidecarCipher(name string, flags vfs.OpenFlags) (crypto.PageCipher, error) {
	if flags.Has(openSuperJournal) {
		return nil, nil
	}
	if db, ok := sidecarOf(name, flags); ok {
		containers.mu.Lock()
		c := containers.m[db]
		containers.mu.Unlock()
		if c != nil {
			return c.cipher, nil
		}
		if cph, found, err := v.closedCipher(db); found || err != nil {
			return cph, err
		}
	}
	v.cipherMu.Lock()
	defer v.cipherMu.Unlock()
	if !v.tempEncrypted {
		return nil, nil // no database this VFS opened is encrypted
	}
	if v.ephemeral == nil {
		kind := v.keyCfg.cipher
		key := make([]byte, crypto.KeyLen(kind))
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		cph, err := crypto.NewCipher(kind, key)
		if err != nil {
			return nil, err
		}
		v.ephemeral = cph
	}
	return v.ephemeral, nil
}

// closedCipher returns the data-key cipher of the database at db, which this
// process does not have open, and whether there is one. Cleaning up after a
// transaction across ATTACHed databases, SQLite reads the journal of each of
// them, open or not, to see whether it still names the super-journal; under
// another key, the name reads as noise, and the super-journal goes while a
// journal still needs it. The container is read, under this VFS's keys, without
// its lock: only its key is wanted, and the journal is read, never written.
func (v *VFS) closedCipher(db string) (crypto.PageCipher, bool, error) {
	f, err := os.Open(db)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	kc := v.keyCfg
	kc.writeAs, kc.anchor, kc.authenticate, kc.ctx, kc.owner = nil, nil, false, nil, nil
	c, err := newContainerOver(fileBacking{f}, true, defaultBlockSize, defaultPageSize, defaultSegEntries, CompressionDefault, kc)
	if err != nil {
		return nil, false, fmt.Errorf("vault: read the key of %q for its journal: %w", db, err)
	}
	cph := c.cipher
	if err := c.back.Close(); err != nil {
		return nil, false, err
	}
	return cph, true, nil
}

// openSuperJournal is SQLITE_OPEN_SUPER_JOURNAL, the flag of the file that ties
// together the journals of one transaction across ATTACHed databases. It is
// named after the main database, with "-mj" and a random suffix.
const openSuperJournal vfs.OpenFlags = 0x00004000

// sidecarOf returns the database a named rollback journal, -wal or
// super-journal belongs to.
func sidecarOf(name string, flags vfs.OpenFlags) (string, bool) {
	switch {
	case name == "":
		return "", false
	case flags.Has(vfs.OpenMainJournal):
		return strings.CutSuffix(name, "-journal")
	case flags.Has(vfs.OpenWAL):
		return strings.CutSuffix(name, "-wal")
	case flags.Has(openSuperJournal):
		if i := strings.LastIndex(name, "-mj"); i > 0 {
			return name[:i], true
		}
	}
	return "", false
}
