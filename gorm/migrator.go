package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/migrator"
	"gorm.io/gorm/schema"
)

type Migrator struct {
	migrator.Migrator
}

// RunWithoutForeignKey runs fc with foreign-key enforcement off, on a single
// connection that fc receives as tx: the caller's transaction or pinned
// connection if it has one, otherwise one taken from the pool for the call.
// Run every statement through tx; the pool may hand any other connection out
// with enforcement still on. Enforcement is restored when fc returns, even if
// the context was canceled meanwhile; a pooled connection on which the restore
// fails is discarded rather than returned to the pool.
//
// SQLite ignores PRAGMA foreign_keys inside a transaction, so when the
// connection is already in one, enforcement stays as it was.
func (m Migrator) RunWithoutForeignKey(fc func(tx *gorm.DB) error) error {
	return m.withConnSettings(false, func(tx *gorm.DB, _ connSettings) error { return fc(tx) })
}

// onOneConnection runs fc on a single connection: the caller's transaction or
// pinned connection if it has one, otherwise one taken from the pool for the
// call, so a PRAGMA fc sets applies to every statement fc runs. conn is the
// connection taken from the pool, nil when it is the caller's.
func (m Migrator) onOneConnection(fc func(tx *gorm.DB, conn *sql.Conn) error) error {
	pool := m.DB.ConnPool
	if m.DB.Statement != nil && m.DB.Statement.ConnPool != nil {
		pool = m.DB.Statement.ConnPool
	}
	switch pool.(type) {
	case gorm.TxCommitter, *sql.Conn:
		return fc(m.DB.Session(&gorm.Session{}), nil)
	}
	sqlDB, err := m.DB.DB()
	if err != nil {
		// A ConnPool of the caller's own, which gorm cannot take a single
		// connection from.
		return fc(m.DB.Session(&gorm.Session{}), nil)
	}
	ctx := m.DB.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// A Session with its own Context gets its own Statement, so pointing it
	// at conn leaves m.DB alone.
	tx := m.DB.Session(&gorm.Session{Context: ctx})
	tx.Statement.ConnPool = conn
	return fc(tx.Session(&gorm.Session{}), conn)
}

// connSettings reports how withConnSettings left the connection: fkWasOn
// whether foreign-key enforcement was on, fkOff whether it is off while fc
// runs. fkOff is false only when enforcement was on and the connection is
// inside a transaction, where SQLite ignores the PRAGMA.
type connSettings struct {
	fkWasOn, fkOff bool
}

// withConnSettings runs fc on one connection (see onOneConnection) with
// foreign-key enforcement off and, if legacyAlter is set, legacy_alter_table
// on, and puts both back afterwards. The restores ignore the context's
// cancellation, since both settings outlive the call on a pooled connection;
// a pooled connection on which a restore fails anyway is discarded.
func (m Migrator) withConnSettings(legacyAlter bool, fc func(tx *gorm.DB, s connSettings) error) error {
	return m.onOneConnection(func(tx *gorm.DB, conn *sql.Conn) (err error) {
		var restores []string
		defer func() {
			if len(restores) == 0 {
				return
			}
			keep := tx.Session(&gorm.Session{Context: context.WithoutCancel(tx.Statement.Context)})
			var rerr error
			for _, q := range restores {
				if e := keep.Exec(q).Error; e != nil {
					rerr = errors.Join(rerr, fmt.Errorf("sqlitegorm: %s: %w", q, e))
				}
			}
			if rerr != nil {
				if conn != nil {
					_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				}
				err = errors.Join(err, rerr)
			}
		}()

		var s connSettings
		on, err := pragmaInt(tx, "foreign_keys")
		if err != nil {
			return err
		}
		s.fkWasOn, s.fkOff = on != 0, on == 0
		if s.fkWasOn {
			restores = append(restores, "PRAGMA foreign_keys = ON")
			if err := tx.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
				return err
			}
			still, err := pragmaInt(tx, "foreign_keys")
			if err != nil {
				return err
			}
			s.fkOff = still == 0
		}
		if legacyAlter {
			legacy, err := pragmaInt(tx, "legacy_alter_table")
			if err != nil {
				return err
			}
			if legacy == 0 {
				restores = append(restores, "PRAGMA legacy_alter_table = OFF")
				if err := tx.Exec("PRAGMA legacy_alter_table = ON").Error; err != nil {
					return err
				}
			}
		}
		return fc(tx, s)
	})
}

