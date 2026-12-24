package csv

import (
	"strconv"
	"strings"

	"gosqlite.org/internal/sqlid"
)

// buildSchema generates the `CREATE TABLE x(...)` DDL used when the
// caller didn't supply an explicit schema. Column names come from the
// header row (if header=on), else are c1, c2, c3, …. Every column is
// declared TEXT — without an explicit schema we don't know better and
// SQLite's affinity rules will coerce on the SELECT side.
func buildSchema(header bool, columns int, row []string) string {
	if 0 <= columns && columns < len(row) {
		row = row[:columns]
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE x(")
	sep := ""
	for i, f := range row {
		b.WriteString(sep)
		// A NUL in a header cell would truncate the generated DDL at the
		// libc.CString boundary (a malformed CREATE TABLE); fall back to the
		// positional name instead, same as an empty cell.
		if header && f != "" && strings.IndexByte(f, 0) < 0 {
			b.WriteString(quoteIdent(f))
		} else {
			b.WriteByte('c')
			b.WriteString(strconv.Itoa(i + 1))
		}
		b.WriteString(" TEXT")
		sep = ","
	}
	for i := len(row); i < columns; i++ {
		b.WriteString(sep)
		b.WriteByte('c')
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(" TEXT")
		sep = ","
	}
	b.WriteByte(')')
	return b.String()
}

// affinity is the SQLite column affinity of one column in an explicit
// schema. cursor.Column converts a cell the way SQLite would when storing
// it in a column of that affinity.
type affinity int

const (
	affinityBlob affinity = iota // no declared type, or BLOB: the cell stays TEXT
	affinityText
	affinityNumeric
	affinityInteger
	affinityReal
)

// parseAffinities assigns an affinity to each column of a CREATE TABLE
// statement. It is not a full DDL parser: it splits the column list at
// top-level commas (honoring quotes and parentheses), skips table
// constraints, drops each column's name, and applies SQLite's affinity
// rules to the declared type that follows.
func parseAffinities(schema string) []affinity {
	open := strings.IndexByte(schema, '(')
	close := strings.LastIndexByte(schema, ')')
	if open < 0 || close < 0 || close < open {
		return nil
	}
	cols := splitColumns(schema[open+1 : close])
	out := make([]affinity, 0, len(cols))
	for _, decl := range cols {
		tokens := tokenize(decl)
		if len(tokens) == 0 || tableConstraint[strings.ToUpper(tokens[0])] {
			continue
		}
		out = append(out, affinityOf(declaredType(tokens[1:])))
	}
	return out
}

// tableConstraint holds the keywords that open a table constraint rather
// than a column definition; as bare words they can't name a column.
var tableConstraint = map[string]bool{
	"CONSTRAINT": true, "PRIMARY": true, "UNIQUE": true, "CHECK": true, "FOREIGN": true,
}

// columnConstraint holds the keywords that end a column's declared type.
var columnConstraint = map[string]bool{
	"CONSTRAINT": true, "PRIMARY": true, "NOT": true, "NULL": true, "UNIQUE": true,
	"CHECK": true, "DEFAULT": true, "COLLATE": true, "REFERENCES": true,
	"GENERATED": true, "AS": true,
}

// declaredType joins the type tokens that follow a column name, stopping
// at the first column constraint.
func declaredType(tokens []string) string {
	var b strings.Builder
	for _, tok := range tokens {
		if columnConstraint[strings.ToUpper(tok)] {
			break
		}
		b.WriteString(tok)
		b.WriteByte(' ')
	}
	return b.String()
}

// splitColumns splits a column list at commas that are outside quotes
// and parentheses.
func splitColumns(body string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(body); i++ {
		switch c := body[i]; c {
		case '"', '\'', '`', '[':
			i = skipQuoted(body, i)
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(body[start:i]))
				start = i + 1
			}
		}
	}
	if rest := strings.TrimSpace(body[start:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

// skipQuoted returns the index of the byte that closes the quoted span
// opening at s[i], where a doubled quote stands for itself. An
// unterminated span runs to the end of s.
func skipQuoted(s string, i int) int {
	closer := s[i]
	if closer == '[' {
		closer = ']'
	}
	for j := i + 1; j < len(s); j++ {
		if s[j] != closer {
			continue
		}
		if closer != ']' && j+1 < len(s) && s[j+1] == closer {
			j++
			continue
		}
		return j
	}
	return len(s) - 1
}

// tokenize splits a column definition into words, keeping each quoted
// identifier or string and each parenthesized group as one token.
func tokenize(decl string) []string {
	var out []string
	for i := 0; i < len(decl); {
		c := decl[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '"' || c == '\'' || c == '`' || c == '[':
			end := skipQuoted(decl, i)
			out = append(out, decl[i:end+1])
			i = end + 1
		case c == '(':
			depth, j := 0, i
			for ; j < len(decl); j++ {
				if decl[j] == '(' {
					depth++
				} else if decl[j] == ')' {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			out = append(out, decl[i:min(j+1, len(decl))])
			i = j + 1
		default:
			j := i
			for j < len(decl) && !strings.ContainsRune(" \t\n\r\"'`[(", rune(decl[j])) {
				j++
			}
			out = append(out, decl[i:j])
			i = j
		}
	}
	return out
}

// affinityOf applies SQLite's affinity rules, in their order, to a
// declared type: INT anywhere means INTEGER; then CHAR, CLOB or TEXT
// means TEXT; then BLOB or no type at all means BLOB; then REAL, FLOA or
// DOUB means REAL; anything else is NUMERIC.
func affinityOf(declType string) affinity {
	d := strings.ToUpper(declType)
	switch {
	case strings.Contains(d, "INT"):
		return affinityInteger
	case strings.Contains(d, "CHAR"), strings.Contains(d, "CLOB"), strings.Contains(d, "TEXT"):
		return affinityText
	case strings.Contains(d, "BLOB"), strings.TrimSpace(d) == "":
		return affinityBlob
	case strings.Contains(d, "REAL"), strings.Contains(d, "FLOA"), strings.Contains(d, "DOUB"):
		return affinityReal
	default:
		return affinityNumeric
	}
}

// quoteIdent renders a header cell as a column name. It always quotes:
// a bare name would break the DDL for any header that is an SQL keyword
// (order, group, index, ...).
func quoteIdent(name string) string { return sqlid.QuoteIdent(name) }
