package sqlite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
)

func TestFdatasync(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if _, err := Fdatasync(true); !errors.Is(err, ErrFdatasyncUnavailable) {
			t.Fatalf("Fdatasync(true) on %s = %v, want ErrFdatasyncUnavailable", runtime.GOOS, err)
		}
		if FdatasyncEnabled() {
			t.Fatal("FdatasyncEnabled reports true where fdatasync is unavailable")
		}
		if was, err := Fdatasync(false); err != nil || was {
			t.Fatalf("Fdatasync(false) on %s = (%v, %v), want (false, nil): off is in effect", runtime.GOOS, was, err)
		}
		return
	}

	prev, err := Fdatasync(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = Fdatasync(prev) })
	if !FdatasyncEnabled() {
		t.Fatal("FdatasyncEnabled is false after Fdatasync(true)")
	}

	// A durable commit still works through the switched sync call.
	db, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "x.db")+"?_synchronous=full")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(x); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatalf("commit with fdatasync: %v", err)
	}

	if was, err := Fdatasync(false); err != nil || !was {
		t.Fatalf("Fdatasync(false) = (%v, %v), want (true, nil)", was, err)
	}
}

func TestOFDLocking(t *testing.T) {
	if runtime.GOOS != "linux" {
		if _, err := OFDLocking(true); !errors.Is(err, ErrOFDLockingUnavailable) {
			t.Fatalf("OFDLocking(true) on %s = %v, want ErrOFDLockingUnavailable", runtime.GOOS, err)
		}
		if OFDLockingEnabled() {
			t.Fatal("OFDLockingEnabled reports true where OFD locks are unavailable")
		}
		if was, err := OFDLocking(false); err != nil || was {
			t.Fatalf("OFDLocking(false) on %s = (%v, %v), want (false, nil): POSIX locking is in effect", runtime.GOOS, was, err)
		}
		return
	}

	// Earlier tests in this process have already locked database files, so
	// the mode is frozen: re-asserting it always works, changing it reports
	// ErrOFDLockingTooLate (or Unavailable, after a kernel fallback).
	db, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(x)`); err != nil { // takes a file lock
		t.Fatal(err)
	}
	cur := OFDLockingEnabled()
	if _, err := OFDLocking(cur); err != nil {
		t.Fatalf("OFDLocking(%v) with the mode in effect = %v, want nil", cur, err)
	}
	_, err = OFDLocking(!cur)
	if !errors.Is(err, ErrOFDLockingTooLate) && !errors.Is(err, ErrOFDLockingUnavailable) {
		t.Fatalf("changing OFD mode after a lock = %v, want ErrOFDLockingTooLate", err)
	}
}

// TestNewLimits checks the limit identifiers added with the current engine
// are wired through GetLimit / SetLimit.
func TestNewLimits(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	for name, id := range map[string]int{"SCHEMA": SQLITE_LIMIT_SCHEMA, "TRIGGER_STEPS": SQLITE_LIMIT_TRIGGER_STEPS} {
		if got := c.GetLimit(id); got <= 0 {
			t.Errorf("GetLimit(SQLITE_LIMIT_%s) = %d, want a positive default", name, got)
		}
		c.SetLimit(id, 1000)
		if got := c.GetLimit(id); got != 1000 {
			t.Errorf("SQLITE_LIMIT_%s after SetLimit(1000) = %d", name, got)
		}
	}
}
