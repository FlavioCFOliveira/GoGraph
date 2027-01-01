package parser

// text_as_written_4109_test.go — the parser reads the text of a statement as it is written
// (rmp #4109): it changed it before the lexer, by nine rewrites, which changed the meaning of
// some statements and refused others. And shortestPath() is a rule of the grammar (rmp #4108):
// it was one more rewrite, which lost the word in every subquery.
//
// Layer: short.

import (
	"errors"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// plainTree returns the tree of text without its places and the names it gives columns.
func plainTree(t *testing.T, text string) ast.Query {
	t.Helper()
	q, err := Parse(text)
	if err != nil {
		t.Errorf("%q: %v", text, err)
		return nil
	}
	for n := range ast.Walk(q) {
		var p *ast.Projection
		switch c := n.(type) {
		case *ast.Return:
			p = c.Projection
		case *ast.With:
			p = c.Projection
		}
		if p != nil {
			for _, item := range p.Items {
				item.Text = ""
			}
		}
	}
	zeroPositions(reflect.ValueOf(q))
	return q
}

// Two ways to write a statement have one tree.
func TestSpellingsHaveOneTree_4109(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct{ text, plain string }{
		{"RETURN NOT /* x */ NOT true", "RETURN NOT NOT true"},
		{"RETURN NOT/**/NOT/**/NOT true", "RETURN NOT NOT NOT true"},
		{"RETURN NOT // x\nNOT a", "RETURN NOT NOT a"},
		{"MATCH (n) RETURN n.k -1", "MATCH (n) RETURN n.k - 1"},
		{"MATCH (n) RETURN n.k-1", "MATCH (n) RETURN n.k - 1"},
		{"MATCH (n) RETURN n.`k`-1", "MATCH (n) RETURN n.k - 1"},
		{"MATCH (n) RETURN `n`-1.5", "MATCH (n) RETURN n - 1.5"},
		{"RETURN 5 /* c */-1", "RETURN 5 - 1"},
		{"RETURN 'a'-1", "RETURN 'a' - 1"},
		{"RETURN $p-1", "RETURN $p - 1"},
		{"RETURN 1e3-1", "RETURN 1000.0 - 1"},
		{"RETURN 0x1E-1", "RETURN 30 - 1"},
		{"RETURN a -0x1E", "RETURN a - 30"},
		{"RETURN - /* c */ 1", "RETURN -1"},
		{"RETURN - 0x1A", "RETURN -26"},
		{"RETURN - 9223372036854775808", "RETURN -9223372036854775808"},
		{"RETURN -\n0x8000000000000000", "RETURN -9223372036854775808"},
		{"RETURN - - 1", "RETURN - -1"},
		{"MATCH (a)-[r* 2..3]->(b) RETURN a", "MATCH (a)-[r*2..3]->(b) RETURN a"},
		{"MATCH (a)-[r*2 .. 3]->(b) RETURN a", "MATCH (a)-[r*2..3]->(b) RETURN a"},
		{"MATCH (a)-[r:R /**/ * /**/ 2 /**/ .. /**/ {k: 1}]->(b) RETURN a", "MATCH (a)-[r:R*2..{k: 1}]->(b) RETURN a"},
		{"MATCH (a)- /**/ [r*2]->(b) RETURN a", "MATCH (a)-[r*2]->(b) RETURN a"},
		{"CALL a.b /* x */ YIELD c RETURN c", "CALL a.b() YIELD c RETURN c"},
		{"CALL a . b YIELD c RETURN c", "CALL a.b() YIELD c RETURN c"},
		{"CALL/**/a YIELD c RETURN c", "CALL a() YIELD c RETURN c"},
		{"RETURN 'it\\'s \"x\"'", `RETURN "it's \"x\""`},
		{"RETURN 2E-01, 2.5e+007, 1_0.0_1e1_0", "RETURN 0.2, 25000000.0, 100100000000.0"},
		{"RETURN .05, 0.05, 00.05", "RETURN 5e-2, 5e-2, 5e-2"},
		{"MATCH p /**/ = /**/ shortestPath /**/ ( /**/ (a)-[*]->(b) /**/ ) RETURN p", "MATCH p = shortestPath((a)-[*]->(b)) RETURN p"},
		{"MATCH `p` = allShortestPaths((a)-[*]->(b)) RETURN p", "MATCH p = ALLSHORTESTPATHS((a)-[*]->(b)) RETURN p"},
		{"MATCH (a), /* x */ p = shortestPath((a)-[*]->(b)) RETURN p", "MATCH (a), p = shortestPath((a)-[*]->(b)) RETURN p"},
	} {
		if got, want := plainTree(t, c.text), plainTree(t, c.plain); !reflect.DeepEqual(got, want) {
			t.Errorf("%q gives\n%v\nand %q\n%v", c.text, got, c.plain, want)
		}
	}
}

// NOT is an operator each time it is written: two of them are not nothing.
func TestEveryNotIsInTheTree_4109(t *testing.T) {
	testfw.Begin(t).Parallel()
	for n := range 5 {
		q, err := Parse("RETURN " + strings.Repeat("NOT ", n) + "'a' AS x")
		if err != nil {
			t.Fatal(err)
		}
		e, got := q.(*ast.SingleQuery).Return.Projection.Items[0].Expr, 0
		for u, ok := e.(*ast.UnaryOp); ok; u, ok = u.Operand.(*ast.UnaryOp) {
			if want := uint32(7 + 4*got); u.Operator != "NOT" || u.Pos.Column != want {
				t.Errorf("operator %d is %s at column %d, want NOT at %d", got, u.Operator, u.Pos.Column, want)
			}
			got++
		}
		if got != n {
			t.Errorf("%d NOT in the tree, want %d", got, n)
		}
	}
}

// spellingStatements are statements with every construct a rewrite of the text touched.
var spellingStatements = append([]string{
	"MATCH (n:A) WHERE NOT NOT n.k-1 = -1 AND NOT n.b-1.5 > .5 RETURN n.k-1 AS x, -n.k-0x1F AS y",
	"MATCH p = (a)-[r:R*1..3]->(b)<-[*..2]-(c)-[*2..]-(d)--(e) RETURN [1, -2, - -3][0..1] AS l, [1, 2][..-1] AS m",
	"MATCH p = shortestPath((a)-[:R*]->(b)), q = allShortestPaths((a)-[*0..4]-(c)) WHERE length(p)-1 > 0 RETURN p, q",
	"MATCH (a) CALL { WITH a MATCH p = shortestPath((a)-[*]->(b)) RETURN count(p) AS n } RETURN n, COUNT { MATCH p = shortestPath((a)-[*]->(c)) } AS m",
	"MATCH (a) WHERE EXISTS { p = shortestPath((a)-[*]->(b)) } RETURN COLLECT { MATCH p = (a)-->() RETURN 'x' } AS c",
	"CALL db.labels YIELD label RETURN label UNION CALL db.`x``y`.z() YIELD label AS label RETURN label",
	"RETURN 'it\\'s' + \"say \\\"hi\\\"\" AS s, 2E-01 AS e, 1.5e+07 AS f, 0.05 AS g, .0 AS h, 1_000-0o17 AS i",
	"MATCH (shortestPath:allShortestPaths {shortestPath: 'a'}) WITH shortestPath AS allShortestPaths RETURN allShortestPaths.shortestPath, shortestPath(1), $shortestPath",
	"UNWIND [x IN range(-3, 3) WHERE x-1 <> -1 | x*-1] AS y WITH y ORDER BY -y SKIP 1-1 RETURN CASE WHEN y=-1 THEN -1.5e-3 ELSE y^-2 END AS z",
}, warmStatements...)

// tokenTexts returns the tokens of text the parser reads, but the end.
func tokenTexts(text string) []string {
	stream, errs := lexText(text)
	if len(errs.errs) > 0 {
		return nil
	}
	var out []string
	for _, tok := range stream.GetAllTokens() {
		if tok.GetChannel() == antlr.TokenDefaultChannel && tok.GetTokenType() != antlr.TokenEOF {
			out = append(out, tok.GetText())
		}
	}
	return out
}

// respell joins tokens with random blanks, comments and line ends, and with nothing where
// the two stay two tokens.
func respell(r *rand.Rand, tokens []string) string {
	gaps := []string{"", "", "", " ", "  ", "\t", "\n", "\r\n", "/**/", " /* NOT ' ` 1 */ ", "// \" -1 (\n", "/* é\n*/"}
	var b strings.Builder
	for i, tok := range tokens {
		gap := testfw.Pick(r, gaps)
		if gap == "" && i > 0 && !reflect.DeepEqual(tokenTexts(tokens[i-1]+tok), []string{tokens[i-1], tok}) {
			gap = " "
		}
		if i > 0 && tokens[i-1] == "/" && strings.HasPrefix(gap, "/") {
			gap = " " + gap
		}
		b.WriteString(gap + tok)
	}
	return b.String()
}

// What stands between two tokens changes no tree, and an error between them, of the lexer
// or of the parser, has the place of the text as written.
func TestTextBetweenTokens_4109(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	statements := spellingStatements
	for _, s := range loadCorpus(t) {
		statements = append(statements, s.Text)
	}
	for _, text := range statements {
		tokens := tokenTexts(text)
		want := plainTree(t, text)
		if len(tokens) == 0 || want == nil {
			t.Fatalf("%q is no statement", text)
		}
		for range testfw.AtLeast(r, 3) {
			other := respell(r, tokens)
			if got := plainTree(t, other); !reflect.DeepEqual(got, want) {
				t.Errorf("%q gives\n%v\nand %q\n%v", other, got, text, want)
			}
		}
		at := r.IntN(len(tokens) + 1)
		before, bad := respell(r, tokens[:at]), testfw.Pick(r, []string{"#", "~"})
		broken := before + " " + bad + " " + respell(r, tokens[at:])
		line, column := lineColumn(broken, len(before)+1)
		var pe *ParseError
		if _, err := Parse(broken); !errors.As(err, &pe) || pe.OffendingToken != bad || pe.Line != line || pe.Column != column {
			t.Errorf("%q: %v, want an error at %s in %d:%d", broken, err, bad, line, column)
		}
		before = respell(r, tokens)
		line, column = lineColumn(before, len(before))
		pe = nil
		if _, err := Parse(before + ")"); !errors.As(err, &pe) || pe.OffendingToken != ")" || pe.Line != line || pe.Column != column {
			t.Errorf("%q: %v, want an error at the last bracket, %d:%d", before+")", err, line, column)
		}
	}
}

// shortestKinds returns the kind of each named path of q, by name and in order.
func shortestKinds(q ast.Query) string {
	var out []string
	for n := range ast.Walk(q) {
		if p, ok := n.(*ast.PathPattern); ok && p.Variable != nil {
			out = append(out, *p.Variable+[]string{"", " shortest", " all"}[p.Shortest])
		}
	}
	return strings.Join(out, ", ")
}

// A path is a shortest path where the statement says so, and no other path is.
func TestShortestPathStaysWhereItIsWritten_4108(t *testing.T) {
	testfw.Begin(t).Parallel()
	const p, s, a = "p = (a)-[*]->(c)", "p = shortestPath((a)-[*]->(c))", "p = allShortestPaths((a)-[*]->(c))"
	for _, c := range []struct{ text, want string }{
		{"MATCH " + p + " RETURN 1 AS x UNION MATCH " + s + " RETURN 1 AS x UNION MATCH " + a + " RETURN 1 AS x", "p, p shortest, p all"},
		{"MATCH " + s + " WITH 1 AS x MATCH " + p + " RETURN x", "p shortest, p"},
		{"MATCH " + p + " WITH 1 AS x MATCH " + a + " RETURN x", "p, p all"},
		{"OPTIONAL MATCH " + s + ", q = (a)-->() RETURN 1", "p shortest, q"},
		{"MATCH (a), (c) CALL { WITH a, c MATCH " + s + " RETURN count(p) AS n } RETURN n", "p shortest"},
		{"RETURN COUNT { MATCH " + s + " RETURN p } AS x, COUNT { MATCH " + p + " } AS y, COUNT { " + a + " } AS z", "p shortest, p, p all"},
		{"RETURN COLLECT { MATCH " + s + " RETURN p } AS x", "p shortest"},
		{"MATCH (a) WHERE EXISTS { MATCH " + a + " } AND EXISTS { " + s + " } RETURN 1", "p all, p shortest"},
		{"RETURN [p = (a)-[*]->(c) | COUNT { MATCH q = shortestPath((a)-[*]->(c)) }] AS x", "q shortest"},
	} {
		q, err := Parse(c.text)
		if err != nil {
			t.Errorf("%s: %v", c.text, err)
			continue
		}
		if got := shortestKinds(q); got != c.want {
			t.Errorf("%s\nhas %s\nwant %s", c.text, got, c.want)
		}
	}
	for text, want := range map[string]string{
		"CREATE " + strings.Replace(s, "*", ":R", 1):   "not allowed in CREATE",
		"MERGE " + strings.Replace(a, "*", ":R", 1):    "not allowed in MERGE",
		"MATCH p = shortestPath() RETURN p":            `unexpected ")" at 1:23`,
		"MATCH p = shortestPath((a)-->(b) RETURN p":    `unexpected "RETURN" at 1:33`,
		"MATCH p = (shortestPath((a)-->(b))) RETURN 1": `unexpected "("`,
	} {
		if _, err := Parse(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}
