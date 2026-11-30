package crypto_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/cksm"
	"gosqlite.org/vfs/crypto"
)

// TestStackedLowerCloseRefused checks both compositions — crypto over cksm and
// cksm over crypto: the lower VFS cannot close while the upper one wraps it,
// even with no file open, and closes once the upper one has.
func TestStackedLowerCloseRefused(t *testing.T) {
	key := make([]byte, 32)
	t.Run("crypto over cksm", func(t *testing.T) {
		lowerName, lower, err := cksm.New(cksm.Options{})
		if err != nil {
			t.Fatal(err)
		}
		upperName, upper, err := crypto.New(crypto.Options{Key: key, WrapVFS: lowerName})
		if err != nil {
			t.Fatal(err)
		}
		checkStack(t, upperName, lower.Close, upper.Close)
	})
	t.Run("cksm over crypto", func(t *testing.T) {
		lowerName, lower, err := crypto.New(crypto.Options{Key: key})
		if err != nil {
			t.Fatal(err)
		}
		upperName, upper, err := cksm.New(cksm.Options{WrapVFS: lowerName})
		if err != nil {
			t.Fatal(err)
		}
		checkStack(t, upperName, lower.Close, upper.Close)
	})
}

func checkStack(t *testing.T, upperName string, closeLower, closeUpper func() error) {
	t.Helper()
	if err := closeLower(); !errors.Is(err, vfs.ErrInUse) {
		t.Fatalf("lower Close under a live upper = %v, want vfs.ErrInUse", err)
	}
	db, err := sql.Open(sqlite.DriverName, filepath.Join(t.TempDir(), "x.db")+"?vfs="+upperName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("upper after a refused lower Close: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeUpper(); err != nil {
		t.Fatal(err)
	}
	if err := closeLower(); err != nil {
		t.Fatalf("lower Close after the upper closed = %v, want nil", err)
	}
}
