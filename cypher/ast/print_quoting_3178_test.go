package ast_test

// print_quoting_3178_test.go — rmp #3178.
//
// ast.Print wrote every name bare, so a name that needs backtick quoting — one
// with a space, an escaped backtick, the empty name, a keyword — printed as text
// that did not re-parse, or re-parsed to a different query. These tests pin the
// round trip Parse → Print → Parse for such names in every identifier position
// the printer emits.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
)

// identifierPositions are queries with one %[1]s placeholder per identifier
// position; every occurrence receives the same quoted name.
var identifierPositions = []struct{ name, query string }{
	{"node variable", "MATCH (%[1]s) RETURN %[1]s"},
	{"label", "MATCH (n:%[1]s) RETURN n"},
	{"relationship variable", "MATCH ()-[%[1]s]->() RETURN %[1]s"},
	{"relationship type", "MATCH ()-[r:%[1]s|%[1]s]-() RETURN r"},
	{"property lookup", "MATCH (n) RETURN n.%[1]s"},
	{"node pattern map key", "MATCH (n {%[1]s: 1}) RETURN n"},
	{"relationship pattern map key", "MATCH ()-[r {%[1]s: 'x'}]->() RETURN r"},
	{"map literal key", "RETURN {%[1]s: 1} AS m"},
	{"alias", "RETURN 1 AS %[1]s"},
	{"UNWIND variable", "UNWIND [1] AS %[1]s RETURN %[1]s"},
	{"path variable", "MATCH %[1]s = (a)-->(b) RETURN %[1]s"},
	{"list comprehension variable", "RETURN [%[1]s IN [1] WHERE %[1]s > 0 | %[1]s] AS l"},
	{"pattern comprehension variable", "MATCH (a) RETURN [%[1]s = (a)-->() | %[1]s] AS l"},
	{"reduce variables", "RETURN reduce(%[1]s = 0, x IN [1] | %[1]s + x) AS r"},
	{"reduce element variable", "RETURN reduce(acc = 0, %[1]s IN [1] | acc + %[1]s) AS r"},
	{"map projection keys", "MATCH (n) RETURN n {.%[1]s, %[1]s: 1} AS m"},
	{"map projection subject", "MATCH (%[1]s) RETURN %[1]s {.k} AS m"},
	{"label predicate", "MATCH (n) WHERE n:%[1]s RETURN n"},
	{"SET label", "MATCH (n) SET n:%[1]s"},
	{"SET property key", "MATCH (n) SET n.%[1]s = 1"},
	{"REMOVE label", "MATCH (n) REMOVE n:%[1]s"},
	{"parameter", "RETURN $%[1]s AS p"},
	{"FOREACH variable", "FOREACH (%[1]s IN [1] | CREATE ({k: %[1]s}))"},
	{"CALL procedure and YIELD", "CALL ns.%[1]s() YIELD %[1]s AS y RETURN y"},
	{"YIELD alias", "CALL ns.p() YIELD x AS %[1]s RETURN %[1]s"},
	{"function name", "RETURN %[1]s.f(1) AS r"},
}

// quotedNames are names that are not valid unescaped identifiers, written in
// their escaped spelling. Each must print quoted.
var quotedNames = []struct{ name, spelled string }{
	{"space", "`a b`"},
	{"doubled backtick", "`a``b`"},
	{"empty", "``"},
	{"leading and trailing backtick", "```x```"},
	{"keyword", "`yield`"},
}

// assertRoundTrip parses q, prints it, parses the output and asserts the two
// ASTs are equal ignoring positions.
func assertRoundTrip(t *testing.T, q string) {
	t.Helper()
	original, err := parser.Parse(q)
	if err != nil {
		t.Fatalf("Parse(%q): %v", q, err)
	}
	printed := ast.Print(original)
	reparsed, err := parser.Parse(printed)
	if err != nil {
		t.Fatalf("Parse(Print(Parse(%q))): %v; printed=%q", q, err, printed)
	}
	if !ASTEqual(original, reparsed) {
		t.Fatalf("round-trip mismatch for %q: printed=%q", q, printed)
	}
}

func TestPrint_QuotesNamesInEveryIdentifierPosition(t *testing.T) {
	t.Parallel()
	for _, pos := range identifierPositions {
		for _, n := range quotedNames {
			q := fmt.Sprintf(pos.query, n.spelled)
			t.Run(pos.name+"/"+n.name, func(t *testing.T) {
				t.Parallel()
				assertRoundTrip(t, q)
			})
		}
	}
}

// TestPrint_QuotedNameSpelling pins the exact output: a name that needs quoting
// is enclosed in backticks with each inner backtick doubled, and a valid
// identifier stays bare.
func TestPrint_QuotedNameSpelling(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"MATCH (n:`a b`) RETURN n", "MATCH (n:`a b`) RETURN n"},
		{"MATCH (n) RETURN n.`a``b`", "MATCH (n) RETURN n.`a``b`"},
		{"MATCH (n:``) RETURN n", "MATCH (n:``) RETURN n"},
		{"MATCH (`n`:`L`) RETURN `n`.`k`", "MATCH (n:L) RETURN n.k"},
		{"MATCH (n) RETURN n.`match`", "MATCH (n) RETURN n.`match`"},
		{"MATCH (count) RETURN count", "MATCH (count) RETURN count"},
		{"RETURN $0 AS p", "RETURN $0 AS p"},
		{"RETURN 1 AS `1a`", "RETURN 1 AS `1a`"},
		{"CALL ns.`a``b`() YIELD x RETURN x", "CALL ns.`a``b`() YIELD x RETURN x"},
	}
	for _, c := range cases {
		q, err := parser.Parse(c.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		if got := ast.Print(q); got != c.want {
			t.Errorf("Print(Parse(%q)) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestPrint_QuotesEveryLexerKeyword round-trips a name spelled like each keyword
// of the generated lexer, in variable, label, property-key and map-key position.
// It fails when a keyword the grammar's symbol rule does not accept is printed
// bare — which is what happens if a keyword is added to CypherLexer.g4 and not
// to the printer's reservedKeywords table.
func TestPrint_QuotesEveryLexerKeyword(t *testing.T) {
	t.Parallel()
	lex := gen.NewCypherLexer(antlr.NewInputStream(""))
	keywords := 0
	for _, lit := range lex.LiteralNames {
		word := strings.Trim(lit, "'")
		if len(word) < 2 || strings.Trim(strings.ToUpper(word), "ABCDEFGHIJKLMNOPQRSTUVWXYZ_") != "" {
			continue
		}
		keywords++
		name := "`" + strings.ToLower(word) + "`"
		for _, tmpl := range []string{
			"MATCH (%[1]s) RETURN %[1]s",
			"MATCH (n:%[1]s) RETURN n.%[1]s",
			"RETURN {%[1]s: 1} AS m",
		} {
			assertRoundTrip(t, fmt.Sprintf(tmpl, name))
		}
	}
	if keywords < 50 {
		t.Fatalf("only %d keywords found in the lexer's literal names; the test proves nothing", keywords)
	}
}