func pragmaInt(tx *gorm.DB, name string) (int, error) {
	var v int
	if err := tx.Raw("PRAGMA " + name).Row().Scan(&v); err != nil {
		return 0, fmt.Errorf("sqlitegorm: read PRAGMA %s: %w", name, err)
	}
	return v, nil
}

func (m Migrator) HasTable(value any) bool {
	var count int
	m.Migrator.RunWithValue(value, func(stmt *gorm.Statement) error {
		return m.DB.Raw("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", stmt.Table).Row().Scan(&count)
	})
	return count > 0
}

// DropTableHook is implemented by gorm plugins that own a sidecar
// table or set of triggers tied to a gorm-managed source table. Our
// Migrator's DropTable iterates db.Config.Plugins and calls
// DropTableHook on each implementer BEFORE issuing the source DROP,
// so the cascade is transparent to the user. A plugin that maintains
// sidecar tables or triggers tied to the source table implements this
// to clean them up under `db.Migrator().DropTable(&Model{})`.
type DropTableHook interface {
	DropTableHook(db *gorm.DB, model any) error
}

// DropTable drops the tables in dependency order with foreign-key enforcement
// off (see [Migrator.RunWithoutForeignKey]), so dropping a parent does not
// cascade into the rows of a child that stays. Inside a transaction SQLite
// cannot turn enforcement off: there a DROP of a parent with foreign keys on
// is SQLite's implicit DELETE, which runs the children's ON DELETE actions.
func (m Migrator) DropTable(values ...any) error {
	return m.RunWithoutForeignKey(func(tx *gorm.DB) error {
		values = m.ReorderModels(values, false)

		// Invoke per-plugin DropTableHook implementations FIRST so
		// sidecars / triggers are torn down before the source table.
		// Order: same as values; hooks run for each model in turn so
		// each plugin can read schema metadata while the source still
		// exists.
		for _, v := range values {
			for _, plugin := range m.DB.Config.Plugins {
				if hook, ok := plugin.(DropTableHook); ok {
					if err := hook.DropTableHook(tx, v); err != nil {
						return err
					}
				}
			}
		}

		for i := len(values) - 1; i >= 0; i-- {
			if err := m.RunWithValue(values[i], func(stmt *gorm.Statement) error {
				return tx.Exec("DROP TABLE IF EXISTS ?", clause.Table{Name: stmt.Table}).Error
			}); err != nil {
				return err
			}
		}

		return nil
	})
}

func (m Migrator) GetTables() (tableList []string, err error) {
	return tableList, m.DB.Raw("SELECT name FROM sqlite_master where type=?", "table").Scan(&tableList).Error
}

// HasColumn reports whether the table has a column of that name, generated
// columns included. Names compare case-insensitively, as SQLite does.
func (m Migrator) HasColumn(value any, name string) bool {
	var count int
	m.Migrator.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(name); field != nil {
				name = field.DBName
			}
		}

		if name != "" {
			m.DB.Raw(
				"SELECT count(*) FROM pragma_table_xinfo(?) WHERE name = ? COLLATE NOCASE",
				stmt.Table, name,
			).Row().Scan(&count)
		}
		return nil
	})
	return count > 0
}

