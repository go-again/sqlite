package sqlite

import (
	"errors"
	"fmt"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestErrorTranslator(t *testing.T) {
	// This is the DSN of the in-memory SQLite database for these tests.
	const InMemoryDSN = "file:testdatabase?mode=memory&cache=shared"

	// This is the example object for testing the unique constraint error
	type Article struct {
		ArticleNumber string `gorm:"unique"`
	}

	db, err := gorm.Open(&Dialector{DSN: InMemoryDSN}, &gorm.Config{
		Logger:         logger.Default.LogMode(logger.Silent),
		TranslateError: true})

	if err != nil {
		t.Errorf("Expected Open to succeed; got error: %v", err)
	}
	if db == nil {
		t.Errorf("Expected db to be non-nil.")
	}

	err = db.AutoMigrate(&Article{})
	if err != nil {
		t.Errorf("Expected to migrate database models to succeed: %v", err)
	}

	err = db.Create(&Article{ArticleNumber: "A00000XX"}).Error
	if err != nil {
		t.Errorf("Expected first create to succeed: %v", err)
	}

	err = db.Create(&Article{ArticleNumber: "A00000XX"}).Error
	if err == nil {
		t.Errorf("Expected second create to fail.")
	}

	if err != gorm.ErrDuplicatedKey {
		t.Errorf("Expected error from second create to be gorm.ErrDuplicatedKey: %v", err)
	}
}

// Translate sees through a wrapped driver error, the way a tracing ConnPool
// returns it.
func TestErrorTranslatorUnwraps(t *testing.T) {
	db, err := gorm.Open(&Dialector{DSN: "file:" + t.TempDir() + "/tr.db"}, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	if _, err := sqlDB.Exec("CREATE TABLE u (k TEXT UNIQUE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec("INSERT INTO u VALUES ('a')"); err != nil {
		t.Fatal(err)
	}
	_, uniqueErr := sqlDB.Exec("INSERT INTO u VALUES ('a')")
	if uniqueErr == nil {
		t.Fatal("duplicate insert succeeded")
	}
	wrapped := fmt.Errorf("tracing pool: %w", uniqueErr)
	if got := db.Dialector.(gorm.ErrorTranslator).Translate(wrapped); !errors.Is(got, gorm.ErrDuplicatedKey) {
		t.Fatalf("Translate(wrapped unique error) = %v, want gorm.ErrDuplicatedKey", got)
	}
}
