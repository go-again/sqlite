package vault

import (
	"path/filepath"
	"testing"

	"gosqlite.org/crypto/keyring"
	"gosqlite.org/vfs"
)

// TestSidecarUsesItsDatabasesKey: a -wal or -journal is encrypted under the data
// key of the database it belongs to, not under whichever database this VFS
// opened last, and a temp file under a key of its own. In recipients mode each
// container has its own data key, so with a second database ATTACHed the
// sidecars of the first used to get the other key. A journal SQLite reopens
// with the super-journal flag, to clean up after a transaction across ATTACHed
// databases, is still that journal; a super-journal itself is not encrypted.
func TestSidecarUsesItsDatabasesKey(t *testing.T) {
	r, id, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewVFS(Options{Recipients: []keyring.Recipient{r}, Identities: []keyring.Identity{id}})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.dbz"), filepath.Join(dir, "b.dbz")
	main := vfs.OpenMainDB | vfs.OpenReadWrite | vfs.OpenCreate
	fa, _, err := v.Open(a, main)
	if err != nil {
		t.Fatal(err)
	}
	defer fa.Close()
	fb, _, err := v.Open(b, main)
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	ca, cb := fa.(*mainFile).c.cipher, fb.(*mainFile).c.cipher
	if ca == cb {
		t.Fatal("the two containers share a cipher; the test needs two data keys")
	}
	for _, side := range []struct {
		suffix string
		flags  vfs.OpenFlags
	}{
		{"-wal", vfs.OpenWAL},
		{"-journal", vfs.OpenMainJournal},
		{"-journal", openSuperJournal},
	} {
		f, _, err := v.Open(a+side.suffix, side.flags|vfs.OpenReadWrite|vfs.OpenCreate)
		if err != nil {
			t.Fatal(err)
		}
		got := f.(*passFile).cipher
		_ = f.Close()
		if got != ca {
			t.Errorf("a%s is encrypted under another database's key", side.suffix)
		}
	}
	f, _, err := v.Open(a+"-mj0123AB9CD", openSuperJournal|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	if f.(*passFile).cipher != nil {
		t.Error("a super-journal is encrypted")
	}
	_ = f.Close()
	// A temp file belongs to no database: it takes the VFS's own ephemeral key.
	f, _, err = v.Open("", vfs.OpenTempDB|vfs.OpenReadWrite|vfs.OpenCreate|vfs.OpenDeleteOnClose)
	if err != nil {
		t.Fatal(err)
	}
	got := f.(*passFile).cipher
	_ = f.Close()
	if got == nil || got == ca || got == cb {
		t.Error("a temp file is not encrypted under the VFS's ephemeral key")
	}
}
