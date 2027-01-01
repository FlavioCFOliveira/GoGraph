package parser

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// autoParamRef is how the rewritten text references an extracted literal.
const autoParamRef = "$`" + AutoParamPrefix

// HasAutoParams reports whether text references a parameter [StripLiterals]
// produced, i.e. whether it is a rewritten text rather than a query as written.
func HasAutoParams(text string) bool { return strings.Contains(text, autoParamRef) }

// AutoParamsAdmitted reports whether q, the parse of text, may be shared by every
// statement that [StripLiterals] rewrites to text. It is the AST gate of
// docs/design-plan-cache-literal-extraction.md §1.1, run once per distinct
// rewritten text, and it is a whitelist: a placeholder is admitted only where
// the literal's value alone determines the meaning of the statement.
//
//   - A1: a value of a node or relationship pattern's property map
//     (<property key value pair> ::= <property name> <colon> <value expression>).
//   - A2: a direct operand of =, <>, <, <=, >, >=, STARTS WITH, ENDS WITH or
//     CONTAINS, unless the other operand is a COUNT subquery (the bounded-count
//     peephole matches only an integer literal).
//   - A3: an element of a list literal that is the right operand of IN.
//   - A4: the whole right side of `<expression>.p = …` in SET, ON CREATE SET or ON
//     MATCH SET.
//
// A1 holds in CREATE and MERGE too, but for a map with a value that is no property
// however it is computed, such as `{a: 5, b: {c: 1}}`: the error of the statement
// shows the text of the map.
//
// Everywhere else a literal can decide a compile-time error, its phase, a static
// bound or a column name — the positions are enumerated, with their openCypher
// and TCK grounding, in the design document — so the shape is refused. A
// placeholder inside an unaliased RETURN or WITH item is refused even in an
// admitted position, because that item's column is named by its source text
// (TCK Return4 [4]–[6]).
//
// It also proves the parse saw what the scanner assumed: every placeholder text
// references must occur exactly once in q as a *ast.Parameter. A placeholder the
// walk does not reach, or reaches twice (a subtree the parser shares), refuses
// the shape. A text with no placeholder is trivially admitted.
//
// It is a pure function of its arguments and safe for concurrent use.
func AutoParamsAdmitted(q ast.Query, text string) bool {
	want := strings.Count(text, autoParamRef)
	if want == 0 {
		return true
	}
	if q == nil {
		return false
	}
	seen := make(map[string]int, want)
	admitted := make(map[*ast.Parameter]bool, want)
	refused := make(map[*ast.Parameter]bool)
	var found []*ast.Parameter

	admit := func(e ast.Expression) {
		if p, ok := e.(*ast.Parameter); ok && p != nil && IsAutoParam(p.Name) {
			admitted[p] = true
		}
	}
	admitMap := func(e ast.Expression) {
		if m, ok := e.(*ast.MapLiteral); ok && m != nil {
			for _, v := range m.Values {
				admit(v)
			}
		}
	}
	admitAssigned := func(items []*ast.SetItem) {
		for _, item := range items {
			if item == nil || item.Operator != "=" {
				continue
			}
			if _, ok := item.Target.(*ast.Property); ok {
				admit(item.Value)
			}
		}
	}
	refuse := func(e ast.Expression) {
		for nd := range ast.Walk(e) {
			if prm, ok := nd.(*ast.Parameter); ok && IsAutoParam(prm.Name) {
				refused[prm] = true
			}
		}
	}
	refuseUnaliased := func(p *ast.Projection) {
		if p == nil {
			return
		}
		for _, item := range p.Items {
			if item != nil && item.Alias == nil {
				refuse(item.Expr)
			}
		}
	}

	for nd := range ast.Walk(q) {
		switch v := nd.(type) {
		case *ast.Parameter:
			if IsAutoParam(v.Name) {
				seen[v.Name]++
				found = append(found, v)
			}
		case *ast.NodePattern:
			admitMap(v.Properties)
		case *ast.RelationshipPattern:
			admitMap(v.Properties)
		case *ast.BinaryOp:
			switch v.Operator {
			case "=", "<>", "<", "<=", ">", ">=", "STARTS WITH", "ENDS WITH", "CONTAINS":
				_, lc := v.Left.(*ast.CountSubquery)
				_, rc := v.Right.(*ast.CountSubquery)
				if !lc && !rc {
					admit(v.Left)
					admit(v.Right)
				}
			case "IN":
				if l, ok := v.Right.(*ast.ListLiteral); ok && l != nil {
					for _, el := range l.Elements {
						admit(el)
					}
				}
			}
		case *ast.Set:
			admitAssigned(v.Items)
		case *ast.Merge:
			admitAssigned(v.OnCreate)
			admitAssigned(v.OnMatch)
			refuseUnstorable(refuse, v.Pattern)
		case *ast.Create:
			if v.Pattern != nil {
				refuseUnstorable(refuse, v.Pattern.Paths...)
			}
		case *ast.Return:
			refuseUnaliased(v.Projection)
		case *ast.With:
			refuseUnaliased(v.Projection)
		}
	}

	if len(found) != want || len(seen) != want {
		return false
	}
	for _, c := range seen {
		if c != 1 {
			return false
		}
	}
	for _, p := range found {
		if !admitted[p] || refused[p] {
			return false
		}
	}
	return true
}

// hasUnstorableValue reports whether props is a map literal with a value written as a map,
// or as a list with a map, a list or a null in it: no property, whatever the statement
// reads.
func hasUnstorableValue(props ast.Expression) bool {
	m, ok := props.(*ast.MapLiteral)
	if !ok || m == nil {
		return false
	}
	for _, v := range m.Values {
		switch v := v.(type) {
		case *ast.MapLiteral:
			return true
		case *ast.ListLiteral:
			for _, el := range v.Elements {
				switch el.(type) {
				case *ast.MapLiteral, *ast.ListLiteral, *ast.NullLiteral:
					return true
				}
			}
		}
	}
	return false
}

// refuseUnstorable calls refuse on each property map of paths with a value that
// is no property however it is computed.
func refuseUnstorable(refuse func(ast.Expression), paths ...*ast.PathPattern) {
	for _, path := range paths {
		if path == nil {
			continue
		}
		for el := path.Head; el != nil; el = el.Next {
			if el.Node != nil && hasUnstorableValue(el.Node.Properties) {
				refuse(el.Node.Properties)
			}
			if el.Relationship != nil && hasUnstorableValue(el.Relationship.Properties) {
				refuse(el.Relationship.Properties)
			}
		}
	}
}