// AlterColumn rebuilds the table with the column redefined from the model's
// field (see recreateTable). It needs a model: a bare table name has no field
// to take the new definition from.
func (m Migrator) AlterColumn(value any, name string) error {
	return m.recreateTable(value, nil, func(ddl *ddl, stmt *gorm.Statement) (*ddl, []any, error) {
		if stmt.Schema == nil {
			return nil, nil, fmt.Errorf("failed to alter column %v of table %v: a model is required", name, stmt.Table)
		}
		field := stmt.Schema.LookUpField(name)
		if field == nil {
			return nil, nil, fmt.Errorf("failed to alter field with name %v", name)
		}
		for i, f := range ddl.fields {
			if matches := columnRegexp.FindStringSubmatch(f); len(matches) > 1 && strings.EqualFold(matches[1], field.DBName) {
				ddl.fields[i] = fmt.Sprintf("`%v` ?", field.DBName)
				sqlArgs := []any{m.FullDataTypeOf(field)}
				// table created by old version might look like `CREATE TABLE ? (? varchar(10) UNIQUE)`.
				// FullDataTypeOf doesn't contain UNIQUE, so we need to add unique constraint.
				if strings.Contains(strings.ToUpper(matches[3]), " UNIQUE") {
					uniName := m.DB.NamingStrategy.UniqueName(stmt.Table, field.DBName)
					uni, _ := m.GuessConstraintInterfaceAndTable(stmt, uniName)
					if uni != nil {
						uniSQL, uniArgs := uni.Build()
						ddl.addConstraint(uniName, uniSQL)
						sqlArgs = append(sqlArgs, uniArgs...)
					}
				}
				return ddl, sqlArgs, nil
			}
		}
		return nil, nil, fmt.Errorf("failed to alter column %v: not found in the DDL of table %v", field.DBName, stmt.Table)
	})
}

// ColumnTypes return columnTypes []gorm.ColumnType and execErr error
func (m Migrator) ColumnTypes(value any) ([]gorm.ColumnType, error) {
	columnTypes := make([]gorm.ColumnType, 0)
	execErr := m.RunWithValue(value, func(stmt *gorm.Statement) (err error) {
		var (
			sqls   []string
			sqlDDL *ddl
		)

		if err := m.DB.Raw("SELECT sql FROM sqlite_master WHERE type IN ? AND tbl_name = ? AND sql IS NOT NULL order by type = ? desc", []string{"table", "index"}, stmt.Table, "table").Scan(&sqls).Error; err != nil {
			return err
		}

		if sqlDDL, err = parseDDL(sqls...); err != nil {
			return err
		}

		rows, err := m.DB.Session(&gorm.Session{}).Table(stmt.Table).Limit(1).Rows()
		if err != nil {
			return err
		}
		// Run the rows.Close() AND only let it set err when the
		// primary path returned nil. The previous form (`err =
		// rows.Close()`) clobbered a real ColumnTypes failure with
		// a happy Close return — silent error swallow.
		defer func() {
			if cerr := rows.Close(); err == nil {
				err = cerr
			}
		}()

		var rawColumnTypes []*sql.ColumnType
		rawColumnTypes, err = rows.ColumnTypes()
		if err != nil {
			return err
		}

		for _, c := range rawColumnTypes {
			columnType := migrator.ColumnType{SQLColumnType: c}
			for _, column := range sqlDDL.columns {
				if column.NameValue.String == c.Name() {
					column.SQLColumnType = c
					columnType = column
					break
				}
			}
			columnTypes = append(columnTypes, columnType)
		}

		return err
	})

	return columnTypes, execErr
}

// DropColumn drops the column with SQLite's own ALTER TABLE DROP COLUMN, which
// keeps the table's rows, indexes, triggers and options as they are. The
// indexes the column is part of are dropped with it. SQLite refuses the drop,
// with an error naming the reason, when the column is a primary key, has a
// UNIQUE constraint, or is used by a foreign key, a CHECK constraint, a
// generated column, an expression or partial index, a trigger or a view.
func (m Migrator) DropColumn(value any, name string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if field := stmt.Schema.LookUpField(name); field != nil {
				name = field.DBName
			}
		}

		return m.DB.Transaction(func(tx *gorm.DB) error {
			var indexes []string
			if err := tx.Raw(
				"SELECT DISTINCT il.name FROM pragma_index_list(?) il, pragma_index_xinfo(il.name) ix WHERE il.origin = 'c' AND ix.name = ? COLLATE NOCASE",
				stmt.Table, name,
			).Scan(&indexes).Error; err != nil {
				return err
			}
			for _, idx := range indexes {
				if err := tx.Exec("DROP INDEX ?", clause.Column{Name: idx}).Error; err != nil {
					return err
				}
			}
			return tx.Exec("ALTER TABLE ? DROP COLUMN ?", clause.Table{Name: stmt.Table}, clause.Column{Name: name}).Error
		})
	})
}

