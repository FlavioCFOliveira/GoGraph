package ir

// late_props.go — property maps that read a variable bound later in their pattern
// (rmp #3849).
//
// `MATCH (a {k: b.k}), (b)` constrains the match like `MATCH (b), (a {k: b.k})` and
// like `MATCH (a), (b) WHERE a.k = b.k`: an inline map "adds an additional constraint
// to the shape of the data" (openCypher 9, Specifying properties), its values are
// expressions, and a variable is visible in its whole query part (openCypher 9,
// Variables). A pattern is planned from left to right, so an entry whose value is not
// bound yet where the map stands is taken out of the map and applied as a filter once
// the pattern is.

import (
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// lateProps are the entries taken out of the map of one element: node or rel is a
// copy of the element that holds those entries only.
type lateProps struct {
	node *ast.NodePattern
	rel  *ast.RelationshipPattern
}

// splitLateProps returns pat without the map entries that read a variable not bound
// where the map stands, and those entries. bound says which variables are bound
// before the pattern, and mint names an anonymous element whose map reads a variable.
//
// The endpoints of a shortestPath() are bound by scans that do not see one another,
// so an entry of theirs that reads any variable is late. The map of its relationship
// stays: it restricts the search and cannot filter the result ([shortestLast]).
//
// pat is not modified: a subquery body is shared between executions.
func splitLateProps(pat *ast.Pattern, bound func(string) bool, mint func() string) (*ast.Pattern, []lateProps) {
	if pat == nil || !mapsReadVariables(pat) {
		return pat, nil
	}
	// The place each variable is first bound at, counted in elements.
	places := map[string]int{}
	place := 0
	bind := func(name *string) {
		if name == nil || bound(*name) {
			return
		}
		if _, seen := places[*name]; !seen {
			places[*name] = place
		}
	}
	for _, pp := range pat.Paths {
		for el := pp.Head; el != nil; el = el.Next {
			if el.Relationship != nil {
				bind(el.Relationship.Variable)
			}
			if el.Node != nil {
				bind(el.Node.Variable)
			}
			place++
		}
		bind(pp.Variable)
		place++
	}

	var late []lateProps
	out := &ast.Pattern{}
	*out = *pat
	out.Paths = make([]*ast.PathPattern, 0, len(pat.Paths))
	place = 0
	for _, pp := range pat.Paths {
		cp := *pp
		tail := &cp.Head
		shortest := pp.Shortest != ast.ShortestNone
		for el := pp.Head; el != nil; el = el.Next {
			here := place
			isLate := func(name string) bool { p, ok := places[name]; return ok && p > here }
			step := *el
			if np := el.Node; np != nil {
				own := ""
				if np.Variable != nil {
					own = *np.Variable
				}
				test := isLate
				if shortest {
					test = func(name string) bool { return name != own }
				}
				if keep, moved := splitMap(np.Properties, test); moved != nil || own == "" && readsAny(np.Properties) {
					n := *np
					if own == "" {
						name := mint()
						n.Variable = &name
					}
					if moved != nil {
						l := n
						n.Properties, l.Properties, l.Labels = keep, moved, nil
						late = append(late, lateProps{node: &l})
					}
					step.Node = &n
				}
			}
			if rp := el.Relationship; rp != nil && !shortest {
				if keep, moved := splitMap(rp.Properties, isLate); moved != nil {
					r := *rp
					if r.Variable == nil {
						name := mint()
						r.Variable = &name
					}
					l := r
					r.Properties, l.Properties = keep, moved
					late = append(late, lateProps{rel: &l})
					step.Relationship = &r
				}
			}
			*tail = &step
			tail = &step.Next
			place++
		}
		place++
		out.Paths = append(out.Paths, &cp)
	}
	return out, late
}

// shortestLast returns pat with its shortestPath() bindings after the other paths. A
// predicate of the path, from its relationship map or the WHERE, restricts the
// search, which must therefore see every variable the predicate reads.
func shortestLast(pat *ast.Pattern) *ast.Pattern {
	isShortest := func(pp *ast.PathPattern) bool { return pp != nil && pp.Shortest != ast.ShortestNone }
	i := slices.IndexFunc(pat.Paths, isShortest)
	if i < 0 || !slices.ContainsFunc(pat.Paths[i:], func(pp *ast.PathPattern) bool { return !isShortest(pp) }) {
		return pat
	}
	out := *pat
	out.Paths = slices.Clone(pat.Paths)
	slices.SortStableFunc(out.Paths, func(x, y *ast.PathPattern) int {
		switch sx, sy := isShortest(x), isShortest(y); {
		case sx == sy:
			return 0
		case sx:
			return 1
		}
		return -1
	})
	return &out
}

// mapsReadVariables reports whether an inline map of pat reads a variable.
func mapsReadVariables(pat *ast.Pattern) bool {
	for _, pp := range pat.Paths {
		if pp == nil || pp.Head == nil {
			return false
		}
		for el := pp.Head; el != nil; el = el.Next {
			if el.Node != nil && readsAny(el.Node.Properties) ||
				el.Relationship != nil && readsAny(el.Relationship.Properties) {
				return true
			}
		}
	}
	return false
}

func readsAny(e ast.Expression) bool {
	return e != nil && readsName(e, func(string) bool { return true })
}

// readsName reports whether e names a variable test accepts, as an expression or in a
// pattern of a subquery.
func readsName(e ast.Expression, test func(string) bool) bool {
	for n := range ast.Walk(e) {
		var name *string
		switch v := n.(type) {
		case *ast.Variable:
			name = &v.Name
		case *ast.NodePattern:
			name = v.Variable
		case *ast.RelationshipPattern:
			name = v.Variable
		}
		if name != nil && test(*name) {
			return true
		}
	}
	return false
}

// splitMap splits the map literal props into the entries that read no variable test
// accepts and those that do. moved is nil when there is none of the latter.
func splitMap(props ast.Expression, test func(string) bool) (keep, moved ast.Expression) {
	ml, ok := props.(*ast.MapLiteral)
	if !ok || !readsName(ml, test) {
		return props, nil
	}
	k, m := *ml, *ml
	k.Keys, k.Values, m.Keys, m.Values = nil, nil, nil, nil
	for i, v := range ml.Values {
		if readsName(v, test) {
			m.Keys, m.Values = append(m.Keys, ml.Keys[i]), append(m.Values, v)
		} else {
			k.Keys, k.Values = append(k.Keys, ml.Keys[i]), append(k.Values, v)
		}
	}
	if len(k.Keys) > 0 {
		keep = &k
	}
	return keep, &m
}

// applyLateProps filters plan, which binds the whole pattern, by the entries late.
func (t *translator) applyLateProps(late []lateProps, plan LogicalPlan) LogicalPlan {
	for _, l := range late {
		switch {
		case l.node != nil:
			plan = buildPropertySelection(*l.node.Variable, l.node.Properties, plan)
		case l.rel.Range != nil:
			plan = t.matchApplyVarLengthRelFilter(l.rel, &ast.Variable{Name: *l.rel.Variable}, plan)
		default:
			plan = buildPropertySelection(*l.rel.Variable, l.rel.Properties, plan)
		}
	}
	return plan
}

// moveLateCompProps does the same for every pattern comprehension of q: the entries
// go to its WHERE. A comprehension in a predicate is evaluated from its AST, never
// planned, so the AST is rewritten in place; q must still be private to the caller,
// as for [NameSubqueryAnonymousEntities].
func (t *translator) moveLateCompProps(q ast.Query) {
	var comps []*ast.PatternComprehension
	for n := range ast.Walk(q) {
		if pc, ok := n.(*ast.PatternComprehension); ok && pc.Pattern != nil {
			comps = append(comps, pc)
		}
	}
	names := 0
	for _, pc := range comps {
		path := *pc.Pattern
		if path.Variable == nil {
			path.Variable = pc.Variable
		}
		pat, late := splitLateProps(&ast.Pattern{Paths: []*ast.PathPattern{&path}}, func(string) bool { return false }, func() string {
			names++
			return anonVarPrefix + "pc_" + strconv.Itoa(names)
		})
		if len(late) == 0 {
			continue
		}
		var pred ast.Expression
		for sel, ok := t.applyLateProps(late, nil).(*Selection); ok && sel != nil; sel, ok = sel.Child.(*Selection) {
			pred = andExpr(sel.PredicateExpr, pred)
		}
		pat.Paths[0].Variable = pc.Pattern.Variable
		pc.Pattern, pc.Predicate = pat.Paths[0], andExpr(pred, pc.Predicate)
	}
}

// andExpr returns the conjunction of a and b, either of which may be nil.
func andExpr(a, b ast.Expression) ast.Expression {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return &ast.BinaryOp{Operator: "AND", Left: a, Right: b}
}
