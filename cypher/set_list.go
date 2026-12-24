package cypher

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// setIndependence returns the test for the value e of a SET item that joins the items
// before it ([exec.SetProperty.Append]), or nil when e may read what they write.
//
// A write of property k changes only what reads k: `x.k`, or something that reads a whole
// entity. So e qualifies when it is built of constants, functions of constants, operators,
// reads of a property by name, and variables that hold a plain value. Everything else is
// left to the order of the items.
func setIndependence(e ast.Expression, schema map[string]int, bopts *buildOpts) exec.SetIndependence {
	var (
		keys []string
		cols []int
	)
	var visit func(e ast.Expression) bool
	visit = func(e ast.Expression) bool {
		switch n := e.(type) {
		case nil, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
			return true
		case *ast.BinaryOp:
			return visit(n.Left) && visit(n.Right)
		case *ast.UnaryOp:
			return visit(n.Operand)
		case *ast.ListLiteral:
			for _, el := range n.Elements {
				if !visit(el) {
					return false
				}
			}
			return true
		case *ast.FunctionInvocation:
			// Only over constants: a function can read the whole of an entity.
			reads := len(keys) + len(cols)
			for _, arg := range n.Args {
				if !visit(arg) {
					return false
				}
			}
			return len(keys)+len(cols) == reads
		case *ast.Property:
			keys = append(keys, n.Key)
			if _, ok := n.Receiver.(*ast.Variable); ok {
				return true
			}
			return visit(n.Receiver)
		case *ast.Variable:
			col, ok := schema[n.Name]
			cols = append(cols, col)
			// Without the fact an integer in the column can be the id of a node.
			return ok && bopts.aliasHasScalarFact(n.Name)
		}
		return false
	}
	if !visit(e) {
		return nil
	}
	return func(row exec.Row, pending map[string]struct{}) bool {
		for _, k := range keys {
			if _, ok := pending[k]; ok {
				return false
			}
		}
		for _, col := range cols {
			if col >= len(row) {
				return false
			}
			switch row[col].(type) {
			case nil, expr.IntegerValue, expr.FloatValue, expr.StringValue, expr.BoolValue:
			default:
				return false
			}
		}
		return true
	}
}
