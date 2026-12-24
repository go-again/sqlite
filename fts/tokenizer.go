package fts

import (
	"fmt"
	"strings"
)

// Tokenizer is the interface every FTS5 tokenizer configuration implements.
// encode returns the value of the FTS5 `tokenize=` option as it should appear
// in CREATE VIRTUAL TABLE, including any single-quote escaping required by
// the FTS5 grammar.
//
// The encode method is unexported on purpose: the Tokenizer set is closed
// to the four built-ins shipped here ([Unicode61], [Ascii], [Porter],
// [Trigram]) — the ones FTS5 itself supports. External implementations
// would be silently ignored by FTS5, so we keep the type sealed.
type Tokenizer interface {
	encode() string
}

// Unicode61 is FTS5's default tokenizer — Unicode-aware, case-folding, and
// configurable. See https://www.sqlite.org/fts5.html section 4.3.4.
type Unicode61 struct {
	// RemoveDiacritics picks how diacritics are removed from Latin-script
	// characters: 1 removes them except from a character that a single code
	// point encodes with more than one diacritic, and 2 removes them all.
	// Zero leaves FTS5's default, which is 1. To keep diacritics, set
	// KeepDiacritics instead.
	RemoveDiacritics int

	// KeepDiacritics keeps diacritics, so "café" and "cafe" are different
	// tokens (FTS5's remove_diacritics 0). It can't be combined with a
	// non-zero RemoveDiacritics.
	KeepDiacritics bool

	// Categories overrides which Unicode categories are considered token
	// characters. The empty string keeps FTS5's default ("L* N* Co").
	Categories string

	// Tokenchars adds a list of additional characters to treat as token
	// characters (e.g. "@.").
	Tokenchars string

	// Separators adds a list of additional characters to treat as
	// non-token characters.
	Separators string
}

func (u Unicode61) encode() string {
	var args []string
	args = append(args, "unicode61")
	switch {
	case u.KeepDiacritics:
		args = append(args, "remove_diacritics", "0")
	case u.RemoveDiacritics != 0:
		args = append(args, "remove_diacritics", fmt.Sprintf("%d", u.RemoveDiacritics))
	}
	if u.Categories != "" {
		args = append(args, "categories", quoteFTSArg(u.Categories))
	}
	if u.Tokenchars != "" {
		args = append(args, "tokenchars", quoteFTSArg(u.Tokenchars))
	}
	if u.Separators != "" {
		args = append(args, "separators", quoteFTSArg(u.Separators))
	}
	return wrapTokenize(strings.Join(args, " "))
}

// Ascii is FTS5's plain-ASCII tokenizer. Equivalent to unicode61 with
// remove_diacritics=2 and categories restricted to ASCII letters/digits,
// but cheaper. See https://www.sqlite.org/fts5.html section 4.3.4.
type Ascii struct {
	// Tokenchars adds characters to treat as token characters.
	Tokenchars string
	// Separators adds characters to treat as separators.
	Separators string
}

func (a Ascii) encode() string {
	var args []string
	args = append(args, "ascii")
	if a.Tokenchars != "" {
		args = append(args, "tokenchars", quoteFTSArg(a.Tokenchars))
	}
	if a.Separators != "" {
		args = append(args, "separators", quoteFTSArg(a.Separators))
	}
	return wrapTokenize(strings.Join(args, " "))
}

// Porter wraps a base tokenizer with Porter stemming so that "running",
// "runs", "ran" collapse to a common stem. Base typically holds a
// Unicode61 or Ascii config; nil Base means use Porter over FTS5's default
// (unicode61).
//
// See https://www.sqlite.org/fts5.html section 4.3.3.
type Porter struct {
	Base Tokenizer
}

func (p Porter) encode() string {
	if p.Base == nil {
		return "'porter'"
	}
	// FTS5 expects "porter <inner-tokenize-config>" with the inner config
	// inlined — i.e. without the outer single-quote delimiters that the
	// standalone form produces. Strip only those two delimiter bytes; any
	// interior '' that wrapTokenize doubled stays doubled, which is exactly
	// what the re-wrap below needs (the result is one valid SQL literal).
	inner := p.Base.encode()
	inner = strings.TrimPrefix(strings.TrimSuffix(inner, "'"), "'")
	return "'porter " + inner + "'"
}

// Trigram is FTS5's trigram tokenizer (SQLite >= 3.34). Tokens are
// overlapping 3-character windows, which makes substring search and LIKE-
// style queries efficient.
//
// See https://www.sqlite.org/fts5.html section 4.3.5.
type Trigram struct {
	// CaseSensitive controls whether to fold case before tokenizing.
	CaseSensitive bool
}

func (tg Trigram) encode() string {
	if tg.CaseSensitive {
		return "'trigram case_sensitive 1'"
	}
	return "'trigram'"
}

// quoteFTSArg quotes a tokenizer argument for the spec inside an FTS5
// tokenize= option. FTS5 splits that spec into arguments itself and accepts
// only single quotes there (a double-quoted argument is a parse error in the
// tokenize directive), so the value is single-quoted with any embedded single
// quote doubled. [wrapTokenize] then doubles every single quote again for the
// SQL literal around the whole spec.
func quoteFTSArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// wrapTokenize renders an assembled FTS5 tokenizer spec as the SQL single-
// quoted string literal the tokenize= option requires. It doubles any
// embedded single quote so a quote inside a caller-supplied tokenchars /
// separators / categories value cannot terminate the literal early — the
// string-literal breakout this closes. quoteFTSArg handles the quoting FTS5
// reads inside the spec; this handles the SQL literal around it.
func wrapTokenize(spec string) string {
	return "'" + strings.ReplaceAll(spec, "'", "''") + "'"
}

// validateTokenizer rejects a Unicode61 diacritics setting FTS5 has no value
// for, and caller-supplied tokenizer arguments that contain a NUL byte.
// wrapTokenize neutralizes the single-quote breakout, but a NUL still
// truncates the generated SQL at the libc.CString boundary (SQLite reads it
// as a C string), so it must be refused up front rather than silently
// corrupting the CREATE VIRTUAL TABLE. The tokenizer set is closed, so a type
// switch covers every free-form field. Control bytes other than NUL are left
// alone — e.g. a tab is a legitimate separator.
func validateTokenizer(t Tokenizer) error {
	check := func(field, v string) error {
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("tokenizer %s value contains a NUL byte", field)
		}
		return nil
	}
	switch tk := t.(type) {
	case Unicode61:
		if tk.RemoveDiacritics < 0 || tk.RemoveDiacritics > 2 {
			return fmt.Errorf("tokenizer RemoveDiacritics %d is not 0, 1 or 2", tk.RemoveDiacritics)
		}
		if tk.KeepDiacritics && tk.RemoveDiacritics != 0 {
			return fmt.Errorf("tokenizer KeepDiacritics and RemoveDiacritics %d contradict each other", tk.RemoveDiacritics)
		}
		for _, f := range []struct{ name, val string }{
			{"categories", tk.Categories}, {"tokenchars", tk.Tokenchars}, {"separators", tk.Separators},
		} {
			if err := check(f.name, f.val); err != nil {
				return err
			}
		}
	case Ascii:
		for _, f := range []struct{ name, val string }{
			{"tokenchars", tk.Tokenchars}, {"separators", tk.Separators},
		} {
			if err := check(f.name, f.val); err != nil {
				return err
			}
		}
	case Porter:
		if tk.Base != nil {
			return validateTokenizer(tk.Base)
		}
	}
	return nil
}