func (m Migrator) CreateConstraint(value any, name string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)

		return m.recreateTable(value, &table,
			func(ddl *ddl, stmt *gorm.Statement) (*ddl, []any, error) {
				var (
					constraintName   string
					constraintSql    string
					constraintValues []any
				)

				if constraint != nil {
					constraintName = constraint.GetName()
					constraintSql, constraintValues = constraint.Build()
				} else {
					return nil, nil, nil
				}

				ddl.addConstraint(constraintName, constraintSql)
				return ddl, constraintValues, nil
			})
	})
}

func (m Migrator) DropConstraint(value any, name string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)
		if constraint != nil {
			name = constraint.GetName()
		}

		return m.recreateTable(value, &table,
			func(ddl *ddl, stmt *gorm.Statement) (*ddl, []any, error) {
				ddl.removeConstraint(name)
				return ddl, nil, nil
			})
	})
}

// HasConstraint reports whether the table's DDL declares a constraint of that
// name.
func (m Migrator) HasConstraint(value any, name string) bool {
	var has bool
	m.RunWithValue(value, func(stmt *gorm.Statement) error {
		constraint, table := m.GuessConstraintInterfaceAndTable(stmt, name)
		if constraint != nil {
			name = constraint.GetName()
		}

		// A missing table or a DDL this parser cannot read means "no such
		// constraint": the result is a plain bool.
		rawDDL, err := getRawDDL(m.DB, table)
		if err != nil {
			return nil
		}
		parsed, err := parseDDL(rawDDL)
		if err != nil {
			return nil
		}
		has = parsed.hasConstraint(name)
		return nil
	})
	return has
}

func (m Migrator) CurrentDatabase() (name string) {
	var null any
	m.DB.Raw("PRAGMA database_list").Row().Scan(&null, &name, &null)
	return
}

func (m Migrator) BuildIndexOptions(opts []schema.IndexOption, stmt *gorm.Statement) (results []any) {
	for _, opt := range opts {
		str := stmt.Quote(opt.DBName)
		if opt.Expression != "" {
			str = opt.Expression
		}

		if opt.Collate != "" {
			str += " COLLATE " + opt.Collate
		}

		if opt.Sort != "" {
			str += " " + opt.Sort
		}
		results = append(results, clause.Expr{SQL: str})
	}
	return
}

func (m Migrator) CreateIndex(value any, name string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				opts := m.BuildIndexOptions(idx.Fields, stmt)
				values := []any{clause.Column{Name: idx.Name}, clause.Table{Name: stmt.Table}, opts}

				createIndexSQL := "CREATE "
				if idx.Class != "" {
					createIndexSQL += idx.Class + " "
				}
				createIndexSQL += "INDEX ?"

				if idx.Type != "" {
					createIndexSQL += " USING " + idx.Type
				}
				createIndexSQL += " ON ??"

				if idx.Where != "" {
					createIndexSQL += " WHERE " + idx.Where
				}

				return m.DB.Exec(createIndexSQL, values...).Error
			}
		}
		return fmt.Errorf("failed to create index with name %v", name)
	})
}

func (m Migrator) HasIndex(value any, name string) bool {
	var count int
	m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				name = idx.Name
			}
		}

		if name != "" {
			m.DB.Raw(
				"SELECT count(*) FROM sqlite_master WHERE type = ? AND tbl_name = ? AND name = ?", "index", stmt.Table, name,
			).Row().Scan(&count)
		}
		return nil
	})
	return count > 0
}

func (m Migrator) RenameIndex(value any, oldName, newName string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		var sql string
		m.DB.Raw("SELECT sql FROM sqlite_master WHERE type = ? AND tbl_name = ? AND name = ?", "index", stmt.Table, oldName).Row().Scan(&sql)
		if sql != "" {
			if err := m.DropIndex(value, oldName); err != nil {
				return err
			}
			return m.DB.Exec(strings.Replace(sql, oldName, newName, 1)).Error
		}
		return fmt.Errorf("failed to find index with name %v", oldName)
	})
}

func (m Migrator) DropIndex(value any, name string) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		if stmt.Schema != nil {
			if idx := stmt.Schema.LookIndex(name); idx != nil {
				name = idx.Name
			}
		}

		return m.DB.Exec("DROP INDEX ?", clause.Column{Name: name}).Error
	})
}

