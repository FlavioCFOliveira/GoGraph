package ir

// scope.go — what the translator knows of the plan it has built so far (rmp
// #3800).
//
// Every clause asks which variables the plan below it binds and which reads and
// writes it holds. Answering by walking that plan makes the translation of n
// clauses quadratic, and worse where [LogicalPlan.Vars] itself descends: 250
// MATCH clauses, three kilobytes, used to take minutes. The translator therefore
// keeps the answers per plan and derives those of a new plan from the answers of
// its children.
//
// The variable sets only grow along a pipeline, so they share storage: a
// [nameView] is a prefix of an append-only list, and the view of a plan and of
// the plan above it are two lengths of one list.

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// nameTable is an append-only list of distinct names, optionally layered over a
// view whose names it extends without touching that view's own table.
type nameTable struct {
	base  nameView
	names []string
	// index holds the position of every name once the list is long enough for a
	// scan to cost more than a lookup.
	index map[string]int
}

// nameIndexMin is the length from which a [nameTable] is indexed.
const nameIndexMin = 9

// nameView is an immutable set of names in the order they were added: the first n
// names of a table, after those of the table's base. The zero value is the empty
// set. A nameView belongs to one translation and is not safe for concurrent use:
// extending one view can append to the table others share.
type nameView struct {
	t *nameTable
	n int
}

// viewOf returns the set of the non-empty names of vars.
func viewOf(vars []string) nameView {
	if len(vars) == 0 {
		return nameView{}
	}
	v := nameView{t: &nameTable{names: make([]string, 0, len(vars))}}
	for _, name := range vars {
		v = v.with(name)
	}
	return v
}

// empty reports whether v has no name.
func (v nameView) empty() bool { return v.t == nil || v.n == 0 && v.t.base.empty() }

// size returns the number of names of v.
func (v nameView) size() int {
	if v.t == nil {
		return 0
	}
	return v.n + v.t.base.size()
}

// has reports whether name is in v.
func (v nameView) has(name string) bool {
	for v.t != nil {
		if v.t.index != nil {
			if i, ok := v.t.index[name]; ok && i < v.n {
				return true
			}
		} else if slices.Contains(v.t.names[:v.n], name) {
			return true
		}
		v = v.t.base
	}
	return false
}

// with returns v extended by name, which is ignored when it is empty or in v.
func (v nameView) with(name string) nameView {
	if name == "" || v.has(name) {
		return v
	}
	t := v.t
	switch {
	case t == nil:
		t = &nameTable{}
	case v.n < len(t.names):
		if t.names[v.n] == name {
			return nameView{t, v.n + 1} // another view of the table took the same step
		}
		// The table went on from here with another name: v needs its own.
		t = &nameTable{base: t.base, names: slices.Clone(t.names[:v.n])}
		if t.index = nil; v.n >= nameIndexMin {
			t.reindex()
		}
	}
	t.names = append(t.names, name)
	switch {
	case t.index != nil:
		t.index[name] = v.n
	case len(t.names) >= nameIndexMin:
		t.reindex()
	}
	return nameView{t, v.n + 1}
}

func (t *nameTable) reindex() {
	t.index = make(map[string]int, 2*len(t.names))
	for i, name := range t.names {
		t.index[name] = i
	}
}

// layer returns a set equal to v whose extensions do not touch v's table: the
// scope of a subquery or of one path over the scope it opens in.
func (v nameView) layer() nameView {
	if v.empty() {
		return nameView{}
	}
	return nameView{t: &nameTable{base: v}}
}

// slice returns the names of v in order. The caller must not modify it: views of
// one table share its array.
func (v nameView) slice() []string {
	if v.t == nil {
		return nil
	}
	own := v.t.names[:v.n:v.n]
	if v.t.base.empty() {
		return own
	}
	base := v.t.base.slice()
	if len(own) == 0 {
		return base
	}
	return slices.Concat(base, own)
}

// since returns the names v has and an earlier view o of the same table has not, and
// every name of v when the two are not of one table.
func (v nameView) since(o nameView) []string {
	if v.t != nil && v.t == o.t && v.n >= o.n {
		return v.t.names[o.n:v.n]
	}
	return v.slice()
}

