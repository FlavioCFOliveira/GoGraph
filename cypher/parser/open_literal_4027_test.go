package parser_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNothingHidesNestingFromTheGuard_4027: the guard before the parser took the text
// after an open backtick for a name and counted no bracket in it, while the lexer read
// it as code. 400,000 parentheses then overflowed the stack, which ends the process.
// Every statement here must come back from ParseStatement and from ParseStrict, and one
// whose text never ends, or is code, with an error. Some of those with an end hold the
// brackets in a literal, which is no nesting.
func TestNothingHidesNestingFromTheGuard_4027(t *testing.T) {
	testfw.Begin(t)
	openers := []string{
		"RETURN `", "RETURN '", `RETURN "`, "RETURN /*", "RETURN 1 /*", "RETURN 1 //\r", "RETURN 1 //\n",
		"RETURN `a``", "RETURN 'a\n' + ", "RETURN \"a\n\" + ", `RETURN '\q' + `, `RETURN "\q" + `, `RETURN "\q`, `RETURN '\'`,
		"MATCH (n:`", "RETURN shortestPath(`", "CALL `", "RETURN exists(`", "CREATE INDEX `",
	}
	for _, open := range openers {
		for _, deep := range []string{"(", "[", "{", "CASE ", "NOT ", "shortestPath(", "((a)-->"} {
			for _, end := range []string{"", "'", `"`, "`", "*/"} {
				q := open + strings.Repeat(deep, 400_000/len(deep)) + end
				if _, _, err := parser.ParseStatement(q); err == nil && end == "" {
					t.Errorf("ParseStatement(%q...%q) accepts %d levels", open, end, 400_000/len(deep))
				}
				if _, errs := parser.ParseStrict(q); len(errs) == 0 && end == "" {
					t.Errorf("ParseStrict(%q...%q) accepts %d levels", open, end, 400_000/len(deep))
				}
			}
		}
	}
}

// TestOpenLiteralIsNamed_4027 pins the error of a text that never ends, with its place.
func TestOpenLiteralIsNamed_4027(t *testing.T) {
	testfw.Begin(t)
	for q, want := range map[string]parser.ParseError{
		"RETURN `a":            {Line: 1, Column: 7, OffendingToken: "`", Message: "unterminated escaped name"},
		"RETURN 1,\n é 'a\\'b": {Line: 2, Column: 3, OffendingToken: "'", Message: "unterminated string literal"},
		`RETURN "a`:            {Line: 1, Column: 7, OffendingToken: `"`, Message: "unterminated string literal"},
		"RETURN 1 /* a":        {Line: 1, Column: 9, OffendingToken: "/*", Message: "unterminated comment"},
	} {
		_, _, err := parser.ParseStatement(q)
		var got *parser.ParseError
		if !errors.As(err, &got) || got.Line != want.Line || got.Column != want.Column || got.OffendingToken != want.OffendingToken || got.Message != want.Message {
			t.Errorf("%q: %v, want %+v", q, err, want)
		}
	}
	for _, q := range []string{"RETURN 1 // open `(", "RETURN '`' AS a", "RETURN 1 AS `a``b`", "RETURN '\\'' AS a /* ' */"} {
		if _, _, err := parser.ParseStatement(q); err != nil {
			t.Errorf("%q: %v, want it accepted", q, err)
		}
	}
}
