package sqlite

import (
	"strconv"
	"sync/atomic"
)

var testNameSeq atomic.Int64

// uniqueName returns base with a per-call numeric suffix. Tests that register
// process-global names (sql.Register, RegisterFunction, RegisterRemoteScheme)
// use it so they can run more than once in one process (go test -count=N).
func uniqueName(base string) string {
	return base + strconv.FormatInt(testNameSeq.Add(1), 10)
}
