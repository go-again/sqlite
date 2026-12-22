package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestPageSizeRunsBeforeHeaderWriters: page_size runs ahead of the pragmas
// that sort before it and write the header, so a new database takes it.
func TestPageSizeRunsBeforeHeaderWriters(t *testing.T) {
	for _, p := range []string{"application_id(7)", "auto_vacuum(full)", "encoding('UTF-8')", "journal_mode(wal)"} {
		t.Run(p, func(t *testing.T) {
			dsn := "file:" + filepath.Join(t.TempDir(), "x.db") + "?_pragma=page_size(16384)&_pragma=" + p + "&_pragma=busy_timeout(10)"
			db, err := sql.Open(DriverName, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var n int
			if err := db.QueryRowContext(context.Background(), "PRAGMA page_size").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 16384 {
				t.Fatalf("page_size = %d, want 16384 (it ran after %s wrote the header)", n, p)
			}
		})
	}
}

// TestAutoVacuumRunsBeforeHeaderWriters: auto_vacuum, like page_size, only
// takes hold before the header is written, and application_id sorts before it.
func TestAutoVacuumRunsBeforeHeaderWriters(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "x.db") + "?_pragma=application_id(7)&_pragma=auto_vacuum(full)"
	db, err := sql.Open(DriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var av, id int
	if err := db.QueryRowContext(context.Background(), "PRAGMA auto_vacuum").Scan(&av); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(context.Background(), "PRAGMA application_id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if av != 1 || id != 7 {
		t.Fatalf("auto_vacuum = %d, application_id = %d, want 1 and 7", av, id)
	}
}
