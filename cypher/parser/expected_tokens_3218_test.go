package parser

// expected_tokens_3218_test.go — rmp #3218: the expected-token set a parse
// error reports names only tokens that can follow at the error position.
//
// tokenSetNames read antlr4-go's half-open Interval as closed and so added,
// after every expected interval, the token whose type follows it in the
// vocabulary: `MATCH (n RETURN n` listed 'YIELD', 'DESC', 'ON', 'ORDER', … The
// test checks every reported token by splicing a spelling of it in at the
// error position: a token that can follow there moves the parse past that
// position. A no-viable-alternative error reports no set at all: its set is
// the one of the decision prediction could not resolve, which may start tokens
// before the error position (`MATCH (n RETURN n` listed the clause keywords).
//
// Layer: short.

import (
	"errors"
	"strings"
	"testing"
)

// tokenSpelling returns source text that lexes as the token a name from the
// expected set denotes, and false for a name it cannot spell.
func tokenSpelling(name string) (string, bool) {
	if strings.HasPrefix(name, "'") && strings.HasSuffix(name, "'") && len(name) > 2 {
		return strings.Trim(name, "'"), true
	}
	switch name {
	case "ID":
		return "x", true
	case "DIGIT":
		return "1", true
	case "FLOAT":
		return "1.5", true
	case "STRING_LITERAL":
		return `"s"`, true
	case "CHAR_LITERAL":
		return "'c'", true
	case "ESC_LITERAL":
		return "`e`", true
	}
	return "", false
}

func TestExpectedTokensCanFollow_3218(t *testing.T) {
	t.Parallel()
	stmts := []string{
		"MATCH (n RETURN n",
		"MATCH (n) RETURN",
		"RETURN 1 +",
		"CREATE (n) SET",
		"MATCH (n)) RETURN n",
		"MATCH (n) RETURN n ORDER",
		"RETURN ,",
		"RETURN [1, 2",
		"RETURN CASE WHEN THEN 1 END",
		"UNWIND [1] AS",
		"FOO BAR BAZ",
		"MATCH (n) WITH n RETURN",
		"MATCH (n) WHERE",
		"RETURN 1 AS",
		"MATCH (n) RETURN n LIMIT",
	}
	checked := 0
	for _, q := range stmts {
		_, _, err := ParseStatement(q)
		var pe *ParseError
		if !errors.As(err, &pe) || pe.Line != 1 {
			t.Fatalf("%q: error %v, want a line-1 *ParseError", q, err)
		}
		if strings.HasPrefix(pe.Message, "no viable alternative") {
			if len(pe.Expected) != 0 {
				t.Errorf("%q: a no-viable-alternative error reports %v; want no set", q, pe.Expected)
			}
			continue
		}
		if len(pe.Expected) == 0 {
			t.Fatalf("%q: no expected set; the test would prove nothing", q)
		}
		checked++
		col := pe.Column
		runes := []rune(q)
		if col > len(runes) {
			t.Fatalf("%q: error column %d is past the input", q, col)
		}
		for _, name := range pe.Expected {
			spelt, ok := tokenSpelling(name)
			if !ok {
				continue
			}
			// A space before the spelling keeps it from gluing onto the
			// previous token, so the spliced token starts at column col+1.
			probe := string(runes[:col]) + " " + spelt + " " + string(runes[col:])
			_, _, perr := ParseStatement(probe)
			var ppe *ParseError
			if errors.As(perr, &ppe) && ppe.Line == 1 && ppe.Column <= col+1 {
				t.Errorf("%q: expected token %s cannot follow at column %d: %q fails at %d:%d",
					q, name, col, probe, ppe.Line, ppe.Column)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("only %d statements reported a set to check; the test proves too little", checked)
	}
}
