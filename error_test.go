package sqlite

import (
	"errors"
	"testing"
)

type codedError int

func (codedError) Error() string       { return "coded" }
func (e codedError) ExtendedCode() int { return int(e) }

// TestErrorIsExtendedCodeSentinel: an Error matches any error that names its
// extended code, which is how a VFS's own sentinel stays testable once SQLite
// has reduced it to that code.
func TestErrorIsExtendedCodeSentinel(t *testing.T) {
	err := error(&Error{msg: "disk I/O error", code: SQLITE_IOERR_AUTH})
	for _, tc := range []struct {
		target error
		want   bool
	}{
		{codedError(SQLITE_IOERR_AUTH), true},
		{codedError(SQLITE_IOERR_DATA), false},
		{codedError(SQLITE_IOERR_AUTH & 0xff), false}, // the primary code alone is another code
		{ErrNoExtended(SQLITE_IOERR_AUTH), true},
		{ErrIoErr, true},
		{&Error{code: SQLITE_IOERR_DATA}, true}, // another Error matches by primary code
		{errors.New("other"), false},
	} {
		if got := errors.Is(err, tc.target); got != tc.want {
			t.Errorf("errors.Is(IOERR_AUTH, %T %v) = %v, want %v", tc.target, tc.target, got, tc.want)
		}
	}
}
