package fileio_test

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	sqlite "gosqlite.org"
	"gosqlite.org/ext/fileio"
	"gosqlite.org/internal/testhelp"
)

func openOS(t *testing.T) (*sql.DB, *sql.Conn) {
	t.Helper()
	db, sc := testhelp.OpenPinned(t, "sqlite", ":memory:")
	testhelp.RegisterOn(t, sc, fileio.Register)
	return db, sc
}

func openFS(t *testing.T, fsys fstest.MapFS) (*sql.DB, *sql.Conn) {
	t.Helper()
	db, sc := testhelp.OpenPinned(t, "sqlite", ":memory:")
	testhelp.RegisterOn(t, sc, func(c *sqlite.Conn) error { return fileio.RegisterFS(c, fsys) })
	return db, sc
}

func TestLsmode(t *testing.T) {
	_, sc := openOS(t)
	for _, tc := range []struct {
		mode int64
		want string
	}{
		{int64(0o644), "-rw-r--r--"},
		{int64(0o755) | int64(os.ModeDir), "drwxr-xr-x"},
	} {
		var got string
		if err := sc.QueryRowContext(context.Background(),
			`SELECT lsmode(?)`, tc.mode).Scan(&got); err != nil {
			t.Errorf("lsmode(%o): %v", tc.mode, err)
			continue
		}
		if got != tc.want {
			t.Errorf("lsmode(%o)=%q, want %q", tc.mode, got, tc.want)
		}
	}
}

func TestReadfile_OS(t *testing.T) {
	_, sc := openOS(t)
	tmp := t.TempDir()
	path := filepath.Join(tmp, "hello.txt")
	want := []byte("hello, fileio")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	var got []byte
	if err := sc.QueryRowContext(context.Background(),
		`SELECT readfile(?)`, path).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("got %q, want %q", got, want)
	}

	// Missing file → NULL (which Scan into []byte yields as nil).
	got = nil
	if err := sc.QueryRowContext(context.Background(),
		`SELECT readfile(?)`, filepath.Join(tmp, "nope.txt")).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Errorf("missing file readfile got %v, want nil", got)
	}
}

