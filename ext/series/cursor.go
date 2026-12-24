package series

import (
	"errors"
	"math"
	"strings"

	sqlite "gosqlite.org"
)

type seriesCursor struct {
	value int64
	start int64
	stop  int64
	step  int64
	desc  bool
	eof   bool
}

func (c *seriesCursor) Filter(idxNum int, _ string, args []sqlite.Value) error {
	plan := int64(idxNum)
	null := false
	arg := func(shift uint) (int64, bool) {
		n := (plan >> shift) & 0xf
		if n == 0 || int(n-1) >= len(args) {
			return 0, false
		}
		if args[n-1] == nil {
			null = true
		}
		return toInt64(args[n-1]), true
	}
	start, okStart := arg(0)
	stop, okStop := arg(4)
	step, okStep := arg(8)
	if !okStart || !okStop {
		return errors.New("generate_series: start and stop arguments are required")
	}
	if null {
		// As in SQLite's generate_series, a NULL bound or step selects
		// nothing.
		c.eof = true
		return nil
	}
	if !okStep {
		step = 1
	}
	if step == 0 {
		return errors.New("generate_series: step must be non-zero")
	}

	c.start, c.stop, c.step = start, stop, step
	c.value = start
	c.desc = step < 0
	if c.desc {
		c.eof = start < stop
	} else {
		c.eof = start > stop
	}
	return nil
}

func (c *seriesCursor) Next() error {
	next := c.value + c.step
	// Detect int64 wrap at the boundary: an ascending step that lands below the
	// current value (or a descending step that lands above) means we've run off
	// the representable range. Stop instead of looping ~2^63 times — otherwise
	// a series with a stop near math.MaxInt64 never terminates.
	if (c.step > 0 && next < c.value) || (c.step < 0 && next > c.value) {
		c.eof = true
		return nil
	}
	c.value = next
	if c.desc {
		c.eof = c.value < c.stop
	} else {
		c.eof = c.value > c.stop
	}
	return nil
}

func (c *seriesCursor) Eof() bool { return c.eof }

func (c *seriesCursor) Column(col int) (sqlite.Value, error) {
	switch col {
	case colStart:
		return c.start, nil
	case colStop:
		return c.stop, nil
	case colStep:
		return c.step, nil
	default: // colValue
		return c.value, nil
	}
}

func (c *seriesCursor) Rowid() (int64, error) { return c.value, nil }
func (c *seriesCursor) Close() error          { return nil }

// toInt64 converts a bound the way sqlite3_value_int64 does: a REAL is
// truncated toward zero and clamped to the int64 range, and TEXT or a BLOB
// yields its leading integer (after optional spaces and a sign), clamped
// likewise, or 0 when it has none.
func toInt64(v sqlite.Value) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		switch {
		case math.IsNaN(x):
			return 0
		case x <= math.MinInt64:
			return math.MinInt64
		case x >= math.MaxInt64:
			return math.MaxInt64
		}
		return int64(x)
	case string:
		return leadingInt(x)
	case []byte:
		return leadingInt(string(x))
	default:
		return 0
	}
}

func leadingInt(s string) int64 {
	s = strings.TrimLeft(s, " \t\n\r\f\v")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	var u uint64
	for i := 0; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		d := uint64(s[i] - '0')
		if u > (math.MaxUint64-d)/10 {
			u = math.MaxUint64
			break
		}
		u = u*10 + d
	}
	switch {
	case neg && u > 1<<63:
		return math.MinInt64
	case neg:
		return -int64(u)
	case u > math.MaxInt64:
		return math.MaxInt64
	}
	return int64(u)
}
