package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// openFileFK opens a file-backed pool (several connections, so a PRAGMA that
// lands on one connection is not seen by the next) with foreign keys enforced,
// the way RecommendedPragmas leaves them.
func openFileFK(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "rebuild.db") + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("gorm.Open: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, _ := db.DB(); sqlDB != nil {
			sqlDB.Close()
		}
	})
	return db
}

func mustExec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...).Error; err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func countRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.Table(table).Count(&n).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

type fkCustomer struct {
	ID   uint
	Name string
}

func (fkCustomer) TableName() string { return "customers" }

type fkOrder struct {
	ID    uint
	Note  string
	Extra string
}

func (fkOrder) TableName() string { return "orders" }

// fkOrderV2 is fkOrder after it gains a belongs-to relation: AutoMigrate adds
// the column, then CreateConstraint rebuilds orders to add the foreign key.
type fkOrderV2 struct {
	ID         uint
	Note       string
	Extra      string
	CustomerID *uint
	Customer   *fkCustomer
}

func (fkOrderV2) TableName() string { return "orders" }

// seedOrdersWithItems creates orders and an items table whose rows cascade on
// the delete of their order, with one order and one item.
func seedOrdersWithItems(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&fkCustomer{}, &fkOrder{}); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	mustExec(t, db, "CREATE TABLE items (id INTEGER PRIMARY KEY, order_id INTEGER NOT NULL REFERENCES orders(id) ON DELETE CASCADE)")
	mustExec(t, db, "INSERT INTO orders (id, note, extra) VALUES (1, 'n', 'e')")
	mustExec(t, db, "INSERT INTO items (id, order_id) VALUES (1, 1)")
}

// A rebuild of a parent table must not delete its children through ON DELETE
// CASCADE: the DROP TABLE of the old copy is an implicit DELETE when foreign
// keys are on.
func TestRebuild_ForeignKeyCascadeKeepsChildren(t *testing.T) {
	t.Run("AutoMigrateAddsConstraint", func(t *testing.T) {
		db := openFileFK(t)
		seedOrdersWithItems(t, db)
		if err := db.AutoMigrate(&fkOrderV2{}); err != nil {
			t.Fatalf("AutoMigrate V2: %v", err)
		}
		if !db.Migrator().HasConstraint(&fkOrderV2{}, "Customer") {
			t.Fatal("the foreign key was not added")
		}
		if n := countRows(t, db, "items"); n != 1 {
			t.Fatalf("items = %d after AutoMigrate, want 1", n)
		}
	})
	t.Run("DropColumn", func(t *testing.T) {
		db := openFileFK(t)
		seedOrdersWithItems(t, db)
		if err := db.Migrator().DropColumn(&fkOrder{}, "Extra"); err != nil {
			t.Fatalf("DropColumn: %v", err)
		}
		if n := countRows(t, db, "items"); n != 1 {
			t.Fatalf("items = %d after DropColumn, want 1", n)
		}
	})
	t.Run("AlterColumn", func(t *testing.T) {
		db := openFileFK(t)
		seedOrdersWithItems(t, db)
		if err := db.Migrator().AlterColumn(&fkOrder{}, "Note"); err != nil {
			t.Fatalf("AlterColumn: %v", err)
		}
		if n := countRows(t, db, "items"); n != 1 {
			t.Fatalf("items = %d after AlterColumn, want 1", n)
		}
	})
	t.Run("AlterColumnInTransactionRefused", func(t *testing.T) {
		db := openFileFK(t)
		seedOrdersWithItems(t, db)
		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Migrator().AlterColumn(&fkOrder{}, "Note")
		})
		if err == nil {
			t.Fatal("AlterColumn of a referenced table inside a transaction with foreign keys on succeeded; want an error")
		}
		if n := countRows(t, db, "items"); n != 1 {
			t.Fatalf("items = %d after the refused AlterColumn, want 1", n)
		}
	})
	t.Run("AlterColumnInTransactionUnreferenced", func(t *testing.T) {
		db := openFileFK(t)
		seedOrdersWithItems(t, db)
		// customers has no children yet, so its rebuild cannot cascade.
		mustExec(t, db, "INSERT INTO customers (id, name) VALUES (1, 'c')")
		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Migrator().AlterColumn(&fkCustomer{}, "Name")
		})
		if err != nil {
			t.Fatalf("AlterColumn of an unreferenced table in a transaction: %v", err)
		}
		if n := countRows(t, db, "customers"); n != 1 {
			t.Fatalf("customers = %d, want 1", n)
		}
	})
}

