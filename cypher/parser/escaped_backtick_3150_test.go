package parser

// escaped_backtick_3150_test.go — rmp #3150.
//
// openCypher escapes a backtick inside a backtick-quoted name by doubling it:
// openCypher 9 (opencypher/openCypher 1.0.0-M23, 007895af,
// grammar/basic-grammar.xml, production EscapedSymbolicName) defines the token as
// one or more back-to-back `...` runs, "Backticks are escaped with double
// backticks"; openCypher 2024.3 (677cbafa, grammar/openCypher.bnf lines
// 1053-1077) keeps the same <double grave accent>. The vendored lexer closed the
// name at the first backtick, so MATCH (n:`a``b`) RETURN n did not parse. These
// tests pin the decoded name in every identifier position.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// collectNames returns every identifier the AST of q carries, keyed by position.
func collectNames(t *testing.T, q ast.Query) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	add := func(pos string, s *string) {
		if s != nil {
			out[pos] = append(out[pos], *s)
		}
	}
	for n := range ast.Walk(q) {
		switch v := n.(type) {
		case *ast.NodePattern:
			add("variable", v.Variable)
			out["label"] = append(out["label"], v.Labels...)
		case *ast.RelationshipPattern:
			add("variable", v.Variable)
			out["type"] = append(out["type"], v.Types...)
		case *ast.Property:
			out["property"] = append(out["property"], v.Key)
		case *ast.MapLiteral:
			out["mapkey"] = append(out["mapkey"], v.Keys...)
		case *ast.Variable:
			out["variable"] = append(out["variable"], v.Name)
		case *ast.Return:
			for _, it := range v.Projection.Items {
				add("alias", it.Alias)
			}
		case *ast.With:
			for _, it := range v.Projection.Items {
				add("alias", it.Alias)
			}
		case *ast.Parameter:
			out["parameter"] = append(out["parameter"], v.Name)
		case *ast.Unwind:
			out["variable"] = append(out["variable"], v.Variable)
		case *ast.Set:
			for _, it := range v.Items {
				out["label"] = append(out["label"], it.Labels...)
			}
		case *ast.Remove:
			for _, it := range v.Items {
				out["label"] = append(out["label"], it.Labels...)
			}
		}
	}
	return out
}

func contains(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func TestEscapedBacktickInEveryIdentifierPosition(t *testing.T) {
	for _, tc := range []struct {
		name, query, pos, want string
	}{
		{"node label", "MATCH (n:`a``b`) RETURN n", "label", "a`b"},
		{"relationship type", "MATCH ()-[r:`T``1`]->() RETURN r", "type", "T`1"},
		{"property lookup", "MATCH (n) RETURN n.`k``1`", "property", "k`1"},
		{"pattern property key", "MATCH (n {`k``1`: 1}) RETURN n", "mapkey", "k`1"},
		{"relationship property key", "MATCH ()-[r {`p``1`: 1}]->() RETURN r", "mapkey", "p`1"},
		{"map literal key", "RETURN {`m``k`: 1} AS m", "mapkey", "m`k"},
		{"node variable", "MATCH (`x``y`) RETURN `x``y`", "variable", "x`y"},
		{"relationship variable", "MATCH ()-[`r``1`]->() RETURN `r``1`", "variable", "r`1"},
		{"alias", "RETURN 1 AS `a``s`", "alias", "a`s"},
		{"unwind variable", "UNWIND [1] AS `u``v` RETURN `u``v`", "variable", "u`v"},
		{"parameter", "RETURN $`p``q`", "parameter", "p`q"},
		{"SET label", "MATCH (n) SET n:`S``1`", "label", "S`1"},
		{"REMOVE label", "MATCH (n) REMOVE n:`R``1`", "label", "R`1"},
		{"leading escape", "MATCH (n:```a`) RETURN n", "label", "`a"},
		{"trailing escape", "MATCH (n:`a```) RETURN n", "label", "a`"},
		{"only a backtick", "MATCH (n:````) RETURN n", "label", "`"},
		{"two escapes", "MATCH (n:`a``b``c`) RETURN n", "label", "a`b`c"},
		{"empty name stays empty", "RETURN {``: 1} AS m", "mapkey", ""},
		{"no escape unchanged", "MATCH (n:`a b`) RETURN n", "label", "a b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.query, err)
			}
			got := collectNames(t, q)[tc.pos]
			if !contains(got, tc.want) {
				t.Fatalf("Parse(%q): %s names = %q, want %q among them", tc.query, tc.pos, got, tc.want)
			}
		})
	}
}

// TestAdjacentQuotedNamesStaySeparate pins the boundary of the escape: two
// quoted names separated by anything — here a label colon — are two names, and
// an odd backtick count leaves the name unterminated.
func TestAdjacentQuotedNamesStaySeparate(t *testing.T) {
	q, err := Parse("MATCH (n:`a`:`b`) RETURN n")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := collectNames(t, q)["label"]; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("labels = %q, want [a b]", got)
	}
	for _, bad := range []string{"MATCH (n:`a``) RETURN n", "MATCH (n:`a) RETURN n"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded, want an unterminated-name error", bad)
		}
	}
}

func TestUnescapeSymbolicName(t *testing.T) {
	for in, want := range map[string]string{
		"abc":       "abc",
		"``":        "",
		"`a`":       "a",
		"`a``b`":    "a`b",
		"````":      "`",
		"``````":    "``",
		"`a``b``c`": "a`b`c",
		"`":         "`",
	} {
		if got := unescapeSymbolicName(in); got != want {
			t.Errorf("unescapeSymbolicName(%q) = %q, want %q", in, got, want)
		}
	}
}
