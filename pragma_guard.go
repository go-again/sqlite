package sqlite // import "gosqlite.org"

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrInvalidPragma is returned, wrapped, when a PRAGMA supplied through the
// connection settings is not exactly one well-formed PRAGMA. That covers a
// `_pragma` DSN value, a mattn-style shorthand flag such as `_journal_mode`,
// a typed [Pragmas] field and a [Pragmas] Extra entry.
//
// Every one of those is run as SQL text with PRAGMA prepended, so without
// this check anything after a ';' would run too: a DSN carrying
// `_pragma=foreign_keys(1)%3BDROP%20TABLE%20t` would drop the table. The
// check is always on, and it runs before any connection setting is applied,
// so a rejected DSN or [Config] leaves the database file as it found it.
//
// Beyond the single-statement rule, the name must be a plain identifier
// (optionally schema-qualified, as in `main.journal_mode`), the value a
// number, a name or a quoted string, and the value of a pragma whose bad
// spellings SQLite would silently ignore — journal_mode, synchronous,
// locking_mode, auto_vacuum, temp_store, the boolean pragmas, busy_timeout
// and cache_size — one SQLite accepts. A typo therefore fails the open
// instead of quietly leaving, say, durability at its default.
//
// This narrows what connection settings can do to the PRAGMAs they name. It
// does not make an untrusted DSN safe: a single PRAGMA can still change the
// database file, and the file name and the vfs parameter are the DSN's to
// choose.
var ErrInvalidPragma = errors.New("sqlite: invalid PRAGMA in connection settings")

// validatePragma checks one PRAGMA as it appears in a `_pragma` DSN value:
// `name`, `name(value)` or `name=value`, without the PRAGMA keyword.
func validatePragma(v string) error {
	if !singleStatement("pragma " + v) {
		return fmt.Errorf("%w: %q is more than one SQL statement", ErrInvalidPragma, v)
	}
	name, arg, ok := splitPragma(v)
	if !ok {
		return fmt.Errorf("%w: %q is not of the form name, name(value) or name=value", ErrInvalidPragma, v)
	}
	if arg == "" {
		return nil // a read, such as `journal_mode`
	}
	if !pragmaArgOK(arg) {
		return fmt.Errorf("%w: %q: value %q is not a number, a name or a quoted string", ErrInvalidPragma, v, arg)
	}
	base := strings.ToLower(name)
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		base = base[i+1:]
	}
	if accepts := pragmaValueSets[base]; accepts != nil && !accepts(unquotePragmaArg(arg)) {
		return fmt.Errorf("%w: %q: %s is not a valid %s value", ErrInvalidPragma, v, arg, base)
	}
	return nil
}

// openSchemaOK checks the schema qualifier of a PRAGMA a connection runs as it
// opens, where the only schemas are main and temp: any other would pass
// validatePragma and then fail while running, after the PRAGMAs before it
// have already changed the file. v has passed validatePragma.
func openSchemaOK(v string) error {
	name, _, _ := splitPragma(v)
	schema, _, qualified := strings.Cut(name, ".")
	if !qualified || strings.EqualFold(schema, "main") || strings.EqualFold(schema, "temp") {
		return nil
	}
	return fmt.Errorf("%w: %q: schema %q does not exist when a connection opens (only main and temp do)", ErrInvalidPragma, v, schema)
}

// splitPragma splits `name`, `name(value)` or `name=value` into the name and
// the (trimmed) value, which is "" for the bare form. Trailing semicolons and
// whitespace are allowed; anything else after the value is not.
func splitPragma(v string) (name, arg string, ok bool) {
	s := strings.TrimRight(strings.TrimSpace(v), "; \t\n\r\f")
	i := identEnd(s, 0)
	if i == 0 {
		return "", "", false
	}
	if i < len(s) && s[i] == '.' {
		j := identEnd(s, i+1)
		if j == i+1 {
			return "", "", false
		}
		i = j
	}
	name, rest := s[:i], strings.TrimSpace(s[i:])
	switch {
	case rest == "":
		return name, "", true
	case rest[0] == '(' && rest[len(rest)-1] == ')':
		arg = strings.TrimSpace(rest[1 : len(rest)-1])
	case rest[0] == '=':
		arg = strings.TrimSpace(rest[1:])
	default:
		return "", "", false
	}
	if arg == "" {
		return "", "", false
	}
	return name, arg, true
}

