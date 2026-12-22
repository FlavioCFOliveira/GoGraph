package cyphergen

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// reserved holds the openCypher 9 reserved words and the keywords GoGraph's
// grammar treats as such (Cypher.g4 ReservedWord, plus CALL, YIELD and the
// quantifier and DDL words). A schema token equal to one of them, compared
// upper-case, is written in backticks.
var reserved = func() map[string]struct{} {
	words := []string{
		"ALL", "ASC", "ASCENDING", "BY", "CREATE", "DELETE", "DESC", "DESCENDING", "DETACH", "EXISTS",
		"LIMIT", "MATCH", "MERGE", "ON", "OPTIONAL", "ORDER", "REMOVE", "RETURN", "SET", "SKIP",
		"WHERE", "WITH", "UNION", "UNWIND", "AND", "AS", "CONTAINS", "DISTINCT", "ENDS", "IN", "IS",
		"NOT", "OR", "STARTS", "XOR", "CASE", "ELSE", "END", "THEN", "WHEN", "NULL", "TRUE", "FALSE",
		"CONSTRAINT", "DO", "FOR", "REQUIRE", "UNIQUE", "MANDATORY", "SCALAR", "OF", "ADD", "DROP",
		"CALL", "YIELD", "COUNT", "FILTER", "EXTRACT", "ANY", "NONE", "SINGLE", "FOREACH", "INDEX",
		"USING", "LOAD", "CSV", "PERIODIC", "COMMIT", "REDUCE", "SHORTESTPATH", "ALLSHORTESTPATHS",
	}
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[w] = struct{}{}
	}
	return m
}()

// simpleIdent reports whether s is an UnescapedSymbolicName in ASCII: a
// letter or underscore followed by letters, digits and underscores.
func simpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// quoteName returns s as an EscapedSymbolicName: in backticks, a backtick
// inside doubled.
func quoteName(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}

// ident returns the schema token s as Cypher text: bare when it is a simple
// identifier that is not a reserved word, otherwise in backticks; always in
// backticks when force is set.
func ident(s string, force bool) string {
	if !force && simpleIdent(s) {
		if _, ok := reserved[strings.ToUpper(s)]; !ok {
			return s
		}
	}
	return quoteName(s)
}

// quoteString returns s as a single-quoted Cypher StringLiteral. Backslash
// and quote are escaped, the control characters with an escape of their own
// use it, and every other control character, U+007F and an invalid byte are
// written as \uXXXX (an invalid byte as U+FFFD).
func quoteString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, c := range s {
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if c < 0x20 || c == 0x7F || c == utf8.RuneError {
				fmt.Fprintf(&b, `\u%04X`, c)
				continue
			}
			b.WriteRune(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// intLit returns i as Cypher text. A negative value is a unary minus applied
// to its magnitude, which for math.MinInt64 is the one literal openCypher
// admits beyond math.MaxInt64.
func intLit(i int64) string {
	return strconv.FormatInt(i, 10)
}

// floatLit returns f as Cypher text: for a finite value an
// ExponentDecimalReal whose mantissa always holds a '.' (GoGraph's lexer
// reads "1e5" as the integer 1 followed by "e5") and whose exponent has no
// '+' (the grammar admits only '-'); for NaN and the infinities, which have
// no literal, a parenthesised division.
func floatLit(f float64) string {
	switch {
	case math.IsNaN(f):
		return "(0.0 / 0.0)"
	case math.IsInf(f, 1):
		return "(1.0 / 0.0)"
	case math.IsInf(f, -1):
		return "(-1.0 / 0.0)"
	}
	mant, exp, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
	if !strings.Contains(mant, ".") {
		mant += ".0"
	}
	return mant + "e" + strings.TrimPrefix(exp, "+")
}

// printable returns s without the runes an identifier in backticks should
// not hold: control characters, U+FFFD and the non-characters U+FFFE and
// U+FFFF. An empty result becomes "x".
func printable(s string) string {
	out := strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || c == utf8.RuneError || c == 0xFFFE || c == 0xFFFF {
			return -1
		}
		return c
	}, s)
	if out == "" {
		return "x"
	}
	return out
}
