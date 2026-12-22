package cypher

// pattern_comp_path.go — the path variable of a pattern comprehension the expression
// evaluator answers, `[p = (a)-->(b) | length(p)]` (rmp #3854). A comprehension that is
// an item of RETURN or WITH, or part of one, is a subplan, which reconstructs the path
// from its columns. Everywhere else — WHERE, UNWIND, a property map, the inside of
// another comprehension — the evaluator enumerates the matches, and it bound every
// variable but this one, so an expression over it read null.

import (
	"fmt"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// comprehensionPath is a comprehension's path variable and its pattern with every
// element named, so a match binds all the elements the path is made of. It is not
// modified once made.
type comprehensionPath struct {
	name    string
	pattern *ast.PathPattern
}

// pathOf returns the path of pc, or nil when pc names none.
func (pe *patternEvaluator) pathOf(pc *ast.PatternComprehension) *comprehensionPath {
	name := pc.Variable
	if name == nil {
		name = pc.Pattern.Variable
	}
	if name == nil {
		return nil
	}
	if p, ok := pe.paths[pc]; ok {
		return p
	}
	p := &comprehensionPath{name: *name, pattern: namedElements(pc)}
	if pe.paths == nil {
		pe.paths = make(map[*ast.PatternComprehension]*comprehensionPath, 1)
	}
	pe.paths[pc] = p
	return p
}

// pathElementPrefix starts the names [namedElements] gives; no statement can bind one
// without quoting it.
const pathElementPrefix = "__path_element_"

// namedElements returns a copy of the pattern of pc in which every node and
// relationship has a variable. The names hold the position of pc: a comprehension inside
// another one sees the elements of the outer one, and must not take them for its own
// (rmp #3875).
func namedElements(pc *ast.PatternComprehension) *ast.PathPattern {
	pp := pc.Pattern
	prefix := pathElementPrefix + strconv.FormatUint(uint64(pc.Pos.Offset), 10) + "_"
	n := 0
	fresh := func() *string {
		s := prefix + strconv.Itoa(n)
		n++
		return &s
	}
	out := *pp
	last := &out.Head
	for el := pp.Head; el != nil; el = el.Next {
		cp := *el
		node := ast.NodePattern{}
		if cp.Node != nil {
			node = *cp.Node
		}
		if node.Variable == nil {
			node.Variable = fresh()
		}
		cp.Node = &node
		if cp.Relationship != nil && cp.Relationship.Variable == nil {
			rel := *cp.Relationship
			rel.Variable = fresh()
			cp.Relationship = &rel
		}
		*last, last = &cp, &cp.Next
	}
	return &out
}

// pathValue returns the path match binds the elements of p to. outer is the row the
// comprehension is evaluated on: a relationship bound there may hold only the
// properties the statement reads, so it is read again whole.
func (pe *patternEvaluator) pathValue(p *comprehensionPath, outer, match expr.RowContext) (expr.Value, error) {
	var path expr.PathValue
	var cur graph.NodeID
	node := func(np *ast.NodePattern) error {
		v, _ := match.Get(*np.Variable)
		n, ok := v.(expr.NodeValue)
		if !ok {
			return fmt.Errorf("cypher: path element %s is %T, want a node", *np.Variable, v)
		}
		path.Nodes, cur = append(path.Nodes, n), graph.NodeID(n.ID)
		return nil
	}
	hop := func(v expr.Value, whole bool) error {
		r, ok := v.(expr.RelationshipValue)
		if !ok {
			return fmt.Errorf("cypher: path element is %T, want a relationship", v)
		}
		if !whole {
			r = pe.varLenRelValue(candidateHop{srcID: graph.NodeID(r.StartID), dstID: graph.NodeID(r.EndID), handle: r.ID}, nil)
		}
		path.Relationships = append(path.Relationships, r)
		if next := graph.NodeID(r.EndID); next != cur {
			cur = next
		} else {
			cur = graph.NodeID(r.StartID)
		}
		return nil
	}
	if err := node(p.pattern.Head.Node); err != nil {
		return nil, err
	}
	for el := p.pattern.Head.Next; el != nil; el = el.Next {
		name := *el.Relationship.Variable
		v, _ := match.Get(name)
		_, bound := outer.Get(name)
		hops, isList := v.(expr.ListValue)
		if !isList {
			if err := hop(v, !bound); err != nil {
				return nil, err
			}
			if err := node(el.Node); err != nil {
				return nil, err
			}
			continue
		}
		for _, h := range hops {
			if err := hop(h, !bound); err != nil {
				return nil, err
			}
			path.Nodes = append(path.Nodes, pe.varLenNodeValue(cur))
		}
	}
	return path, nil
}
