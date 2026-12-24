package sqlite

import (
	"context"
	"strings"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

// TestDriverExtensionsKeepSQLFunctionOff: loading Driver.Extensions enables
// only the load_extension C API. It used to call
// sqlite3_enable_load_extension, which also enables the SQL function
// load_extension() and left it on, so any SQL the application ran could load
// a shared library. The SQL function is refused before any library is
// looked for, so this is safe to run where the dynamic loader is missing.
func TestDriverExtensionsKeepSQLFunctionOff(t *testing.T) {
	_, sc, c := withSQLite3Conn(t, ":memory:")
	if err := c.loadDriverExtensions(nil); err != nil {
		t.Fatal(err)
	}
	on, err := c.QueryDBConfig(DBConfigOp(sqlite3.SQLITE_DBCONFIG_ENABLE_LOAD_EXTENSION))
	if err != nil {
		t.Fatal(err)
	}
	if !on {
		t.Fatal("the C API is not enabled, which ConnectHook's LoadExtension needs")
	}
	var v any
	err = sc.QueryRowContext(context.Background(), `SELECT load_extension('/nonexistent/libnothing')`).Scan(&v)
	if err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("SQL load_extension(): %v, want not authorized", err)
	}
}
