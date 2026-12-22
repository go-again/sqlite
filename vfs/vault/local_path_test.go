package vault

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	sqlite "gosqlite.org"
)

// TestOpenPathContainingSchemeSeparator: a path with "://" in it names a local
// container, not a network DSN.
func TestOpenPathContainingSchemeSeparator(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("':' is not allowed in Windows file names")
	}
	dir := filepath.Join(t.TempDir(), "a:")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := Open(context.Background(), sqlite.Config{Path: dir + "//b.db"}, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(v TEXT); INSERT INTO t VALUES ('hi')`); err != nil {
		t.Fatalf("write: %v", err)
	}
	var v string
	if err := db.QueryRow(`SELECT v FROM t`).Scan(&v); err != nil || v != "hi" {
		t.Fatalf("read = %q, %v; want \"hi\"", v, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.db")); err != nil {
		t.Fatalf("container is not at the path given: %v", err)
	}
}
