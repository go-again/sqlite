package fts

import (
	"strconv"
	"strings"
)

// Query is the interface implemented by every FTS5 MATCH expression builder
// in this package. Calling build() produces the string passed as the
// right-hand side of `MATCH ?` — escaping and grouping are handled here so
// callers don't have to think about FTS5's quoting rules.
//
// Raw lets you fall through to FTS5's native syntax when the builder doesn't
// cover something you need (e.g. column filters in legacy spelling).
type Query interface {
	Build() string
}

// Raw lets you pass an FTS5 MATCH expression verbatim. The string is bound
// as a parameter, so SQL injection is not a concern; FTS5-level injection is
// up to the caller.
func Raw(s string) Query { return rawQ(s) }

type rawQ string

func (r rawQ) Build() string { return string(r) }

// Term matches the text s, normally a single token. s is double-quoted, so FTS5
// operators and special characters in it are plain text; if it holds several
// tokens ("a-b", "brown fox") they must be adjacent, as in a [Phrase]. An s with
// no token characters, such as "" or "-", is not an error: it matches nothing by
// itself, and [Near] ignores it among other terms.
func Term(s string) Query { return termQ(s) }

type termQ string

func (t termQ) Build() string {
	return ftsQuoteTerm(string(t))
}

// Phrase matches an exact ordered sequence of tokens (FTS5 "phrase").
//
// All tokens are joined inside a single pair of double-quotes so FTS5 treats
// them as one phrase — adjacency required. (Separate quoted tokens would be
// implicitly AND-ed instead, which is what Term + Term gives you.)
// Zero tokens, or tokens with no token characters, match nothing; that is
// not an error.
func Phrase(tokens ...string) Query { return phraseQ(tokens) }

type phraseQ []string

func (p phraseQ) Build() string {
	return ftsQuoteTerm(strings.Join(p, " "))
}

// Prefix matches any token beginning with s — FTS5's `"s"*` syntax. Like
// [Phrase], s is quoted and tokenized, so FTS5 operators and special characters
// in it are plain text, and only its last token is matched as a prefix:
// Prefix("a-b") matches the token "a" followed by a token beginning with "b".
// The same goes for words separated by spaces; to find them anywhere in the
// row, combine them: And(Term("quick"), Prefix("fo")). An s with several tokens
// is a phrase to FTS5 and needs an index with [DetailFull]. An s with no token
// characters, such as "" or "-", matches nothing; it is not an error.
func Prefix(s string) Query { return prefixQ(s) }

type prefixQ string

func (p prefixQ) Build() string {
	// The star goes outside the quotes: inside, it is just another character
	// for the tokenizer to drop.
	return ftsQuoteTerm(string(p)) + "*"
}

// And combines sub-queries with FTS5's AND operator (default conjunction).
// With no sub-queries it matches nothing; that is not an error.
func And(qs ...Query) Query { return andQ(qs) }

type andQ []Query

func (a andQ) Build() string {
	if len(a) == 0 {
		return matchNothing
	}
	parts := make([]string, len(a))
	for i, q := range a {
		parts[i] = "(" + q.Build() + ")"
	}
	return strings.Join(parts, " AND ")
}

// Or combines sub-queries with FTS5's OR operator. With no sub-queries it
// matches nothing; that is not an error.
func Or(qs ...Query) Query { return orQ(qs) }

type orQ []Query

func (o orQ) Build() string {
	if len(o) == 0 {
		return matchNothing
	}
	parts := make([]string, len(o))
	for i, q := range o {
		parts[i] = "(" + q.Build() + ")"
	}
	return strings.Join(parts, " OR ")
}

// Not yields a NOT clause: positive AND NOT negatives. If you only have
// negatives, FTS5 returns no rows (matches no documents) — typically not what
// you want, so the API requires a positive.
func Not(positive Query, negatives ...Query) Query {
	return notQ{pos: positive, neg: negatives}
}

type notQ struct {
	pos Query
	neg []Query
}

func (n notQ) Build() string {
	if len(n.neg) == 0 {
		return n.pos.Build()
	}
	negs := make([]string, len(n.neg))
	for i, q := range n.neg {
		negs[i] = "(" + q.Build() + ")"
	}
	return "(" + n.pos.Build() + ") NOT (" + strings.Join(negs, " OR ") + ")"
}

// Near matches terms appearing within `distance` tokens of each other in any
// order. FTS5 default distance is 10 if you pass 0. With no terms it matches
// nothing; that is not an error.
func Near(distance int, terms ...string) Query {
	return nearQ{dist: distance, terms: terms}
}

type nearQ struct {
	dist  int
	terms []string
}

func (n nearQ) Build() string {
	if len(n.terms) == 0 {
		return matchNothing // NEAR() is an FTS5 syntax error
	}
	quoted := make([]string, len(n.terms))
	for i, t := range n.terms {
		quoted[i] = ftsQuoteTerm(t)
	}
	if n.dist <= 0 {
		return "NEAR(" + strings.Join(quoted, " ") + ")"
	}
	return "NEAR(" + strings.Join(quoted, " ") + ", " + strconv.Itoa(n.dist) + ")"
}

// Column scopes a sub-query to a specific column of the FTS5 table —
// FTS5's `column : query` syntax. The name is double-quoted, so FTS5
// operators and special characters in it are plain text: a name that is not
// a column of the table is an error from FTS5 ("no such column"), never a
// different query.
func Column(name string, q Query) Query {
	return columnQ{col: name, q: q}
}

type columnQ struct {
	col string
	q   Query
}

func (c columnQ) Build() string {
	return ftsQuoteTerm(c.col) + ": (" + c.q.Build() + ")"
}

// ColumnSet scopes a sub-query to a SET of columns — FTS5's `{col1 col2} : query`
// syntax, the multi-column form of [Column]. Like Column, each name is
// double-quoted. An empty set of columns matches nothing; that is not an
// error.
func ColumnSet(cols []string, q Query) Query {
	return columnSetQ{cols: cols, q: q}
}

type columnSetQ struct {
	cols []string
	q    Query
}

func (c columnSetQ) Build() string {
	if len(c.cols) == 0 {
		return matchNothing
	}
	quoted := make([]string, len(c.cols))
	for i, col := range c.cols {
		quoted[i] = ftsQuoteTerm(col)
	}
	return "{" + strings.Join(quoted, " ") + "} : (" + c.q.Build() + ")"
}

// InitialToken matches s only when it is the FIRST token of a column — FTS5's
// `^token` syntax. Use it for anchored "column starts with" matches.
func InitialToken(s string) Query { return initialQ(s) }

type initialQ string

func (t initialQ) Build() string {
	return "^" + ftsQuoteTerm(string(t))
}

// matchNothing is the query for an empty combination: an empty quoted string,
// which has no tokens and so matches no row, where an empty AND, OR, NEAR or
// column set would be an FTS5 syntax error.
const matchNothing = `""`

// ftsQuoteTerm wraps a term in double-quotes for FTS5, doubling any embedded
// double-quote characters. This lets us pass arbitrary user input without
// worrying about FTS5 operator keywords getting interpreted. A NUL becomes a
// space: FTS5 reads the query as a C string, so it would cut the query short.
func ftsQuoteTerm(s string) string {
	return `"` + ftsEscaper.Replace(s) + `"`
}

var ftsEscaper = strings.NewReplacer(`"`, `""`, "\x00", " ")