// identEnd returns the index just past the identifier starting at s[i], or i
// if there is none. An identifier starts with a letter or underscore.
func identEnd(s string, i int) int {
	j := i
	for j < len(s) {
		c := s[j]
		if c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || j > i && c >= '0' && c <= '9' {
			j++
			continue
		}
		break
	}
	return j
}

// pragmaArgOK reports whether arg is a PRAGMA value SQLite's grammar allows:
// a signed number (decimal, real or hex), a name, or a quoted string.
func pragmaArgOK(arg string) bool {
	if q := arg[0]; q == '\'' || q == '"' {
		return closedQuote(arg, q)
	}
	if identEnd(arg, 0) == len(arg) {
		return true
	}
	n := strings.TrimLeft(arg, "+-")
	if len(n) != len(arg) && len(arg)-len(n) > 1 {
		return false // more than one sign
	}
	if strings.HasPrefix(n, "0x") || strings.HasPrefix(n, "0X") {
		_, err := strconv.ParseUint(n[2:], 16, 64)
		return err == nil
	}
	if n == "" || !(n[0] >= '0' && n[0] <= '9' || n[0] == '.') {
		return false // rules out Inf/NaN, which ParseFloat would accept
	}
	_, err := strconv.ParseFloat(n, 64)
	return err == nil
}

// closedQuote reports whether s is exactly one string quoted with q: it opens
// with q, its only closing q is its last byte, and every other q inside is
// doubled. (quotedEnd cannot tell a closed string from an unterminated one —
// both run to len(s).)
func closedQuote(s string, q byte) bool {
	for i := 1; i < len(s); i++ {
		if s[i] != q {
			continue
		}
		if i+1 < len(s) && s[i+1] == q {
			i++ // doubled: an escaped quote
			continue
		}
		return i == len(s)-1
	}
	return false
}

// unquotePragmaArg strips one level of '...' or "..." quoting, undoubling
// the quote character inside.
func unquotePragmaArg(arg string) string {
	if q := arg[0]; (q == '\'' || q == '"') && len(arg) >= 2 {
		return strings.ReplaceAll(arg[1:len(arg)-1], string(q)+string(q), string(q))
	}
	return arg
}

// pragmaValueSets holds the accepted values of the pragmas whose invalid
// values SQLite ignores without an error. Matching is case-insensitive.
var pragmaValueSets = map[string]func(string) bool{
	"journal_mode": oneOf("delete", "truncate", "persist", "memory", "wal", "off"),
	"synchronous":  oneOf("off", "normal", "full", "extra", "0", "1", "2", "3"),
	"locking_mode": oneOf("normal", "exclusive"),
	"auto_vacuum":  oneOf("none", "full", "incremental", "0", "1", "2"),
	"temp_store":   oneOf("default", "file", "memory", "0", "1", "2"),
	"secure_delete": func(s string) bool {
		return isPragmaBool(s) || strings.EqualFold(s, "fast")
	},
	"writable_schema": func(s string) bool {
		return isPragmaBool(s) || strings.EqualFold(s, "reset")
	},
	"busy_timeout":              isPragmaInt,
	"cache_size":                isPragmaInt,
	"foreign_keys":              isPragmaBool,
	"recursive_triggers":        isPragmaBool,
	"defer_foreign_keys":        isPragmaBool,
	"ignore_check_constraints":  isPragmaBool,
	"case_sensitive_like":       isPragmaBool,
	"query_only":                isPragmaBool,
	"automatic_index":           isPragmaBool,
	"cell_size_check":           isPragmaBool,
	"legacy_alter_table":        isPragmaBool,
	"reverse_unordered_selects": isPragmaBool,
	"trusted_schema":            isPragmaBool,
}

