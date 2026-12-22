// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeRemoteConn is a stand-in driver.Conn returned by a registered opener.
type fakeRemoteConn struct{ dsn string }

func (fakeRemoteConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (fakeRemoteConn) Close() error                        { return nil }
func (fakeRemoteConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func TestDSNScheme(t *testing.T) {
	cases := []struct {
		dsn    string
		scheme string
		ok     bool
	}{
		{":memory:", "", false},
		{"file:test.db", "", false},
		{"file:test.db?cache=shared&mode=memory", "", false},
		{"/var/lib/app.db", "", false},
		{"./rel/path.db", "", false},
		{"file:///tmp/x.db", "file", true}, // URL-shaped but reserved → handled locally
		{"quicsql://host:7801/db?token=x", "quicsql", true},
		{"H2C://Host/DB", "h2c", true}, // case-insensitive
		{"my+scheme.v1://h", "my+scheme.v1", true},
		{"quicsql://host/db?next=file:///x", "quicsql", true},

		// "://" further into a local path or its query is not a scheme.
		{"file:data/a://b.db", "", false},
		{"file:a%3A//b.db", "", false},
		{"file:x.db?note=http://h", "", false},
		{"x.db?note=http://h", "", false},
		{"data/a://b.db", "", false},
		{"./a://b.db", "", false},
		{"/abs/a://b.db", "", false},
		{"://b.db", "", false},
		{"1a://b.db", "", false},
		{"my_dir://b.db", "", false},
		{"quicsql%3A//host/db", "", false},
		{"FILE:x", "", false},
		{"File:///tmp/x.db", "file", true},

		// One letter is a Windows drive.
		{"C://x.db", "", false},
		{"c:/x.db", "", false},

		// Ambiguous: also a relative path under a directory named "data:".
		{"data://b.db", "data", true},
		{"./data://b.db", "", false},
		{"file:data://b.db", "", false},
	}
	for _, c := range cases {
		got, ok := dsnScheme(c.dsn)
		if got != c.scheme || ok != c.ok {
			t.Errorf("dsnScheme(%q) = (%q, %v), want (%q, %v)", c.dsn, got, ok, c.scheme, c.ok)
		}
	}
	// Remote is every URL-shaped DSN but a file:// URI, in any letter case.
	for _, c := range cases {
		want := c.ok && c.scheme != "file"
		if _, remote := remoteOpenerFor(c.dsn); remote != want {
			t.Errorf("remoteOpenerFor(%q) remote = %v, want %v", c.dsn, remote, want)
		}
	}
}

// TestLocalPathContainingSchemeSeparator opens a real database whose path
// contains "://" through every local form of DSN.
func TestLocalPathContainingSchemeSeparator(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("':' is not allowed in Windows file names")
	}
	viaDSN := func(prefix string) func(string) (*sql.DB, error) {
		return func(path string) (*sql.DB, error) { return sql.Open("sqlite", prefix+path) }
	}
	cases := []struct {
		name string
		open func(path string) (*sql.DB, error)
	}{
		{"Config.Path", func(path string) (*sql.DB, error) {
			db, err := Open(context.Background(), Config{Path: path})
			if err != nil {
				return nil, err
			}
			return db.DB, nil
		}},
		{"file URI", viaDSN("file:")},
		{"bare path", viaDSN("")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "a:")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			db, err := c.open(dir + "//b.db")
			if err != nil {
				t.Fatalf("open: %v", err)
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
				t.Fatalf("database is not at the path given: %v", err)
			}
		})
	}
}

func TestRegisterRemoteSchemeDispatch(t *testing.T) {
	var seen string
	scheme := uniqueName("faketest")
	RegisterRemoteScheme(scheme, func(dsn string) (driver.Conn, error) {
		seen = dsn
		return fakeRemoteConn{dsn: dsn}, nil
	})

	dsn := scheme + "://host:9/appdb?token=abc"
	c, err := newDriver().Open(dsn)
	if err != nil {
		t.Fatalf("Open(%q): %v", dsn, err)
	}
	if fc, ok := c.(fakeRemoteConn); !ok || fc.dsn != dsn {
		t.Fatalf("Open returned %#v, want fakeRemoteConn{%q}", c, dsn)
	}
	if seen != dsn {
		t.Fatalf("opener saw %q, want the full DSN %q", seen, dsn)
	}
}

func TestUnregisteredRemoteSchemeHint(t *testing.T) {
	_, err := newDriver().Open("quicsqlmissing://h/db")
	if err == nil {
		t.Fatal("Open of an unregistered remote scheme should error")
	}
	if !strings.Contains(err.Error(), "quicsqlmissing") || !strings.Contains(err.Error(), "import") {
		t.Fatalf("error is not helpful: %v", err)
	}
}

func TestLocalDSNNotIntercepted(t *testing.T) {
	// An in-memory DSN must still open the local engine, not the remote path.
	c, err := newDriver().Open(":memory:")
	if err != nil {
		t.Fatalf("open :memory:: %v", err)
	}
	if _, ok := c.(fakeRemoteConn); ok {
		t.Fatal(":memory: was wrongly dispatched to a remote opener")
	}
	c.Close()
}

func TestRegisterRemoteSchemePanics(t *testing.T) {
	op := func(string) (driver.Conn, error) { return nil, nil }
	mustPanic(t, "nil opener", func() { RegisterRemoteScheme("nilop", nil) })
	mustPanic(t, "empty scheme", func() { RegisterRemoteScheme("", op) })
	mustPanic(t, "reserved file scheme", func() { RegisterRemoteScheme("file", op) })
	mustPanic(t, "reserved file scheme, upper case", func() { RegisterRemoteScheme("FILE", op) })
	// Schemes no DSN can dispatch to.
	for _, s := range []string{"c", "1ab", "+ab", "my_scheme", "a b", "a/b", "ab:", "ab://", "schéme"} {
		mustPanic(t, "scheme "+s, func() { RegisterRemoteScheme(s, op) })
	}

	dup := uniqueName("dupscheme")
	RegisterRemoteScheme(dup, op)
	mustPanic(t, "duplicate scheme", func() { RegisterRemoteScheme(dup, op) })
}

func mustPanic(t *testing.T, what string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s: expected panic, got none", what)
		}
	}()
	fn()
}
