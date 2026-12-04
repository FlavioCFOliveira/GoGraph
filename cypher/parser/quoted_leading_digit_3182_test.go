package parser

// quoted_leading_digit_3182_test.go — rmp #3182.
//
// openCypher 9 (tag 1.0.0-M23, grammar/basic-grammar.xml): SymbolicName
// (lines 730-733) is UnescapedSymbolicName or EscapedSymbolicName, and
// EscapedSymbolicName (lines 773-780) is "Any character except "`", enclosed
// within `backticks`" — no first-character rule. Variable (466-467) and the
// map key PropertyKeyName (639-640 → SchemaName 665-667) are SymbolicNames. The
// visitor rejected a quoted name with a leading digit in an expression atom
// ("invalid number literal") and as a map key ("map key must start with a
// letter or underscore"), because both checks looked at the decoded name.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

func TestQuotedLeadingDigitNameInEveryPosition(t *testing.T) {
	for _, tc := range []struct {
		name, query, pos, want string
	}{
		{"node variable reference", "MATCH (`1a`) RETURN `1a`", "variable", "1a"},
		{"relationship variable reference", "MATCH ()-[`1r`]->() RETURN `1r`", "variable", "1r"},
		{"path variable reference", "MATCH `1p` = (n) RETURN `1p`", "variable", "1p"},
		{"UNWIND variable reference", "UNWIND [1] AS `1x` RETURN `1x`", "variable", "1x"},
		{"WITH alias reference", "WITH 1 AS `1x` RETURN `1x`", "variable", "1x"},
		{"list comprehension variable", "RETURN [`1x` IN [1] | `1x`] AS l", "variable", "1x"},
		{"reduce variables", "RETURN reduce(`1a` = 0, `1x` IN [1] | `1a` + `1x`) AS r", "variable", "1a"},
		{"FOREACH variable", "FOREACH (`1x` IN [1] | CREATE ({k: `1x`}))", "variable", "1x"},
		{"YIELD alias reference", "CALL db.labels() YIELD label AS `1l` RETURN `1l`", "variable", "1l"},
		{"property receiver", "MATCH (`1a`) RETURN `1a`.k", "variable", "1a"},
		{"hex-shaped variable", "WITH 1 AS `0x1F` RETURN `0x1F`", "variable", "0x1F"},
		{"exponent-shaped variable", "WITH 1 AS `1e9` RETURN `1e9`", "variable", "1e9"},
		{"all-digit variable", "WITH 1 AS `123` RETURN `123`", "variable", "123"},
		{"map literal key", "RETURN {`1k`: 1} AS m", "mapkey", "1k"},
		{"node pattern key", "MATCH (n {`1k`: 1}) RETURN n", "mapkey", "1k"},
		{"relationship pattern key", "MATCH ()-[r {`1k`: 1}]->() RETURN r", "mapkey", "1k"},
		{"CREATE key", "CREATE (n {`1k`: 1})", "mapkey", "1k"},
		{"SET map key", "MATCH (n) SET n += {`1k`: 1}", "mapkey", "1k"},
		{"all-digit map key", "RETURN {`123`: 1} AS m", "mapkey", "123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.query, err)
			}
			if got := collectNames(t, q)[tc.pos]; !contains(got, tc.want) {
				t.Fatalf("Parse(%q): %s names = %q, want %q among them", tc.query, tc.pos, got, tc.want)
			}
		})
	}
}

// TestQuotedLeadingDigitIsNeverANumber pins that a quoted digit-led name stays
// a variable: the hex, exponent-float and invalid-number reinterpretations
// apply only to the unquoted token.
func TestQuotedLeadingDigitIsNeverANumber(t *testing.T) {
	for _, src := range []string{"`0x1F`", "`1e9`", "`1a`", "`1e309`"} {
		q, err := Parse("WITH 1 AS " + src + " RETURN " + src + " AS v")
		if err != nil {
			t.Fatalf("Parse(%s): %v", src, err)
		}
		ret := q.(*ast.SingleQuery).Return.Projection.Items[0].Expr
		if _, ok := ret.(*ast.Variable); !ok {
			t.Errorf("RETURN %s parsed as %T, want *ast.Variable", src, ret)
		}
	}
}

// TestUnquotedLeadingDigitStillRejected pins that the unescaped forms keep
// their openCypher errors (UnescapedSymbolicName starts with IdentifierStart).
func TestUnquotedLeadingDigitStillRejected(t *testing.T) {
	for _, bad := range []string{"RETURN {1k: 1} AS m", "MATCH (n {1k: 1}) RETURN n", "RETURN 1a AS v"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", bad)
		}
	}
	// The unquoted numeric reinterpretations still apply.
	for src, want := range map[string]string{"0x1F": "*ast.IntLiteral", "1e9": "*ast.FloatLiteral"} {
		q, err := Parse("RETURN " + src + " AS v")
		if err != nil {
			t.Fatalf("Parse(%s): %v", src, err)
		}
		ret := q.(*ast.SingleQuery).Return.Projection.Items[0].Expr
		switch ret.(type) {
		case *ast.IntLiteral, *ast.FloatLiteral:
		default:
			t.Errorf("RETURN %s parsed as %T, want %s", src, ret, want)
		}
	}
}
