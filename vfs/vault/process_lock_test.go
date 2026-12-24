package vault

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/crypto/keyring"
)

// holderEnv tells the test binary, run again as a child, to hold a database open.
const holderEnv = "VAULT_TEST_HOLD"

// TestMain lets the test binary act as a second process: with holderEnv set it
// opens the database, prints "ready", and holds it until its stdin closes.
func TestMain(m *testing.M) {
	if spec := os.Getenv(holderEnv); spec != "" {
		os.Exit(holdOpen(spec))
	}
	os.Exit(m.Run())
}

func holdOpen(spec string) int {
	var mode, path string
	if _, err := fmt.Sscanf(spec, "%s %s", &mode, &path); err != nil {
		fmt.Println("bad spec:", err)
		return 2
	}
	cfg := sqlite.Config{Path: path}
	if mode == "ro" {
		cfg.Mode = sqlite.ModeReadOnly
	}
	db, err := Open(context.Background(), cfg, Options{Key: holderKey})
	if err == nil {
		err = db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(new(int))
	}
	if err != nil {
		fmt.Println("open:", err)
		return 1
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = db.Close()
	return 0
}

// holderKey is the key every database these tests hand to another process uses.
var holderKey = make([]byte, 32)

// holdInChild opens path in another process ("rw" or "ro") and returns once it
// holds it; the cleanup lets it go.
func holdInChild(t *testing.T, mode, path string) (release func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), holderEnv+"="+mode+" "+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if line != "ready\n" {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("child: %q", line)
	}
	done := false
	release = func() {
		if !done {
			done = true
			_ = stdin.Close()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(release)
	return release
}

func makeHolderDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shared.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: path}, Options{Key: holderKey})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE t(v)`)
	mustExec(t, db, `INSERT INTO t VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func openKeyErr(path string, mode sqlite.AccessMode) error {
	db, err := Open(context.Background(), sqlite.Config{Path: path, Mode: mode}, Options{Key: holderKey})
	if err != nil {
		return err
	}
	return db.Close()
}

// TestOtherProcessRefused: a database open in another process is refused, by
// Open and by every offline operation, with ErrBusy. Two processes used to
// build separate containers over the same file and lose each other's commits.
func TestOtherProcessRefused(t *testing.T) {
	path := makeHolderDB(t)
	release := holdInChild(t, "rw", path)
	for name, try := range map[string]func() error{
		"Open":           func() error { return openKeyErr(path, "") },
		"Open read-only": func() error { return openKeyErr(path, sqlite.ModeReadOnly) },
		"Compact":        func() error { return Compact(sqlite.Config{Path: path}, Options{Key: holderKey}) },
		"CompactLogical": func() error { return CompactLogical(sqlite.Config{Path: path}, Options{Key: holderKey}) },
		"Snapshot": func() error {
			return Snapshot(filepath.Join(t.TempDir(), "b.dbz"), path, Options{Key: holderKey}, Options{Key: holderKey})
		},
	} {
		if err := try(); !errors.Is(err, ErrBusy) {
			t.Errorf("%s while another process has it open: %v, want ErrBusy", name, err)
		}
	}
	release()
	if err := openKeyErr(path, ""); err != nil {
		t.Fatalf("Open once the other process has gone: %v", err)
	}
}

// TestOtherProcessReadersShare: read-only opens share the database across
// processes; a writer is refused while one holds it.
func TestOtherProcessReadersShare(t *testing.T) {
	path := makeHolderDB(t)
	holdInChild(t, "ro", path)
	if err := openKeyErr(path, sqlite.ModeReadOnly); err != nil {
		t.Fatalf("read-only Open beside another process's read-only open: %v", err)
	}
	if err := openKeyErr(path, ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("read-write Open beside another process's read-only open: %v, want ErrBusy", err)
	}
	// CompactLogical replaces the file, which a reader's shared lock does not allow.
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := CompactLogical(sqlite.Config{Path: path, Mode: sqlite.ModeReadOnly}, Options{Key: holderKey}); err == nil {
		t.Fatal("a read-only CompactLogical beside another process's reader replaced the file")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the file changed under another process's reader (read: %v)", err)
	}
}

// TestOtherProcessKeyManagementRefused: Rewrap and Rekey refuse a database open
// in another process.
func TestOtherProcessKeyManagementRefused(t *testing.T) {
	alice, aliceID, err := keyring.GeneratePostQuantum()
	if err != nil {
		t.Fatal(err)
	}
	path := makeRecipientsDB(t, alice)
	// The child opens with the raw holder key, which this database refuses;
	// hold the file the way another process's container would instead.
	f, err := openLocked(path, os.O_RDWR, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	m := keyring.Membership{Members: []keyring.Recipient{alice}}
	if err := Rewrap(path, aliceID, nil, m); !errors.Is(err, ErrBusy) {
		t.Errorf("Rewrap: %v, want ErrBusy", err)
	}
	if err := Rekey(path, aliceID, nil, m); !errors.Is(err, ErrBusy) {
		t.Errorf("Rekey: %v, want ErrBusy", err)
	}

	// Members only reads, under a shared lock, which an exclusive one refuses.
	admin, adminID, err := keyring.GeneratePostQuantumMaster()
	if err != nil {
		t.Fatal(err)
	}
	mpath := filepath.Join(t.TempDir(), "members.dbz")
	db, err := Open(context.Background(), sqlite.Config{Path: mpath}, Options{
		Masters: []keyring.MasterRecipient{admin}, SignWith: adminID, Recipients: []keyring.Recipient{alice},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	mf, err := openLocked(mpath, os.O_RDWR, false)
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Close()
	if _, err := Members(mpath, adminID); !errors.Is(err, ErrBusy) {
		t.Errorf("Members: %v, want ErrBusy", err)
	}
}
