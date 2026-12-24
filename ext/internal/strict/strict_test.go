package strict_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/ext/internal/strict"
	"gosqlite.org/internal/testhelp"
)

func TestFunc(t *testing.T) {
	_, sc := testhelp.OpenPinned(t, "sqlite", ":memory:")
	testhelp.RegisterOn(t, sc, func(c *sqlite.Conn) error {
		return c.RegisterFunc("j", strict.Func(func(s string, n ...int64) string {
			return fmt.Sprint(s, n)
		}), true)
	})
	testhelp.RegisterOn(t, sc, func(c *sqlite.Conn) error {
		return c.RegisterFunc("two", strict.Func(func(b []byte, f float64) (int64, error) {
			if f < 0 {
				return 0, fmt.Errorf("negative")
			}
			return int64(len(b)) + int64(f), nil
		}), true)
	})
	ctx := context.Background()
	for q, want := range map[string]sql.NullString{
		`SELECT j('a')`:          {String: "a[]", Valid: true},
		`SELECT j('a', 1, 2)`:    {String: "a[1 2]", Valid: true},
		`SELECT j(7, 2.9)`:       {String: "7[2]", Valid: true},
		`SELECT j(NULL)`:         {},
		`SELECT j('a', 1, NULL)`: {},
		`SELECT two(x'0102', 3)`: {String: "5", Valid: true},
		`SELECT two(NULL, 3)`:    {},
		`SELECT two('ab', NULL)`: {},
	} {
		var got sql.NullString
		if err := sc.QueryRowContext(ctx, q).Scan(&got); err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		if got != want {
			t.Errorf("%s = %+v, want %+v", q, got, want)
		}
	}
	for _, q := range []string{`SELECT two('ab', -1)`, `SELECT two('ab')`, `SELECT two(1, 1)`} {
		var got sql.NullString
		if err := sc.QueryRowContext(ctx, q).Scan(&got); err == nil {
			t.Errorf("%s = %+v, want an error", q, got)
		}
	}
}

func TestFuncRejectsBadShape(t *testing.T) {
	for _, fn := range []any{1, func() {}, func(map[string]int) int { return 0 }, func() (int, int) { return 0, 0 }} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("strict.Func(%T) did not panic", fn)
				}
			}()
			strict.Func(fn)
		}()
	}
}