type Index struct {
	Seq     int
	Name    string
	Unique  bool
	Origin  string
	Partial bool
}

// GetIndexes return Indexes []gorm.Index and execErr error,
// See the [doc]
//
// [doc]: https://www.sqlite.org/pragma.html#pragma_index_list
func (m Migrator) GetIndexes(value any) ([]gorm.Index, error) {
	indexes := make([]gorm.Index, 0)
	err := m.RunWithValue(value, func(stmt *gorm.Statement) error {
		rst := make([]*Index, 0)
		if err := m.DB.Raw("SELECT * FROM PRAGMA_index_list(?)", stmt.Table).Scan(&rst).Error; err != nil { // alias `PRAGMA index_list(?)`
			return err
		}
		for _, index := range rst {
			if index.Origin == "u" { // skip the index was created by a UNIQUE constraint
				continue
			}
			var columns []string
			if err := m.DB.Raw("SELECT name FROM PRAGMA_index_info(?)", index.Name).Scan(&columns).Error; err != nil { // alias `PRAGMA index_info(?)`
				return err
			}
			indexes = append(indexes, &migrator.Index{
				TableName:       stmt.Table,
				NameValue:       index.Name,
				ColumnList:      columns,
				PrimaryKeyValue: sql.NullBool{Bool: index.Origin == "pk", Valid: true}, // The exceptions are INTEGER PRIMARY KEY
				UniqueValue:     sql.NullBool{Bool: index.Unique, Valid: true},
			})
		}
		return nil
	})
	return indexes, err
}