// union returns the names of v and o. sup is a set known to contain v: when o is
// built over sup, or over what sup is built from, o alone is the answer, and the
// union costs nothing however long the lists are.
func (v nameView) union(o, sup nameView) nameView {
	switch {
	case o.empty():
		return v
	case v.empty():
		return o
	case o.t == v.t:
		if o.n > v.n {
			return o
		}
		return v
	case o.covers(sup):
		return o
	}
	return v.withOwn(o)
}

// covers reports whether v is visibly a superset of sup: a longer view of the
// same table, or a layer over one.
func (v nameView) covers(sup nameView) bool {
	if sup.t == nil {
		return false
	}
	for v.t != nil {
		if v.t == sup.t && v.n >= sup.n {
			return true
		}
		v = v.t.base
	}
	return false
}

// withOwn returns v extended by the names o adds to the set it is layered over.
// The base of a layer is the scope the enclosing plan passed in, so v has it.
func (v nameView) withOwn(o nameView) nameView {
	if o.t == nil {
		return v
	}
	for _, name := range o.t.names[:o.n] {
		v = v.with(name)
	}
	return v
}

// planFacts is what the translator knows of one plan.
type planFacts struct {
	// all are the variables any operator of the plan reports, inner sides of
	// subqueries included.
	all nameView
	// live are the variables in scope at the top of the plan: a Projection or an
	// EagerAggregation ends the scope below it, and the inner side of a subquery
	// is private.
	live nameView
	// vars are the variables the plan's own Vars method returns.
	vars nameView
	// beyond are the names Vars returns that are not in live: the path of a
	// NamedPath and the columns of a ProduceResults, through the operators that
	// pass their child's rows on.
	beyond []string
	// rels are the relationship variables in scope.
	rels nameView
	// paths are the named paths in scope, and hidden the passthrough columns of
	// the closest projection ([ProjectionItem.Hidden]).
	paths, hidden nameView
	// distinct are the variables whose value is another entity on every row
	// ([planFacts.rowDistinct]); leaf is the variable of the scan at the bottom,
	// which counts too unless a projection renamed a variable.
	distinct nameView
	leaf     string
	renamed  bool
	// deletes reports a DELETE anywhere in the plan.
	deletes bool
}

// facts returns what is known of p, deriving it from p's children the first time.
// The result must not be modified.
func (t *translator) facts(p LogicalPlan) *planFacts {
	if p == nil {
		return &planFacts{}
	}
	if f, ok := t.known[p]; ok {
		return f
	}
	f := t.derive(p)
	t.remember(p, f)
	return f
}

func (t *translator) remember(p LogicalPlan, f *planFacts) {
	if t.known == nil {
		t.known = make(map[LogicalPlan]*planFacts)
	}
	t.known[p] = f
}