func TestReadfile_FS_Sandbox(t *testing.T) {
	fsys := fstest.MapFS{
		"hello.txt": &fstest.MapFile{Data: []byte("from-fsys")},
	}
	_, sc := openFS(t, fsys)
	var got []byte
	if err := sc.QueryRowContext(context.Background(),
		`SELECT readfile('hello.txt')`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "from-fsys" {
		t.Errorf("got %q, want %q", got, "from-fsys")
	}
}

func TestWritefile_NotRegisteredInFSMode(t *testing.T) {
	_, sc := openFS(t, fstest.MapFS{})
	_, err := sc.ExecContext(context.Background(),
		`SELECT writefile('/tmp/x', 'data')`)
	if err == nil {
		t.Error("writefile in FS mode: want error, got nil")
	}
}

func TestWritefile_OSRoundTrip(t *testing.T) {
	_, sc := openOS(t)
	tmp := t.TempDir()
	path := filepath.Join(tmp, "out", "f.txt")
	var written int64
	if err := sc.QueryRowContext(context.Background(),
		`SELECT writefile(?, ?)`, path, []byte("payload")).Scan(&written); err != nil {
		t.Fatal(err)
	}
	if written != 7 {
		t.Errorf("written=%d, want 7", written)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "payload" {
		t.Errorf("file=%q, want \"payload\"", got)
	}
}

func TestFsdir_OS(t *testing.T) {
	_, sc := openOS(t)
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "sub", "b.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}

	rows, err := sc.QueryContext(context.Background(),
		`SELECT name FROM fsdir(?) WHERE name != '' ORDER BY name`, tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	wantNames := []string{"a.txt", "sub", filepath.Join("sub", "b.txt")}
	sort.Strings(names)
	sort.Strings(wantNames)
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Errorf("names=%v, want %v", names, wantNames)
	}
}

func TestFsdir_FSDepthCap(t *testing.T) {
	fsys := fstest.MapFS{
		"root.txt":         &fstest.MapFile{Data: []byte("r")},
		"a/level1.txt":     &fstest.MapFile{Data: []byte("a1")},
		"a/b/level2.txt":   &fstest.MapFile{Data: []byte("a2")},
		"a/b/c/level3.txt": &fstest.MapFile{Data: []byte("a3")},
	}
	_, sc := openFS(t, fsys)
	rows, err := sc.QueryContext(context.Background(),
		`SELECT name FROM fsdir(?, ?) WHERE name != '' AND name != '.'`,
		".", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// At max depth=2 we should see root.txt, a, a/b, and a/level1.txt
	// (depths 1, 1, 2, 2) but not level2 or level3.
	for _, n := range names {
		if strings.Contains(n, "level2") || strings.Contains(n, "level3") {
			t.Errorf("depth cap leaked: %s", n)
		}
	}
	if len(names) == 0 {
		t.Errorf("got no entries, want some")
	}
}

func TestFsdir_RequiresPathConstraint(t *testing.T) {
	_, sc := openOS(t)
	_, err := sc.QueryContext(context.Background(),
		`SELECT * FROM fsdir`)
	if err == nil {
		t.Error("fsdir without path: want error, got nil")
	}
}

// countingFS records which files are opened, to tell whether fsdir reads
// file contents nobody asked for.
// It has only Open, so fs.ReadFile and fs.WalkDir must go through it.
type countingFS struct {
	m      fstest.MapFS
	opened map[string]int
}

func (c *countingFS) Open(name string) (fs.File, error) {
	f, err := c.m.Open(name)
	if err == nil {
		if st, serr := f.Stat(); serr == nil && st.Mode().IsRegular() {
			c.opened[name]++
		}
	}
	return f, err
}

// fsdir reads a file's contents only when the data column is asked for.
func TestFsdir_DataReadLazily(t *testing.T) {
	cfs := &countingFS{m: fstest.MapFS{
		"a.txt":     {Data: []byte("alpha")},
		"dir/b.txt": {Data: []byte("beta")},
	}, opened: map[string]int{}}
	db, sc := testhelp.OpenPinned(t, "sqlite", ":memory:")
	_ = db
	testhelp.RegisterOn(t, sc, func(c *sqlite.Conn) error { return fileio.RegisterFS(c, cfs) })
	ctx := context.Background()
	var n int64
	if err := sc.QueryRowContext(ctx, `SELECT count(name) FROM fsdir('.')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 4 || len(cfs.opened) != 0 {
		t.Errorf("listing names: %d rows, opened %v; want 4 rows and no file opened", n, cfs.opened)
	}
	var data []byte
	if err := sc.QueryRowContext(ctx, `SELECT data FROM fsdir('.') WHERE name = 'dir/b.txt'`).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if string(data) != "beta" {
		t.Errorf("data = %q, want beta", data)
	}
}

// Names are relative to the root, so a root of "." keeps the leading dot
// of hidden entries.
func TestFsdir_RelativeNames(t *testing.T) {
	mfs := fstest.MapFS{
		".hidden":     {Data: []byte("h")},
		".gitignore":  {Data: []byte("g")},
		"ab/x":        {Data: []byte("x")},
		"abc/y":       {Data: []byte("y")},
		"plain/.keep": {Data: []byte("k")},
	}
	tmp := t.TempDir()
	for name, f := range mfs {
		p := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, f.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names := func(sc *sql.Conn, root string) []string {
		t.Helper()
		rows, err := sc.QueryContext(context.Background(), `SELECT name FROM fsdir(?)`, root)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, filepath.ToSlash(s))
		}
		sort.Strings(out)
		return out
	}
	_, fsc := openFS(t, mfs)
	want := []string{"", ".gitignore", ".hidden", "ab", "ab/x", "abc", "abc/y", "plain", "plain/.keep"}
	if got := names(fsc, "."); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("fs.FS fsdir('.') = %q, want %q", got, want)
	}
	if got := names(fsc, "ab"); strings.Join(got, ",") != ",x" {
		t.Errorf("fs.FS fsdir('ab') = %q, want [\"\" x]", got)
	}

	_, osc := openOS(t)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()
	if got := names(osc, "."); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("os fsdir('.') = %q, want %q", got, want)
	}
	if got := names(osc, filepath.Join(tmp, "ab")); strings.Join(got, ",") != ",x" {
		t.Errorf("os fsdir(<tmp>/ab) = %q, want [\"\" x]", got)
	}
}

// A root that doesn't exist is an error, not a row naming it.
func TestFsdir_MissingRootErrors(t *testing.T) {
	_, osc := openOS(t)
	_, fsc := openFS(t, fstest.MapFS{"a": {Data: []byte("a")}})
	for name, sc := range map[string]*sql.Conn{"os": osc, "fs": fsc} {
		root := "no/such/dir"
		if name == "os" {
			root = filepath.Join(t.TempDir(), "no", "such")
		}
		var n int64
		err := sc.QueryRowContext(context.Background(), `SELECT count(*) FROM fsdir(?)`, root).Scan(&n)
		if err == nil {
			t.Errorf("%s: fsdir(missing) = %d rows, want an error", name, n)
		}
	}
}

// readfile and lsmode return NULL for NULL, as SQLite's own scalars do;
// lsmode(NULL) used to render mode 0.
func TestFileio_NullInNullOut(t *testing.T) {
	_, osc := openOS(t)
	_, fsc := openFS(t, fstest.MapFS{"a": {Data: []byte("a")}})
	for _, sc := range []*sql.Conn{osc, fsc} {
		for _, q := range []string{`SELECT readfile(NULL)`, `SELECT lsmode(NULL)`} {
			var got any
			if err := sc.QueryRowContext(context.Background(), q).Scan(&got); err != nil {
				t.Errorf("%s: %v", q, err)
				continue
			}
			if got != nil {
				t.Errorf("%s = %v, want NULL", q, got)
			}
		}
	}
}
