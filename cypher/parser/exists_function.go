package parser

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// existsFunction replaces a call of the predicate function exists() by the
// expression it stands for (rmp #3840), so that the plans, the indexes and the
// null tests of the two spellings are the same. It returns every other call
// unchanged, and a [*SemaError] for an argument exists() does not take.
//
// openCypher 9 defines two arguments: "a property (in the form 'variable.prop')"
// of a node, a relationship or a map (section "Predicate functions"), and a
// pattern (the function index: "true if a match for the pattern exists in the
// graph"). The first is `variable.prop IS NOT NULL`: a property holds no null,
// and a map entry that is null counts as absent. The second is EXISTS { pattern },
// except that the pattern introduces no variable, like every pattern in an
// expression; [ast.ExistsSubquery.Call] carries that to the semantic analysis.
func existsFunction(fi *ast.FunctionInvocation) interface{} {
	if len(fi.Namespace) != 0 || !strings.EqualFold(fi.Name, "exists") {
		return fi
	}
	if len(fi.Args) == 1 && !fi.Distinct {
		switch arg := fi.Args[0].(type) {
		case *ast.Property:
			if _, ok := arg.Receiver.(*ast.Variable); ok {
				return &ast.UnaryOp{Pos: fi.Pos, EndPos: fi.EndPos, Operator: "IS NOT NULL", Operand: arg}
			}
		case *ast.PathPattern:
			return &ast.ExistsSubquery{
				Pos:     fi.Pos,
				EndPos:  fi.EndPos,
				Pattern: &ast.Pattern{Pos: arg.Pos, EndPos: arg.EndPos, Paths: []*ast.PathPattern{arg}},
				Call:    true,
			}
		}
	}
	return &SemaError{
		Rule:    "functionInvocation",
		Pos:     fi.Pos,
		Message: "InvalidArgumentType: exists() takes one property of a variable, exists(n.name), or one relationship pattern, exists((n)-[:KNOWS]->())",
	}
}