// derive computes the facts of p from those of its children.
//
// The live arm of an operator follows one rule: an operator that forwards the
// bindings of every child is the union of theirs and its own; every other one is
// listed. TestLiveOutputVarsCoversEveryOperator fails when an operator is added
// without a decision, and TestPlanFactsMatchWalks compares every fact with a walk
// of the plan.
func (t *translator) derive(p LogicalPlan) *planFacts {
	children := p.Children()
	var buf [2]*planFacts
	kids := buf[:0]
	for _, c := range children {
		kids = append(kids, t.facts(c))
	}
	var first planFacts
	if len(kids) > 0 {
		first = *kids[0]
	}
	f := &planFacts{}
	for _, k := range kids {
		f.all = f.all.union(k.all, f.all)
		f.rels = f.rels.union(k.rels, f.rels)
		f.paths = f.paths.union(k.paths, f.paths)
		f.hidden = f.hidden.union(k.hidden, f.hidden)
		f.deletes = f.deletes || k.deletes
	}

	switch n := p.(type) {
	case *Projection:
		f.vars = viewOf(p.Vars())
		f.all = f.all.withOwn(f.vars)
		f.live = f.vars
		f.rels, f.paths, f.hidden = projectedRels(f.vars, first.rels), nameView{}, nameView{}
		for _, it := range n.Items {
			if it.Hidden {
				f.hidden = f.hidden.with(it.Name)
			}
		}
	case *EagerAggregation:
		f.vars = viewOf(p.Vars())
		f.all = f.all.withOwn(f.vars)
		f.live = f.vars
		f.rels, f.paths, f.hidden = projectedRels(f.vars, first.rels), nameView{}, nameView{}
	case *Selection, *Sort, *Top, *Limit, *Skip, *Distinct, *Eager:
		// One row out per row in: nothing is added to the child's scope.
		f.live, f.vars, f.beyond = first.live, first.vars, first.beyond
	case *NamedPath:
		f.vars = viewOf(p.Vars())
		f.all = f.all.withOwn(f.vars)
		f.live = first.live
		f.beyond = []string{n.PathName}
		f.paths = f.paths.with(n.PathName)
	case *ProduceResults:
		f.vars = viewOf(p.Vars())
		f.all = f.all.withOwn(f.vars)
		f.live = first.live
		f.beyond = n.Columns
	case *SemiApply, *AntiSemiApply:
		t.outerOnly(f, kids[0])
	case *Foreach:
		t.outerOnly(f, t.facts(n.Outer))
	case *RollUpApply:
		t.outerOnly(f, t.facts(n.Outer))
		f.vars, f.live = f.vars.with(n.CollectVar), f.live.with(n.CollectVar)
		f.all = f.all.with(n.CollectVar)
	case *CallSubquery:
		t.outerOnly(f, t.facts(n.Outer))
		for _, c := range n.Columns {
			f.vars, f.live = f.vars.with(c), f.live.with(c)
			f.all = f.all.with(c)
		}
	case *Apply, *CorrelatedApply, *OptionalApply:
		outer, inner := kids[0], kids[1]
		// The inner side starts from an Argument that holds variables of the
		// outer side, all of them for an OPTIONAL MATCH, so its sets often
		// contain the outer ones already.
		f.live = withAll(outer.live, outer.beyond).union(inner.live, outer.all)
		f.live = withAll(f.live, inner.beyond)
		f.vars = outer.vars.union(inner.vars, outer.all)
	case *Union, *UnionAll:
		f.live = withAll(first.live.union(kids[1].live, nameView{}), first.beyond)
		f.vars = first.vars
	case *Argument:
		// Reached only for an Argument the translator did not make from a scope
		// ([translator.argument]): its list is short.
		f.vars = viewOf(p.Vars())
		f.all, f.live = f.vars, f.vars
	default:
		// The operator appends its own variables to its child's row.
		f.vars = viewOf(p.Vars())
		f.all = f.all.withOwn(f.vars)
		for _, k := range kids {
			f.live = f.live.union(k.live, f.live)
		}
		f.live = f.live.withOwn(f.vars)
		switch e := p.(type) {
		case *Expand:
			f.rels = f.rels.with(e.RelVar)
		case *OptionalExpand:
			f.rels = f.rels.with(e.RelVar)
		case *VarLengthExpand:
			f.rels = f.rels.with(e.RelVar)
		case *DeleteNode, *DeleteRelationship, *DetachDelete:
			f.deletes = true
		}
	}
	deriveRowDistinct(f, p, &first, len(kids))
	return f
}

// outerOnly gives f the scope of outer: the other side of the operator is private.
func (t *translator) outerOnly(f, outer *planFacts) {
	f.live, f.vars, f.beyond = outer.live, outer.vars, outer.beyond
	f.paths, f.hidden = outer.paths, outer.hidden
}

// withAll returns v extended by names.
func withAll(v nameView, names []string) nameView {
	for _, name := range names {
		v = v.with(name)
	}
	return v
}

// projectedRels returns the members of vars that rels holds. A projection does not
// say which of its columns is a relationship, so a name is one when the child
// bound a relationship to it.
func projectedRels(vars, rels nameView) nameView {
	var out nameView
	if rels.empty() {
		return out
	}
	for _, name := range vars.slice() {
		if rels.has(name) {
			out = out.with(name)
		}
	}
	return out
}