// The rebuild turns foreign keys off on its own connection only, and back on.
func TestRebuild_ForeignKeysRestored(t *testing.T) {
	db := openFileFK(t)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	seedOrdersWithItems(t, db)
	if err := db.Migrator().AlterColumn(&fkOrder{}, "Note"); err != nil {
		t.Fatalf("AlterColumn: %v", err)
	}
	var on int
	if err := db.Raw("PRAGMA foreign_keys").Scan(&on).Error; err != nil {
		t.Fatal(err)
	}
	if on != 1 {
		t.Fatalf("foreign_keys = %d after the rebuild, want 1", on)
	}
	var legacy int
	if err := db.Raw("PRAGMA legacy_alter_table").Scan(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	if legacy != 0 {
		t.Fatalf("legacy_alter_table = %d after the rebuild, want 0", legacy)
	}
}

// A rebuild that would leave a foreign key violated is rolled back.
func TestRebuild_ForeignKeyCheckRollsBack(t *testing.T) {
	db := openFileFK(t)
	if err := db.AutoMigrate(&fkCustomer{}, &fkOrder{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().AddColumn(&fkOrderV2{}, "CustomerID"); err != nil {
		t.Fatal(err)
	}
	// An order pointing at a customer that does not exist.
	mustExec(t, db, "INSERT INTO orders (id, note, extra, customer_id) VALUES (1, 'n', 'e', 42)")
	err := db.Migrator().CreateConstraint(&fkOrderV2{}, "Customer")
	if err == nil {
		t.Fatal("CreateConstraint over a violating row succeeded; want an error")
	}
	if db.Migrator().HasConstraint(&fkOrderV2{}, "Customer") {
		t.Fatal("the failed rebuild left the constraint in place")
	}
	if n := countRows(t, db, "orders"); n != 1 {
		t.Fatalf("orders = %d after the rolled-back rebuild, want 1", n)
	}
}

type wideName struct {
	ID    uint
	Title string `gorm:"column:名前"`
	Old   string
	Qty   int
}

func (wideName) TableName() string { return "wide" }

// The rebuild's copy list must carry every column, whatever its name.
func TestRebuild_NonASCIIColumnKeepsData(t *testing.T) {
	db := openFileFK(t)
	if err := db.AutoMigrate(&wideName{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&wideName{Title: "hello", Old: "x", Qty: 3}).Error; err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"AlterColumn Qty", func() error { return db.Migrator().AlterColumn(&wideName{}, "Qty") }},
		{"AlterColumn 名前", func() error { return db.Migrator().AlterColumn(&wideName{}, "Title") }},
		{"DropColumn Old", func() error { return db.Migrator().DropColumn(&wideName{}, "Old") }},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var got *string
		if err := db.Raw(`SELECT "名前" FROM wide`).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got == nil || *got != "hello" {
			t.Fatalf("after %s, 名前 = %v, want hello", step.name, got)
		}
	}
}

type thing struct {
	ID   uint
	Name string
	Qty  int64
}

// A tab in the stored DDL is whitespace, not a quote.
func TestRebuild_TabIndentedDDL(t *testing.T) {
	db := openFileFK(t)
	mustExec(t, db, "CREATE TABLE things (\n\tid INTEGER PRIMARY KEY,\n\tname TEXT NOT NULL,\n\tqty INTEGER\n)")
	mustExec(t, db, "INSERT INTO things (id, name, qty) VALUES (1, 'bolt', 7)")

	cols, err := db.Migrator().ColumnTypes(&thing{})
	if err != nil {
		t.Fatal(err)
	}
	var sawName bool
	for _, c := range cols {
		if c.Name() == "name" {
			sawName = true
			if nullable, ok := c.Nullable(); !ok || nullable {
				t.Fatalf("ColumnTypes: name nullable = (%v, %v), want (false, true)", nullable, ok)
			}
		}
	}
	if !sawName {
		t.Fatal("ColumnTypes did not report the name column")
	}

	if err := db.Migrator().AlterColumn(&thing{}, "Qty"); err != nil {
		t.Fatalf("AlterColumn: %v", err)
	}
	var got thing
	if err := db.First(&got, 1).Error; err != nil {
		t.Fatalf("First after AlterColumn: %v", err)
	}
	if got.Name != "bolt" || got.Qty != 7 {
		t.Fatalf("after AlterColumn got %+v, want name=bolt qty=7", got)
	}
}

type account struct {
	ID    uint
	Email string `gorm:"uniqueIndex"`
	Score string
	Old   string
}

type accountV2 struct {
	ID    uint
	Email string `gorm:"uniqueIndex"`
	Score int64  // was text: AutoMigrate alters the column
	Old   string
}

func (accountV2) TableName() string { return "accounts" }

// A rebuild keeps the table's triggers, its indexes and its table options.
func TestRebuild_KeepsTriggersIndexesAndOptions(t *testing.T) {
	t.Run("AutoMigrateTypeChange", func(t *testing.T) {
		db := openFileFK(t)
		if err := db.AutoMigrate(&account{}); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "CREATE TABLE audit (msg TEXT)")
		mustExec(t, db, "CREATE TRIGGER accounts_ai AFTER INSERT ON accounts BEGIN INSERT INTO audit VALUES (new.email); END")
		mustExec(t, db, "CREATE INDEX accounts_old ON accounts (old)")
		mustExec(t, db, "CREATE VIEW account_emails AS SELECT email FROM accounts")
		if err := db.AutoMigrate(&accountV2{}); err != nil {
			t.Fatalf("AutoMigrate V2: %v", err)
		}
		var n int64
		db.Raw("SELECT count(*) FROM sqlite_master WHERE tbl_name = 'accounts' AND name IN ('accounts_ai', 'accounts_old', 'idx_accounts_email')").Scan(&n)
		if n != 3 {
			t.Fatalf("trigger + indexes after the rebuild = %d, want 3", n)
		}
		if err := db.Create(&accountV2{Email: "a@x", Score: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, db, "audit"); n != 1 {
			t.Fatalf("the trigger did not fire after the rebuild: audit = %d", n)
		}
		if n := countRows(t, db, "account_emails"); n != 1 {
			t.Fatalf("the view reads %d rows after the rebuild, want 1", n)
		}
	})
	t.Run("DropColumnKeepsUniqueIndex", func(t *testing.T) {
		db := openFileFK(t)
		if err := db.AutoMigrate(&account{}); err != nil {
			t.Fatal(err)
		}
		if err := db.Migrator().DropColumn(&account{}, "Old"); err != nil {
			t.Fatalf("DropColumn: %v", err)
		}
		if !db.Migrator().HasIndex(&account{}, "Email") {
			t.Fatal("the unique index on email is gone")
		}
		mustExec(t, db, "INSERT INTO accounts (email) VALUES ('dup@x')")
		if err := db.Exec("INSERT INTO accounts (email) VALUES ('dup@x')").Error; err == nil {
			t.Fatal("a duplicate email was accepted after DropColumn")
		}
	})
	t.Run("DropColumnDropsItsIndex", func(t *testing.T) {
		db := openFileFK(t)
		if err := db.AutoMigrate(&account{}); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "CREATE INDEX accounts_old ON accounts (old)")
		if err := db.Migrator().DropColumn(&account{}, "Old"); err != nil {
			t.Fatalf("DropColumn of an indexed column: %v", err)
		}
		if db.Migrator().HasColumn(&account{}, "Old") || db.Migrator().HasIndex(&account{}, "accounts_old") {
			t.Fatal("the column or its index survived DropColumn")
		}
	})
	t.Run("TableOptions", func(t *testing.T) {
		db := openFileFK(t)
		mustExec(t, db, "CREATE TABLE kv (k TEXT PRIMARY KEY, v INTEGER, old TEXT) STRICT, WITHOUT ROWID")
		if err := db.Migrator().DropColumn("kv", "old"); err != nil {
			t.Fatalf("DropColumn: %v", err)
		}
		mustExec(t, db, "CREATE TABLE kv2 (k TEXT PRIMARY KEY, v INTEGER) STRICT, WITHOUT ROWID")
		if err := db.Exec("ALTER TABLE kv2 ADD COLUMN w INTEGER").Error; err != nil {
			t.Fatal(err)
		}
		type kv2 struct {
			K string `gorm:"primaryKey"`
			V int64
		}
		if err := db.Table("kv2").Migrator().AlterColumn(&kv2{}, "V"); err != nil {
			t.Fatalf("AlterColumn: %v", err)
		}
		for _, table := range []string{"kv", "kv2"} {
			var ddl string
			db.Raw("SELECT sql FROM sqlite_master WHERE name = ?", table).Scan(&ddl)
			up := strings.ToUpper(ddl)
			if !strings.Contains(up, "STRICT") || !strings.Contains(up, "WITHOUT ROWID") {
				t.Fatalf("%s lost its table options: %s", table, ddl)
			}
			if err := db.Exec("INSERT INTO " + table + " (k, v) VALUES ('a', 'not-an-int')").Error; err == nil {
				t.Fatalf("%s accepted text in an INTEGER column of a STRICT table", table)
			}
		}
	})
}

// Migrator methods take a table name as well as a model.
func TestMigrator_TableNameArgument(t *testing.T) {
	db := openFileFK(t)
	mustExec(t, db, "CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT, old TEXT)")
	mustExec(t, db, "INSERT INTO kv VALUES ('a', 'b', 'c')")
	if err := db.Migrator().DropColumn("kv", "old"); err != nil {
		t.Fatalf("DropColumn(\"kv\", \"old\"): %v", err)
	}
	if db.Migrator().HasColumn("kv", "old") {
		t.Fatal("old survived DropColumn")
	}
	if err := db.Migrator().AlterColumn("kv", "v"); err == nil {
		t.Fatal("AlterColumn without a model succeeded; want an error")
	}
	if n := countRows(t, db, "kv"); n != 1 {
		t.Fatalf("kv = %d rows, want 1", n)
	}
}

// HasColumn and HasConstraint match whole names, not substrings or LIKE
// patterns.
func TestMigrator_HasColumnHasConstraintExact(t *testing.T) {
	db := openFileFK(t)
	mustExec(t, db, "CREATE TABLE people (id INTEGER PRIMARY KEY, username TEXT, note TEXT DEFAULT 'CONSTRAINT chk_name CHECK', age INTEGER, CONSTRAINT chkXage CHECK (age > 0))")
	m := db.Migrator()
	for _, tc := range []struct {
		name string
		got  bool
		want bool
	}{
		{"HasColumn name", m.HasColumn("people", "name"), false},
		{"HasColumn user_name", m.HasColumn("people", "user_name"), false},
		{"HasColumn username", m.HasColumn("people", "username"), true},
		{"HasColumn USERNAME", m.HasColumn("people", "USERNAME"), true},
		{"HasConstraint chk_age", m.HasConstraint("people", "chk_age"), false},
		{"HasConstraint chk_name", m.HasConstraint("people", "chk_name"), false},
		{"HasConstraint chkXage", m.HasConstraint("people", "chkXage"), true},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

// traceCounter counts the statements the logger is asked to trace at Info.
type traceCounter struct {
	logger.Interface
	level logger.LogLevel
	n     *int
}

func (c traceCounter) LogMode(l logger.LogLevel) logger.Interface {
	c.level = l
	return c
}

func (c traceCounter) Trace(_ context.Context, _ time.Time, _ func() (string, int64), _ error) {
	if c.level >= logger.Info {
		*c.n++
	}
}

func TestMigrator_GetIndexesDoesNotForceLogging(t *testing.T) {
	var n int
	lg := traceCounter{Interface: logger.Discard, level: logger.Silent, n: &n}
	db, err := gorm.Open(Open("file:"+filepath.Join(t.TempDir(), "idx.db")), &gorm.Config{Logger: lg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if sqlDB, _ := db.DB(); sqlDB != nil {
			sqlDB.Close()
		}
	}()
	if err := db.AutoMigrate(&account{}); err != nil {
		t.Fatal(err)
	}
	n = 0
	if _, err := db.Migrator().GetIndexes(&account{}); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("GetIndexes traced %d statements at Info under a Silent logger", n)
	}
}

// The connection settings a migration changes are put back on the pooled
// connection whatever happens inside: a failed statement, a canceled context.
func TestRunWithoutForeignKey_RestoresSettings(t *testing.T) {
	readSettings := func(t *testing.T, db *gorm.DB) (fk, legacy int) {
		t.Helper()
		if err := db.Raw("PRAGMA foreign_keys").Row().Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if err := db.Raw("PRAGMA legacy_alter_table").Row().Scan(&legacy); err != nil {
			t.Fatal(err)
		}
		return fk, legacy
	}
	t.Run("FailedStatement", func(t *testing.T) {
		db := openFileFK(t)
		sqlDB, _ := db.DB()
		sqlDB.SetMaxOpenConns(1)
		err := db.Migrator().(Migrator).RunWithoutForeignKey(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT * FROM no_such_table").Error; err == nil {
				t.Error("the bad statement succeeded")
			}
			// A failed statement must not poison the handle for the next one.
			return tx.Exec("SELECT 1").Error
		})
		if err != nil {
			t.Fatalf("RunWithoutForeignKey: %v", err)
		}
		if fk, _ := readSettings(t, db); fk != 1 {
			t.Fatalf("foreign_keys = %d afterwards, want 1", fk)
		}
	})
	t.Run("CanceledContext", func(t *testing.T) {
		db := openFileFK(t)
		sqlDB, _ := db.DB()
		sqlDB.SetMaxOpenConns(1)
		ctx, cancel := context.WithCancel(context.Background())
		err := db.WithContext(ctx).Migrator().(Migrator).RunWithoutForeignKey(func(tx *gorm.DB) error {
			cancel()
			return context.Canceled
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunWithoutForeignKey = %v, want context.Canceled", err)
		}
		if fk, _ := readSettings(t, db); fk != 1 {
			t.Fatalf("foreign_keys = %d afterwards, want 1", fk)
		}
	})
	t.Run("FailedRebuild", func(t *testing.T) {
		db := openFileFK(t)
		sqlDB, _ := db.DB()
		sqlDB.SetMaxOpenConns(1)
		mustExec(t, db, "CREATE TABLE things (id INTEGER PRIMARY KEY, name TEXT, qty INTEGER)")
		mustExec(t, db, "INSERT INTO things VALUES (1, NULL, 1)")
		type thing struct {
			ID   uint
			Name string `gorm:"not null"`
			Qty  int64
		}
		if err := db.Migrator().AlterColumn(&thing{}, "Name"); err == nil {
			t.Fatal("AlterColumn to NOT NULL over a NULL row succeeded")
		}
		if fk, legacy := readSettings(t, db); fk != 1 || legacy != 0 {
			t.Fatalf("after the failed rebuild foreign_keys = %d, legacy_alter_table = %d; want 1, 0", fk, legacy)
		}
	})
}