// getRawDDL returns the CREATE TABLE statement SQLite stored for table.
func getRawDDL(tx *gorm.DB, table string) (string, error) {
	var createSQL string
	err := tx.Raw("SELECT sql FROM sqlite_master WHERE type = ? AND tbl_name = ? AND name = ?", "table", table, table).Row().Scan(&createSQL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if createSQL == "" {
		return "", fmt.Errorf("failed to get DDL of table %q: table not found", table)
	}
	return createSQL, nil
}

// recreateTable changes a table the way SQLite's ALTER TABLE cannot, by
// SQLite's documented procedure: create the new definition under a temporary
// name, copy the rows across, drop the old table, rename the new one into
// place, and recreate the old table's indexes and triggers. It runs in one
// transaction (a savepoint inside the caller's), on one connection.
//
// Foreign-key enforcement is turned off for the rebuild, since the DROP of the
// old table is otherwise an implicit DELETE that cascades into the tables that
// reference it, and PRAGMA foreign_key_check confirms afterwards that the
// rebuilt table and the tables that reference it still hold. Inside a
// transaction SQLite ignores the PRAGMA, so there a rebuild of a table that
// another table (or the table itself) references fails with
// [ErrRebuildInTransaction] rather than lose rows.
//
// The copy list is every ordinary column the old and new tables share, taken
// from PRAGMA table_xinfo, so a column the DDL parser cannot name still keeps
// its data. The rename runs with legacy_alter_table on, so views that read the
// table are left as they are and read the new table once the rebuild commits.
// Both settings are put back afterwards.
func (m Migrator) recreateTable(
	value any, tablePtr *string,
	getCreateSQL func(ddl *ddl, stmt *gorm.Statement) (sql *ddl, sqlArgs []any, err error),
) error {
	return m.RunWithValue(value, func(stmt *gorm.Statement) error {
		table := stmt.Table
		if tablePtr != nil {
			table = *tablePtr
		}

		return m.withConnSettings(true, func(db *gorm.DB, cs connSettings) error {
			rawDDL, err := getRawDDL(db, table)
			if err != nil {
				return err
			}

			originDDL, err := parseDDL(rawDDL)
			if err != nil {
				return err
			}

			createDDL, sqlArgs, err := getCreateSQL(originDDL.clone(), stmt)
			if err != nil {
				return err
			}
			if createDDL == nil {
				return nil
			}

			if !cs.fkOff {
				referenced, err := referencingTables(db, table)
				if err != nil {
					return err
				}
				if len(referenced) > 0 {
					return fmt.Errorf("%w: table %q is referenced by %s", ErrRebuildInTransaction, table, strings.Join(referenced, ", "))
				}
			}

			newTableName := table + "__temp"
			createDDL.setTableName(newTableName)
			createSQL := createDDL.compile()

			return db.Transaction(func(tx *gorm.DB) error {
				return rebuild(tx, table, newTableName, createSQL, sqlArgs, cs.fkWasOn)
			})
		})
	})
}

// rebuild is the body of recreateTable's transaction.
func rebuild(tx *gorm.DB, table, newTable, createSQL string, sqlArgs []any, checkForeignKeys bool) error {
	// The old table's indexes and triggers go with it; keep their DDL to
	// recreate them on the new table, indexes first.
	var aux []string
	if err := tx.Raw(
		"SELECT sql FROM sqlite_master WHERE tbl_name = ? AND type IN ('index', 'trigger') AND sql IS NOT NULL ORDER BY type = 'trigger', rowid",
		table,
	).Scan(&aux).Error; err != nil {
		return err
	}

	if err := tx.Exec(createSQL, sqlArgs...).Error; err != nil {
		return err
	}

	columns, err := sharedColumns(tx, table, newTable)
	if err != nil {
		return err
	}
	if len(columns) > 0 {
		list := strings.Join(columns, ",")
		if err := tx.Exec(fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM %s", quoteIdent(newTable), list, list, quoteIdent(table))).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("DROP TABLE " + quoteIdent(table)).Error; err != nil {
		return err
	}

	// The connection has legacy_alter_table on (see recreateTable): with it
	// off, RENAME re-checks every view and trigger in the schema, and one
	// that reads the dropped table fails it. legacy mode renames the table
	// alone; those views read the new table once it has the old name.
	if err := tx.Exec(fmt.Sprintf("ALTER TABLE %s RENAME TO %s", quoteIdent(newTable), quoteIdent(table))).Error; err != nil {
		return err
	}

	for _, ddl := range aux {
		if err := tx.Exec(ddl).Error; err != nil {
			return fmt.Errorf("sqlitegorm: recreate %q after rebuilding table %q: %w", ddl, table, err)
		}
	}

	if checkForeignKeys {
		return checkForeignKeysOf(tx, table)
	}
	return nil
}

// sharedColumns returns the quoted names of the ordinary (not generated)
// columns that tables from and to share, in from's order. Names compare the way
// SQLite compares them: ASCII letters case-insensitively.
func sharedColumns(tx *gorm.DB, from, to string) ([]string, error) {
	const q = "SELECT name FROM pragma_table_xinfo(?) WHERE hidden = 0 ORDER BY cid"
	var src, dst []string
	if err := tx.Raw(q, from).Scan(&src).Error; err != nil {
		return nil, err
	}
	if err := tx.Raw(q, to).Scan(&dst).Error; err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(dst))
	for _, c := range dst {
		keep[asciiLower(c)] = true
	}
	var out []string
	for _, c := range src {
		if keep[asciiLower(c)] {
			out = append(out, quoteIdent(c))
		}
	}
	return out, nil
}

// referencingTables returns the tables with a foreign key into table, table
// itself included when it references itself.
func referencingTables(tx *gorm.DB, table string) ([]string, error) {
	var names []string
	err := tx.Raw(
		`SELECT DISTINCT m.name FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type = 'table' AND f."table" = ? COLLATE NOCASE ORDER BY m.name`,
		table,
	).Scan(&names).Error
	return names, err
}

// checkForeignKeysOf runs PRAGMA foreign_key_check over table and the tables
// that reference it, and fails if any row is left without its parent.
func checkForeignKeysOf(tx *gorm.DB, table string) error {
	children, err := referencingTables(tx, table)
	if err != nil {
		return err
	}
	for _, t := range append([]string{table}, children...) {
		var n int64
		if err := tx.Raw("SELECT count(*) FROM pragma_foreign_key_check(?)", t).Row().Scan(&n); err != nil {
			return fmt.Errorf("sqlitegorm: foreign_key_check after rebuilding table %q: %w", table, err)
		}
		if n > 0 {
			return fmt.Errorf("sqlitegorm: rebuilding table %q would leave %d row(s) of table %q violating a foreign key", table, n, t)
		}
	}
	return nil
}

// quoteIdent quotes s as an SQL identifier.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// asciiLower folds ASCII letters only, the way SQLite compares identifiers.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
