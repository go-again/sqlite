package sqlite

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

// TestClosedConnMethods: a *Conn used after its connection closed returns an
// error (or -1, or does nothing) instead of passing a NULL sqlite3* to SQLite,
// which this build (no SQLITE_ENABLE_API_ARMOR) dereferences: these methods
// used to crash the process with a nil-pointer fault.
func TestClosedConnMethods(t *testing.T) {
	c, err := newConn(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if got := c.GetLimit(sqlite3.SQLITE_LIMIT_LENGTH); got != -1 {
		t.Errorf("GetLimit = %d, want -1", got)
	}
	if got := c.SetLimit(sqlite3.SQLITE_LIMIT_LENGTH, 10); got != -1 {
		t.Errorf("SetLimit = %d, want -1", got)
	}
	c.RegisterBusyHandler(func(int) bool { return false })
	c.RegisterBusyHandler(nil)

	for name, f := range map[string]func() error{
		"IsReadOnly":  func() error { _, err := c.IsReadOnly("main"); return err },
		"Serialize":   func() error { _, err := c.Serialize(); return err },
		"Deserialize": func() error { return c.Deserialize([]byte{1}) },
		"NewBackup":   func() error { _, err := c.NewBackup(":memory:"); return err },
		"NewRestore":  func() error { _, err := c.NewRestore(":memory:"); return err },
		"ColumnInfo":  func() error { _, err := c.ColumnInfo("select 1"); return err },
		"RegisterFunc": func() error {
			return c.RegisterFunc("f", func() int64 { return 1 }, true)
		},
		"RegisterAggregator": func() error {
			return c.RegisterAggregator("a", func() *runningSum { return &runningSum{} }, true)
		},
		"RegisterCollation": func() error { return c.RegisterCollation("c", strings.Compare) },
		"RegisterWindowFunction": func() error {
			return c.RegisterWindowFunction("w", 1, func() WindowAccumulator { return &sumAcc{} }, true)
		},
	} {
		if err := f(); !errors.Is(err, driver.ErrBadConn) {
			t.Errorf("%s on a closed connection: %v, want an error wrapping driver.ErrBadConn", name, err)
		}
	}
}