func oneOf(vals ...string) func(string) bool {
	return func(s string) bool {
		for _, v := range vals {
			if strings.EqualFold(s, v) {
				return true
			}
		}
		return false
	}
}

var isPragmaBool = oneOf("1", "0", "on", "off", "true", "false", "yes", "no")

func isPragmaInt(s string) bool {
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

// singleStatement reports whether sql holds at most one SQL statement: after
// the ';' that ends the first statement there may only be whitespace, further
// semicolons and comments. Ported from modernc.org/sqlite (strictpragma.go).
//
// It is lexical on purpose. Preparing the text to let SQLite find the tail
// would compile the statements it is meant to reject, and some PRAGMAs take
// effect while they compile. The rules are those of SQLite's tokenizer:
// '...', "..." and `...` quote with the quote character doubled as the only
// escape, [...] quotes with no escape, -- comments run to the end of the line
// and /* comments to */, where a /* with nothing after it is not a comment but
// a slash and a star. An unterminated quote or comment swallows the rest of
// the text, which SQLite rejects as a single malformed statement.
func singleStatement(sql string) bool {
	// SQLite receives the text as a C string and sees nothing past a NUL.
	if i := strings.IndexByte(sql, 0); i >= 0 {
		sql = sql[:i]
	}

	end := statementEnd(sql)
	if end < 0 {
		return true
	}

	for i := end + 1; i < len(sql); {
		switch c := sql[i]; {
		// Not \v: SQLite accepts it only inside a run of other whitespace,
		// and rejecting it everywhere errs on the safe side.
		case c == ';' || c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r':
			i++
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			i = lineCommentEnd(sql, i)
		case c == '/' && i+2 < len(sql) && sql[i+1] == '*':
			i = blockCommentEnd(sql, i)
		default:
			return false
		}
	}
	return true
}

// statementEnd returns the index of the ';' that ends the first statement in
// sql, or -1 if there is none.
func statementEnd(sql string) int {
	for i := 0; i < len(sql); {
		switch c := sql[i]; {
		case c == ';':
			return i
		case c == '\'' || c == '"' || c == '`':
			i = quotedEnd(sql, i, c)
		case c == '[':
			i = quotedEnd(sql, i, ']')
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			i = lineCommentEnd(sql, i)
		case c == '/' && i+2 < len(sql) && sql[i+1] == '*':
			i = blockCommentEnd(sql, i)
		default:
			i++
		}
	}
	return -1
}

// quotedEnd returns the index just past the quoted token opening at sql[i]
// and closed by close, or len(sql) if it is unterminated. A doubled close
// character escapes itself, except for [...], which has no escape.
func quotedEnd(sql string, i int, close byte) int {
	for j := i + 1; j < len(sql); j++ {
		if sql[j] != close {
			continue
		}
		if close != ']' && j+1 < len(sql) && sql[j+1] == close {
			j++
			continue
		}
		return j + 1
	}
	return len(sql)
}

// lineCommentEnd returns the index just past the -- comment opening at
// sql[i], including its newline.
func lineCommentEnd(sql string, i int) int {
	for j := i + 2; j < len(sql); j++ {
		if sql[j] == '\n' {
			return j + 1
		}
	}
	return len(sql)
}

// blockCommentEnd returns the index just past the /* comment opening at
// sql[i].
func blockCommentEnd(sql string, i int) int {
	for j := i + 2; j+1 < len(sql); j++ {
		if sql[j] == '*' && sql[j+1] == '/' {
			return j + 2
		}
	}
	return len(sql)
}
