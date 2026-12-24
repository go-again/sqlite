package sqlitex

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Migration is one schema-migration step parsed from a `.sql` file.
type Migration struct {
	Version int    // numeric prefix of the filename (e.g. 0003_… → 3)
	Name    string // the description after the prefix (e.g. "add_index")
	SQL     string // file contents (may contain multiple statements)
}

// LoadMigrations reads every `*.sql` file in fsys (recursively), parsing each
// filename of the form "NNNN_description.sql" into a [Migration]. Versions
// start at 1. Results are sorted ascending by version. It errors on a
// non-numeric or zero prefix or a duplicate version.
func LoadMigrations(fsys fs.FS) ([]Migration, error) {
	var migs []Migration
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".sql") {
			return nil
		}
		version, name, perr := parseMigrationName(path.Base(p))
		if perr != nil {
			return fmt.Errorf("sqlitex: migration %q: %w", p, perr)
		}
		body, rerr := fs.ReadFile(fsys, p)
		if rerr != nil {
			return rerr
		}
		migs = append(migs, Migration{Version: version, Name: name, SQL: string(body)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(migs, func(i, j int) bool { return migs[i].Version < migs[j].Version })
	for i := 1; i < len(migs); i++ {
		if migs[i].Version == migs[i-1].Version {
			return nil, fmt.Errorf("sqlitex: duplicate migration version %d (%q and %q)",
				migs[i].Version, migs[i-1].Name, migs[i].Name)
		}
	}
	return migs, nil
}

// parseMigrationName splits "0003_add_index.sql" into (3, "add_index").
func parseMigrationName(base string) (version int, name string, err error) {
	stem := strings.TrimSuffix(base, ".sql")
	digits := stem
	if d, n, ok := strings.Cut(stem, "_"); ok {
		digits, name = d, n
	}
	if digits == "" {
		return 0, "", fmt.Errorf("missing numeric version prefix")
	}
	// Require a strictly-digit prefix: strconv.Atoi would otherwise accept a
	// leading '+'/'-', so "-5_x.sql" / "+5_x.sql" would parse to a negative or
	// aliased version that silently mis-sorts or gets skipped.
	if digits[0] < '0' || digits[0] > '9' {
		return 0, "", fmt.Errorf("non-numeric version prefix %q", digits)
	}
	version, err = strconv.Atoi(digits)
	if err != nil {
		return 0, "", fmt.Errorf("invalid version prefix %q: %w", digits, err)
	}
	// A fresh database's user_version is 0, which Migrate reads as "version 0
	// applied", so a 0000_ migration would be skipped without a word.
	if version == 0 {
		return 0, "", fmt.Errorf("version prefix %q is 0; versions start at 1", digits)
	}
	// Bound to user_version's 32-bit signed range so the parsed version equals
	// what PRAGMA user_version persists — a truncated round-trip would make
	// Migrate re-apply the migration on every run.
	if version > math.MaxInt32 {
		return 0, "", fmt.Errorf("version prefix %q exceeds the 32-bit user_version range", digits)
	}
	return version, name, nil
}

// Migrate applies every migration in fsys whose version exceeds the database's
// current PRAGMA user_version, in ascending order, each in its own
// transaction, bumping user_version as it goes. It is idempotent: re-running
// applies nothing once the database is up to date. Returns the number of
// migrations applied.
//
// Migration files are named "NNNN_description.sql", with versions starting at
// 1 (see [LoadMigrations]).
func Migrate(ctx context.Context, db *sql.DB, fsys fs.FS) (applied int, err error) {
	migs, err := LoadMigrations(fsys)
	if err != nil {
		return 0, err
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	var current int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return 0, fmt.Errorf("sqlitex: read user_version: %w", err)
	}

	for _, m := range migs {
		if m.Version <= current {
			continue
		}
		if err := applyMigration(ctx, conn, m); err != nil {
			return applied, fmt.Errorf("sqlitex: migration %d (%s): %w", m.Version, m.Name, err)
		}
		applied++
	}
	return applied, nil
}

// applyMigration runs m and its user_version bump in one transaction. The
// transaction ends (see endTransaction) even when ctx is canceled mid-way, so
// a half-applied migration is never left open on the connection that Migrate
// returns to the pool.
func applyMigration(ctx context.Context, conn *sql.Conn, m Migration) (err error) {
	if _, err = conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	defer func() {
		err = endTransaction(ctx, conn, recover(), err)
	}()
	if _, err = conn.ExecContext(ctx, m.SQL); err != nil {
		return err
	}
	// PRAGMA does not accept bind parameters; m.Version is a validated int.
	_, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.Version))
	return err
}
