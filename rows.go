// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

package sqlite // import "gosqlite.org"

import (
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

type rows struct {
	allocs []cBinding
	// ctx is the query's context. Stepping a row can wait for a lock under
	// busy_timeout — the COMMIT of an autocommit INSERT … RETURNING, say,
	// runs as the last row is stepped or the rows are closed — and that wait
	// ends once ctx is done (see conn.withWaitCtx).
	ctx     context.Context
	c       *conn
	columns []string
	pstmt   uintptr

	doStep    bool
	empty     bool
	reuseStmt bool // If true, Close() resets instead of finalizing

	// owner is the statement whose prepared-statement handle pstmt is, while
	// the rows hold it (see stmt.rows).
	owner *stmt
}

// newRows wraps pstmt, which has just been stepped, in a rows iterator. It
// takes ownership of *allocs only on success (clearing the caller's slice);
// on failure it leaves both pstmt and *allocs to the caller, whose own error
// path resets or finalizes the statement and releases the bindings exactly
// once.
func newRows(c *conn, pstmt uintptr, allocs *[]cBinding, empty bool) (r *rows, err error) {
	n, err := c.columnCount(pstmt)
	if err != nil {
		return nil, err
	}

	columns := make([]string, n)
	for i := range columns {
		if columns[i], err = c.columnName(pstmt, i); err != nil {
			return nil, err
		}
	}

	r = &rows{c: c, pstmt: pstmt, columns: columns, empty: empty}
	if allocs != nil {
		r.allocs = *allocs
		*allocs = nil
	}
	return r, nil
}

// Close closes the rows iterator. A reused (cached or prepared) statement is
// reset with its pointer-holding parameters unbound and their buffers freed,
// leaving the other bindings in place (see clearBindings); any other
// statement is finalized, which releases its bindings.
func (r *rows) Close() (err error) {
	if r.owner != nil {
		if r.owner.rows == r {
			r.owner.rows = nil
		}
		r.owner = nil
	}
	allocs := r.allocs
	r.allocs = nil

	// A second Close does nothing, and neither does one after the
	// connection was closed, which finalized the statement already; the
	// bound buffers are freed either way (free does not need the
	// connection).
	pstmt := r.pstmt
	r.pstmt = 0
	if pstmt == 0 || r.c.closed() {
		r.c.freeAllocs(allocs)
		return nil
	}

	// Resetting or finalizing a statement that has not run to completion can
	// wait for a lock (it finishes an autocommit write's COMMIT); that wait
	// ends once the query's context is done.
	return r.c.withWaitCtx(r.ctx, func() error {
		if r.reuseStmt {
			return r.c.releaseBindings(pstmt, allocs)
		}
		err := r.c.finalize(pstmt)
		r.c.freeAllocs(allocs)
		return err
	})
}

// live reports whether the rows' statement is still open: neither the rows
// nor their connection was closed.
func (r *rows) live() bool { return r.pstmt != 0 && !r.c.closed() }

// step is conn.step for the rows' statement, with a lock wait ending once the
// query's context is done.
func (r *rows) step() (rc int, err error) {
	if r.ctx == nil || r.ctx.Done() == nil {
		return r.c.step(r.pstmt)
	}
	err = r.c.withWaitCtx(r.ctx, func() (err error) {
		rc, err = r.c.step(r.pstmt)
		return err
	})
	return rc, err
}

// Columns returns the names of the columns. The number of columns of the
// result is inferred from the length of the slice. If a particular column name
// isn't known, an empty string should be returned for that entry.
func (r *rows) Columns() (c []string) {
	return r.columns
}

// Next is called to populate the next row of data into the provided slice. The
// provided slice will be the same size as the Columns() are wide.
//
// Next should return io.EOF when there are no more rows.
func (r *rows) Next(dest []driver.Value) (err error) {
	if err = r.NextRow(); err != nil {
		return err
	}

	if g, e := len(dest), len(r.columns); g != e {
		return fmt.Errorf("sqlite: Next: have %v destination values, expected %v", g, e)
	}

	for i := range dest {
		if dest[i], err = r.value(i); err != nil {
			return err
		}
	}
	return nil
}

// NextRow advances to the next row without converting its columns. With
// ScanColumn it implements driver.RowsColumnScanner on Go 1.27 (see
// rows_go127.go); Next uses it on every Go.
func (r *rows) NextRow() (err error) {
	if r.empty {
		return io.EOF
	}
	if r.pstmt == 0 || r.c.closed() {
		return driver.ErrBadConn
	}

	rc := sqlite3.SQLITE_ROW
	if r.doStep {
		if rc, err = r.step(); err != nil {
			return err
		}
	}

	r.doStep = true
	switch rc {
	case sqlite3.SQLITE_ROW:
		return nil
	case sqlite3.SQLITE_DONE:
		return io.EOF
	default:
		return r.c.errstr(int32(rc))
	}
}

// value returns column i of the current row as Next delivers it.
func (r *rows) value(i int) (driver.Value, error) {
	ct, err := r.c.columnType(r.pstmt, i)
	if err != nil {
		return nil, err
	}

	switch ct {
	case sqlite3.SQLITE_INTEGER:
		v, err := r.c.columnInt64(r.pstmt, i)
		if err != nil {
			return nil, err
		}

		if !r.c.intToTime {
			return v, nil
		}

		// Inspired by mattn/go-sqlite3:
		// https://github.com/mattn/go-sqlite3/blob/f76bae4b0044cbba8fb2c72b8e4559e8fbcffd86/sqlite3.go#L2254-L2262
		// but we put make this compatibility optional behind a DSN query
		// parameter, because this changes API behavior, so an opt-in is
		// needed.
		if !timeDeclType(r.c.columnDeclType(r.pstmt, i)) {
			return v, nil
		}
		// The connection's _time_integer_format is the unit the value was
		// written in, so it is read back in that unit.
		switch r.c.integerTimeFormat {
		case "unix":
			return r.c.applyTimezone(time.Unix(v, 0).UTC()), nil
		case "unix_milli":
			return r.c.applyTimezone(time.UnixMilli(v).UTC()), nil
		case "unix_micro":
			return r.c.applyTimezone(time.UnixMicro(v).UTC()), nil
		case "unix_nano":
			return r.c.applyTimezone(time.Unix(0, v).UTC()), nil
		}

		// No format set: mattn/go-sqlite3's heuristic, which reads a value
		// beyond ±1e12 as milliseconds and any other as seconds — so a
		// millisecond time from 1938 to 2001 reads as seconds. Set
		// _time_integer_format to read such values right.
		if v > 1e12 || v < -1e12 {
			return r.c.applyTimezone(time.UnixMilli(v).UTC()), nil
		}
		return r.c.applyTimezone(time.Unix(v, 0).UTC()), nil
	case sqlite3.SQLITE_FLOAT:
		return r.c.columnDouble(r.pstmt, i)
	case sqlite3.SQLITE_TEXT:
		v, err := r.c.columnText(r.pstmt, i)
		if err != nil {
			return nil, err
		}

		if timeDeclType(r.c.columnDeclType(r.pstmt, i)) {
			t, _ := r.c.parseTime(v)
			return t, nil
		}
		return v, nil
	case sqlite3.SQLITE_BLOB:
		return r.c.columnBlob(r.pstmt, i)
	case sqlite3.SQLITE_NULL:
		return nil, nil
	default:
		return nil, fmt.Errorf("internal error: column type %d", ct)
	}
}

// timeDeclType reports whether decl, a column's declared type, is one whose
// values Next delivers as a time.Time: DATE, DATETIME or TIMESTAMP, in any
// case. ColumnTypeScanType uses the same set.
func timeDeclType(decl string) bool {
	return strings.EqualFold(decl, "DATE") || strings.EqualFold(decl, "DATETIME") || strings.EqualFold(decl, "TIMESTAMP")
}

// RowsColumnTypeDatabaseTypeName may be implemented by Rows. It should return
// the database system type name without the length. Type names should be
// uppercase. Examples of returned types: "VARCHAR", "NVARCHAR", "VARCHAR2",
// "CHAR", "TEXT", "DECIMAL", "SMALLINT", "INT", "BIGINT", "BOOL", "[]BIGINT",
// "JSONB", "XML", "TIMESTAMP".
func (r *rows) ColumnTypeDatabaseTypeName(index int) string {
	if !r.live() {
		return ""
	}
	return strings.ToUpper(r.c.columnDeclType(r.pstmt, index))
}

// RowsColumnTypeLength may be implemented by Rows. It should return the length
// of the column type if the column is a variable length type. If the column is
// not a variable length type ok should return false. If length is not limited
// other than system limits, it should return math.MaxInt64. The following are
// examples of returned values for various types:
//
//	TEXT          (math.MaxInt64, true)
//	varchar(10)   (10, true)
//	nvarchar(10)  (10, true)
//	decimal       (0, false)
//	int           (0, false)
//	bytea(30)     (30, true)
func (r *rows) ColumnTypeLength(index int) (length int64, ok bool) {
	if !r.live() {
		return 0, false
	}
	t, err := r.c.columnType(r.pstmt, index)
	if err != nil {
		return 0, false
	}

	switch t {
	case sqlite3.SQLITE_INTEGER:
		return 0, false
	case sqlite3.SQLITE_FLOAT:
		return 0, false
	case sqlite3.SQLITE_TEXT:
		return math.MaxInt64, true
	case sqlite3.SQLITE_BLOB:
		return math.MaxInt64, true
	case sqlite3.SQLITE_NULL:
		return 0, false
	default:
		return 0, false
	}
}

// RowsColumnTypeNullable may be implemented by Rows. The nullable value should
// be true if it is known the column may be null, or false if the column is
// known to be not nullable. If the column nullability is unknown, ok should be
// false.
func (r *rows) ColumnTypeNullable(index int) (nullable, ok bool) {
	return true, true
}

// RowsColumnTypePrecisionScale may be implemented by Rows. It should return
// the precision and scale for decimal types. If not applicable, ok should be
// false. The following are examples of returned values for various types:
//
//	decimal(38, 4)    (38, 4, true)
//	int               (0, 0, false)
//	decimal           (math.MaxInt64, math.MaxInt64, true)
func (r *rows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	return 0, 0, false
}

// RowsColumnTypeScanType may be implemented by Rows. It should return the
// value type that can be used to scan types into. For example, the database
// column type "bigint" this should return "reflect.TypeOf(int64(0))".
func (r *rows) ColumnTypeScanType(index int) reflect.Type {
	if !r.live() {
		return reflect.TypeOf("")
	}
	t, err := r.c.columnType(r.pstmt, index)
	if err != nil {
		return reflect.TypeOf("")
	}

	switch t {
	case sqlite3.SQLITE_INTEGER:
		decl := r.c.columnDeclType(r.pstmt, index)
		switch {
		case strings.EqualFold(decl, "boolean"):
			return reflect.TypeOf(false)
		case r.c.intToTime && timeDeclType(decl):
			// Next delivers a time.Time only under _inttotime.
			return reflect.TypeOf(time.Time{})
		default:
			return reflect.TypeOf(int64(0))
		}
	case sqlite3.SQLITE_FLOAT:
		return reflect.TypeOf(float64(0))
	case sqlite3.SQLITE_TEXT:
		if r.c.textToTime && timeDeclType(r.c.columnDeclType(r.pstmt, index)) {
			return reflect.TypeOf(time.Time{})
		}
		return reflect.TypeOf("")
	case sqlite3.SQLITE_BLOB:
		return reflect.TypeOf([]byte(nil))
	case sqlite3.SQLITE_NULL:
		return reflect.TypeOf(nil)
	default:
		return reflect.TypeOf("")
	}
}

// C documentation
//
//	int sqlite3_reset(sqlite3_stmt *pStmt);
func (c *conn) reset(pstmt uintptr) error {
	if rc := sqlite3.Xsqlite3_reset(c.tls, pstmt); rc != sqlite3.SQLITE_OK {
		return c.errstr(rc)
	}
	return nil
}
