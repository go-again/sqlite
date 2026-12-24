package sqlite

import "errors"

var (
	ErrConstraintsNotImplemented = errors.New("constraints not implemented on sqlite, consider using DisableForeignKeyConstraintWhenMigrating, more details https://github.com/go-gorm/gorm/wiki/GORM-V2-Release-Note-Draft#all-new-migrator")

	// ErrRebuildInTransaction is returned by a Migrator method that rebuilds
	// a table (AlterColumn, CreateConstraint, DropConstraint, and AutoMigrate
	// through them) when it runs inside a transaction with foreign keys on and
	// another table, or the table itself, references the table. SQLite
	// ignores PRAGMA foreign_keys inside a transaction, and with enforcement
	// on, dropping the old copy of the table deletes the referencing rows
	// through ON DELETE CASCADE, or fails. Run the migration outside the
	// transaction, or turn foreign keys off before beginning it.
	ErrRebuildInTransaction = errors.New("sqlitegorm: cannot rebuild a referenced table inside a transaction while foreign keys are on")
)
