package parser

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// decodeEscape decodes the escape that s, the text from a backslash of a string
// literal on, begins with. size is the length of the escape. problem says why it is not
// one, and size is then the length of the text to report.
//
// The escapes are those of openCypher's EscapedChar (1.0.0-M23, 007895af,
// grammar/basic-grammar.xml), in the case the grammar writes them in: only the case tells
// \u, a UTF-16 unit of four digits, from \U, a code point of eight. Two \u units that
// are a surrogate pair are one character. Half a pair is no character.
func decodeEscape(s string) (r rune, size int, problem string) {
	if len(s) < 2 {
		return 0, len(s), "a string literal cannot end in a backslash"
	}
	switch s[1] {
	case '\\', '\'', '"':
		return rune(s[1]), 2, ""
	case 'b':
		return '\b', 2, ""
	case 'f':
		return '\f', 2, ""
	case 'n':
		return '\n', 2, ""
	case 'r':
		return '\r', 2, ""
	case 't':
		return '\t', 2, ""
	case 'u':
		return decodeUTF16Escape(s)
	case 'U':
		cp, n := leadingHex(s[2:], 8)
		switch {
		case n < 8:
			return 0, 2 + n, `invalid unicode escape sequence: \U must be followed by exactly eight hexadecimal digits`
		case cp > unicode.MaxRune:
			return 0, 10, "invalid unicode escape sequence: the code point is beyond U+10FFFF"
		case utf16.IsSurrogate(rune(cp)):
			return 0, 10, "invalid unicode escape sequence: a surrogate is not a character"
		}
		return rune(cp), 10, ""
	}
	_, n := utf8.DecodeRuneInString(s[1:])
	return 0, 1 + n, `invalid escape sequence in a string literal: the escapes are ` +
		`\\ \' \" \b \f \n \r \t \uXXXX and \UXXXXXXXX; a backslash is written \\`
}

// decodeUTF16Escape is [decodeEscape] for a text that begins with \u.
func decodeUTF16Escape(s string) (r rune, size int, problem string) {
	unit, n := leadingHex(s[2:], 4)
	if n < 4 {
		return 0, 2 + n, `invalid unicode escape sequence: \u must be followed by exactly four hexadecimal digits`
	}
	r = rune(unit)
	if !utf16.IsSurrogate(r) {
		return r, 6, ""
	}
	if low, ok := strings.CutPrefix(s[6:], `\u`); ok {
		if unit, n = leadingHex(low, 4); n == 4 {
			if pair := utf16.DecodeRune(r, rune(unit)); pair != unicode.ReplacementChar {
				return pair, 12, ""
			}
		}
	}
	return 0, 6, `invalid unicode escape sequence: a surrogate that is not in a pair of \u escapes, high then low`
}

// leadingHex returns the value of the hexadecimal digits, at most limit, that s begins
// with, and their number. limit is at most 8.
func leadingHex(s string, limit int) (v uint32, n int) {
	for n < limit && n < len(s) && isHex(s[n]) {
		n++
	}
	u, _ := strconv.ParseUint(s[:n], 16, 32) // only n = 0 fails, and gives 0
	return uint32(u), n
}

// validateEscapes returns the error, with its place, of the first escape in a string
// literal of query that [decodeEscape] refuses, and nil when there is none. Between
// backticks and in comments a backslash is a character like any other. query is closed
// ([checkClosed]).
//
// It reads the text as written, because the lexer reads one that the normalizers have
// changed, and would report a wrong escape as a literal that does not end.
func validateEscapes(query string) error {
	if strings.IndexByte(query, '\\') < 0 {
		return nil
	}
	state, quote := stateNormal, byte(0)
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch state {
		case stateNormal:
			switch {
			case c == '\'' || c == '"':
				state, quote = stateSingle, c
			case c == '`':
				state = stateBacktick
			case c == '/' && i+1 < len(query) && query[i+1] == '/':
				state = stateLineComment
				i++
			case c == '/' && i+1 < len(query) && query[i+1] == '*':
				state = stateBlockComment
				i++
			}
		case stateSingle, stateDouble:
			switch c {
			case quote:
				state = stateNormal
			case '\\':
				_, size, problem := decodeEscape(query[i:])
				if problem != "" {
					e := &ParseError{OffendingToken: query[i : i+size], Message: problem}
					e.Line, e.Column = lineColumn(query, i)
					return e
				}
				i += size - 1
			}
		case stateBacktick:
			if c == '`' {
				state = stateNormal
			}
		case stateLineComment:
			if c == '\n' || c == '\r' {
				state = stateNormal
			}
		case stateBlockComment:
			if c == '*' && i+1 < len(query) && query[i+1] == '/' {
				state = stateNormal
				i++
			}
		}
	}
	return nil
}

// lineColumn returns the place of the byte at offset as [ParseError] counts it: lines from
// 1, and characters of the line from 0.
func lineColumn(query string, offset int) (line, column int) {
	before := query[:offset]
	return 1 + strings.Count(before, "\n"),
		utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:])
}

// unquoteString returns the text that raw, a string literal with its quotes, denotes. Text
// without quotes is returned as it is.
func unquoteString(raw string) (string, error) {
	if len(raw) < 2 || (raw[0] != '\'' && raw[0] != '"') {
		return raw, nil
	}
	rest := raw[1 : len(raw)-1]
	var b strings.Builder
	b.Grow(len(rest))
	for {
		i := strings.IndexByte(rest, '\\')
		if i < 0 {
			b.WriteString(rest)
			return b.String(), nil
		}
		b.WriteString(rest[:i])
		r, size, problem := decodeEscape(rest[i:])
		if problem != "" {
			return "", fmt.Errorf("%s: %s", rest[i:i+size], problem)
		}
		b.WriteRune(r)
		rest = rest[i+size:]
	}
}
