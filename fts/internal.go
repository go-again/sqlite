package fts

import (
	"fmt"
	"math"
	"reflect"
	"strconv"

	"gosqlite.org/internal/sqlid"
)

// QuoteIdent returns name in backticks, escaping any embedded backticks.
// Used for SQL identifier interpolation outside FTS5's option parser.
// Thin re-export of [internal/sqlid.QuoteIdentBacktick] so the
// internals share one implementation.
func QuoteIdent(name string) string { return sqlid.QuoteIdentBacktick(name) }

// ValidIdent reports whether name is a safe SQL identifier — the
// conservative ASCII subset: leading letter or underscore, then
// letters/digits/underscores. Used to guard against injection at the
// API boundary when callers pass arbitrary strings as table or column
// names. Thin re-export of [internal/sqlid.ValidIdent].
func ValidIdent(s string) bool { return sqlid.ValidIdent(s) }

// Package-local short aliases for the exported helpers — kept because
// every SQL-emitting helper in this package interpolates identifiers
// inline, and using the short forms keeps the formatted SQL readable.
func quote(name string) string { return QuoteIdent(name) }
func validIdent(s string) bool { return ValidIdent(s) }

// assignSQLType converts a SQLite-scanned value to the concrete generic type
// T. The driver's underlying types are restricted to nil, int64, float64,
// string, []byte; T may be any type in the SQLType union, named types
// included.
//
// Integers convert exactly: an int64 that doesn't fit T (a negative value for
// an unsigned T, or one outside int32's range for an int32 T) is an error, not a
// wrapped or rounded value, so a key read back from the index always deletes
// the same row.
func assignSQLType[T SQLType](raw any) (T, error) {
	var out T
	// Fast paths for the exact types the driver hands back, which skip
	// reflection on the Search hot path.
	switch v := raw.(type) {
	case nil:
		return out, nil
	case int64:
		if p, ok := any(&out).(*int64); ok {
			*p = v
			return out, nil
		}
	case string:
		if p, ok := any(&out).(*string); ok {
			*p = v
			return out, nil
		}
	case []byte:
		if p, ok := any(&out).(*[]byte); ok {
			*p = v
			return out, nil
		}
	}
	if err := assignValue(reflect.ValueOf(&out).Elem(), raw); err != nil {
		return out, err
	}
	return out, nil
}

// assignValue stores raw in dst, whose kind is one of the SQLType kinds.
func assignValue(dst reflect.Value, raw any) error {
	kind := dst.Kind()
	isBytes := kind == reflect.Slice // ~[]byte is the only slice in SQLType
	switch v := raw.(type) {
	case int64:
		switch {
		case dst.CanInt():
			if dst.OverflowInt(v) {
				return fmt.Errorf("integer %d overflows %s", v, dst.Type())
			}
			dst.SetInt(v)
		case dst.CanUint():
			if v < 0 || dst.OverflowUint(uint64(v)) {
				return fmt.Errorf("integer %d overflows %s", v, dst.Type())
			}
			dst.SetUint(uint64(v))
		case dst.CanFloat():
			dst.SetFloat(float64(v))
		case kind == reflect.String:
			dst.SetString(strconv.FormatInt(v, 10))
		case isBytes:
			dst.SetBytes(strconv.AppendInt(nil, v, 10))
		default:
			return fmt.Errorf("cannot assign int64 to %s", dst.Type())
		}
	case float64:
		switch {
		case dst.CanInt():
			if !(v >= math.MinInt64 && v < math.MaxInt64) || dst.OverflowInt(int64(v)) { // also NaN
				return fmt.Errorf("real %g overflows %s", v, dst.Type())
			}
			dst.SetInt(int64(v))
		case dst.CanUint():
			if !(v >= 0 && v < math.MaxUint64) || dst.OverflowUint(uint64(v)) { // also NaN
				return fmt.Errorf("real %g overflows %s", v, dst.Type())
			}
			dst.SetUint(uint64(v))
		case dst.CanFloat():
			dst.SetFloat(v)
		case kind == reflect.String:
			dst.SetString(fmt.Sprintf("%g", v))
		case isBytes:
			dst.SetBytes(fmt.Appendf(nil, "%g", v))
		default:
			return fmt.Errorf("cannot assign float64 to %s", dst.Type())
		}
	case string:
		switch {
		case kind == reflect.String:
			dst.SetString(v)
		case isBytes:
			dst.SetBytes([]byte(v))
		default:
			// The index's K/V are wrong for the data shape; a zero value
			// would mask the misconfiguration.
			return fmt.Errorf("text column scanned into %s", dst.Type())
		}
	case []byte:
		switch {
		case kind == reflect.String:
			dst.SetString(string(v))
		case isBytes:
			dst.SetBytes(v)
		default:
			return fmt.Errorf("blob column scanned into %s", dst.Type())
		}
	default:
		return fmt.Errorf("cannot assign %T to %s", raw, dst.Type())
	}
	return nil
}

// toString coerces a scanned column value to string. Used for the snippet/
// highlight extras which always come back as text.
func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}