// deriveRowDistinct sets the row-distinct variables of p: those of the entities it
// and the operators below create, above any operator that could repeat a row, and
// the variable of the leaf scan when every operator above it maps one row to at
// most one without renaming a variable.
func deriveRowDistinct(f *planFacts, p LogicalPlan, child *planFacts, kids int) {
	own := ""
	switch n := p.(type) {
	case *CreateNode:
		own = n.NodeVar
	case *CreateRelationship:
		own = n.RelVar
	case *Projection:
		f.renamed = child.renamed
		for _, it := range n.Items {
			if v, ok := it.Expr.(*ast.Variable); !ok || v.Name != it.Name {
				f.renamed = true
			}
		}
		if kids == 1 {
			f.distinct, f.leaf = child.distinct, child.leaf
		}
		return
	case *Selection, *SetProperty, *SetAllProperties, *SetLabels, *RemoveLabels,
		*RemoveProperty, *DeleteNode, *DeleteRelationship, *DetachDelete:
	case *AllNodesScan:
		f.leaf = n.NodeVar
		return
	case *NodeByLabelScan:
		f.leaf = n.NodeVar
		return
	case *NodeByIndexSeek:
		f.leaf = n.NodeVar
		return
	case *NodeByIndexRangeScan:
		f.leaf = n.NodeVar
		return
	default:
		return
	}
	if kids == 1 {
		f.distinct, f.leaf, f.renamed = child.distinct, child.leaf, child.renamed
	}
	f.distinct = f.distinct.with(own)
}

// rowDistinct returns the variables whose value is a different entity on every row
// the plan emits.
func (f *planFacts) rowDistinct() nameView {
	if f.renamed {
		return f.distinct
	}
	return f.distinct.with(f.leaf)
}

// argument returns an Argument leaf with the given tag that passes the variables
// of scope into the inner side of an operator over outer.
//
// scope is either every variable of outer (all) or the ones in scope. In the first
// case the inner side extends the same list, so uniting the two sides again costs
// nothing.
func (t *translator) argument(scope nameView, isAll bool, tag uint32) *Argument {
	a := &Argument{Variables: scope.slice(), Tag: tag}
	f := &planFacts{all: scope, live: scope.layer(), vars: scope.layer()}
	if !isAll {
		f.all = scope.layer()
	}
	t.remember(a, f)
	return a
}

// starProjectionVars returns the variables a `*` projection (`RETURN *`,
// `WITH *`) forwards from plan: every user-visible variable in scope at the top
// of plan, sorted by name.
//
// The set is the scope, not every variable of the plan: one that an earlier WITH
// dropped is not projected. From the scope it removes two kinds of name the query
// author never bound:
//
//   - synthetic names minted by the translator — anonymous pattern entities
//     (`__anon_N`, [IsSyntheticVar]), aggregate slots (`__agg_N`) and
//     pattern-comprehension slots (`__pc_N`);
//   - hidden passthrough items of the closest projection ([ProjectionItem.Hidden]),
//     which carry a pre-projection variable only so a WITH's WHERE or ORDER BY
//     can read it (`WITH a.name AS name WHERE a.x = 1`): `a` is not in scope
//     after that WITH.
//
// It adds the named paths bound in the current scope ([NamedPath.PathName]),
// which a NamedPath passes on without counting them as its scope, so `p` in
// `MATCH p = (a)-->(b) RETURN *` is projected.
//
// The columns are sorted because the openCypher TCK fixes that order:
// `MATCH p = (a)-->(b) RETURN *` has header `a | b | p` (Return7 [1]), and
// `UNWIND xs AS x UNWIND ys AS y UNWIND zs AS z RETURN *` has header
// `x | xs | y | ys | z | zs` (Unwind1 [13]), which is neither binding order nor
// its reverse. The TCK reference harness compares headers as ordered lists
// (rmp #3212, #3213).
func (t *translator) starProjectionVars(plan LogicalPlan) []string {
	f := t.facts(plan)
	out := make([]string, 0, f.live.size()+f.paths.size())
	for _, v := range f.live.slice() {
		if !isTranslatorInternalVar(v) && !f.hidden.has(v) {
			out = append(out, v)
		}
	}
	for _, v := range f.paths.slice() {
		if !f.live.has(v) && !isTranslatorInternalVar(v) && !f.hidden.has(v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}
