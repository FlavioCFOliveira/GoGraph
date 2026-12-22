package cypherfront_test

// known_test.go — the departures the battery found. Each names the
// rmp task that fixes it; its inputs run under testfw.AwaitsFix.

import (
	"regexp"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
)

const (
	findingExplain     = "rmp #3805 (Explain of a plan without an input operator)"
	findingTypedNil    = "rmp #3808 (ParseDDL typed nil)"
	findingTrailing    = "rmp #3802 (DDL trailing text)"
	findingSpace       = "rmp #3803 (DDL whitespace)"
	findingStrict      = "rmp #3804 (ParseStrict shortestPath)"
	findingPrint       = "rmp #3806 (Print)"
	findingTCKDetail   = "rmp #3807 (TCK error detail)"
	findingKind        = "rmp #3801 (entity kind lost by WITH)"
	findingTranslation = "rmp #3800 (quadratic translation)"
)

var shortestPathCall = regexp.MustCompile(`(?i)shortestpaths?\s*\(`)

var (
	explainKnown = []known{{findingExplain, func(q string) bool { p := planOf(q); return p != nil && hasNilChild(p) }}}
	ddlNilKnown  = []known{{findingTypedNil, func(q string) bool { return !strings.HasPrefix(q, "SHOW") }}}
	strictKnown  = []known{{findingStrict, shortestPathCall.MatchString}}
	printKnown   = []known{{findingPrint, printLoses}}

	// ddlTrailingKnown are the statements whose parser stops at the last clause it
	// reads.
	ddlTrailingKnown = []known{{findingTrailing, func(q string) bool {
		return !strings.HasPrefix(q, "SHOW")
	}}}
	// ddlSpaceKnown are the statements with anything but one space between the
	// words that classify them.
	ddlSpaceKnown = []known{{findingSpace, func(q string) bool {
		return !regexp.MustCompile(`(?i)^(create lookup index|(create|drop|show) (index|constraint))`).MatchString(q)
	}}}
)

// printLoses reports whether q holds a construct ast.Print does not write back.
func printLoses(q string) bool {
	tree, err := parser.Parse(q)
	if err != nil {
		return false
	}
	star := func(p *ast.Projection) bool {
		return p.All && (p.Distinct || len(p.Items) > 0 || len(p.OrderBy) > 0 || p.Skip != nil || p.Limit != nil)
	}
	for n := range ast.Walk(tree) {
		lost := false
		switch n := n.(type) {
		case *ast.StringLiteral:
			lost = strings.ContainsAny(n.Value, "\n\r")
		case *ast.Return:
			lost = star(n.Projection)
		case *ast.With:
			lost = star(n.Projection)
		case *ast.ExistsSubquery:
			lost = n.Pattern != nil && n.Where != nil
		case *ast.CountSubquery:
			lost = n.Pattern != nil && n.Where != nil
		case *ast.PathPattern:
			lost = n.Shortest != ast.ShortestNone
		}
		if lost {
			return true
		}
	}
	return false
}

// tckDetail is a compile-time error detail GoGraph reports (got) where the TCK
// names another (want).
type tckDetail struct{ got, want string }

// tckDetailKnown are the departures of rmp #3807. The TCK's TypeError scenarios
// carry no SyntaxError detail, hence the empty want. Graph9 [5] to [7],
// properties() of a literal that has none, are refused only when they run.
var tckDetailKnown = map[tckDetail]bool{
	{sema.SubTypeVariableTypeConflict, sema.SubTypeVariableAlreadyBound}: true,
	{sema.SubTypeInvalidArgumentType, sema.SubTypeVariableAlreadyBound}:  true,
	{sema.SubTypeVariableTypeConflict, sema.SubTypeColumnNameConflict}:   true,
	{sema.SubTypeInvalidArgumentType, ""}:                                true,
}
