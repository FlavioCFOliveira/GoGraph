package exec

// prop_map_helpers_test.go — test helpers that build the parsed property map
// the write operators take (rmp #3180) from Cypher source text, through the
// real parser, so a test states its map exactly as a query would.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// propMapAST parses text — a Cypher map literal such as `{name: 'Alice'}` or a
// parameter such as `$props` — and returns its AST. An empty text returns nil,
// the absent map.
func propMapAST(tb testing.TB, text string) ast.Expression {
	tb.Helper()
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	q, err := parser.Parse("RETURN " + text + " AS m")
	if err != nil {
		tb.Fatalf("parse property map %q: %v", text, err)
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || sq.Return == nil || sq.Return.Projection == nil || len(sq.Return.Projection.Items) != 1 {
		tb.Fatalf("parse property map %q: unexpected AST %T", text, q)
	}
	return sq.Return.Projection.Items[0].Expr
}

// mapLiteralAST is [propMapAST] for a text that must be a map literal.
func mapLiteralAST(tb testing.TB, text string) *ast.MapLiteral {
	tb.Helper()
	ml, ok := propMapAST(tb, text).(*ast.MapLiteral)
	if !ok {
		tb.Fatalf("property map %q is not a map literal", text)
	}
	return ml
}

// PropMapAST exposes [propMapAST] to the external exec_test package.
func PropMapAST(tb testing.TB, text string) ast.Expression {
	tb.Helper()
	return propMapAST(tb, text)
}

// MapLiteralAST exposes [mapLiteralAST] to the external exec_test package.
func MapLiteralAST(tb testing.TB, text string) *ast.MapLiteral {
	tb.Helper()
	return mapLiteralAST(tb, text)
}
