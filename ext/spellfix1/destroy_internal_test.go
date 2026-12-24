package spellfix1

import (
	"testing"

	"gosqlite.org/internal/testhelp"
)

// Destroy runs when the virtual table is dropped. A shadow table that is
// already gone must not make it fail, or the virtual table could never be
// dropped once the driver reports Destroy errors.
func TestDestroyWithoutStorage(t *testing.T) {
	_, sc := testhelp.OpenPinned(t, "sqlite", ":memory:")
	c := testhelp.RawConn(t, sc)
	if err := newTable(c, "main", "gone").Destroy(); err != nil {
		t.Fatalf("Destroy without storage: %v", err)
	}
}
