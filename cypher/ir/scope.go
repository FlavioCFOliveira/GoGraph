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
	// live are the variables in scope at the top of the plan, named paths
	// included: a Projection or an EagerAggregation ends the scope below it, and
	// the inner side of a subquery is private. It is the only set that says what a
	// clause over the plan can name: a variable that WITH dropped is not bound, and
	// a clause that names it binds a new one (rmp #3826).
	live nameView
	// vars are the variables the plan's own Vars method returns.
	vars nameView
	// beyond are the names Vars returns that are not in live: the columns of a
	// ProduceResults, through the operators that pass their child's rows on.
	beyond []string
	// rels are the relationship variables in scope.
	rels nameView
	// loose are the variables in scope whose value may be no entity: no pattern
	// bound them, and the plan does not tell what they hold. checked are those of
	// them an [EntityCheck] below has passed.
	loose, checked nameView
	// distinct are the variables whose value is another entity on every row
	// ([planFacts.rowDistinct]); leaf is the variable of the scan at the bottom,
	// which counts too.
	distinct nameView
	leaf     string
	// deletes reports a DELETE anywhere in the plan.
	deletes bool
	// gone says that a variable in scope can hold an entity that is deleted: the plan, or
	// the one around it, deletes, or the entity comes from a transaction before this one
	// (`CALL { … } IN TRANSACTIONS`).
	gone bool
	// whole reports that a `*` over the plan stands for exactly its columns ([starIsWhole]).
	whole bool
	// nodes are variables in scope known to hold a node, relations those known to hold a
	// relationship or a list of them, and plain those known to hold no entity, not even
	// inside a list or a map. A variable in none of them may hold anything. They belong
	// to the binding: a WITH that gives a name to something else changes them, which
	// rels, kept by name, does not tell (rmp #3903).
	nodes, relations, plain nameView
	// oneRow says that the plan emits at most one row for each run of it.
	oneRow bool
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
	for i, k := range kids {
		f.rels = f.rels.union(k.rels, f.rels)
		f.gone = f.gone || k.gone
		if i > 0 && innerIsPrivate(p) {
			// The other sets are those of the first child ([planFacts.outerOnly]). To unite
			// them all the same extended the list the outer scope shares, and the next
			// operator had to copy the whole list.
			f.deletes = f.deletes || k.deletes
			continue
		}
		f.loose = f.loose.union(k.loose, f.loose)
		f.checked = f.checked.union(k.checked, f.checked)
		f.deletes = f.deletes || k.deletes
		f.nodes = f.nodes.union(k.nodes, f.nodes)
		f.relations = f.relations.union(k.relations, f.relations)
		f.plain = f.plain.union(k.plain, f.plain)
	}

	switch n := p.(type) {
	case *Projection, *EagerAggregation:
		f.vars = viewOf(p.Vars())
		f.live = f.vars
		f.rels = projectedRels(f.vars, first.rels)
		f.loose, f.checked = projectedLoose(p, &first), nameView{}
		f.nodes, f.relations, f.plain = projectedKinds(p, &first)
	case *Selection, *Sort, *Top, *Limit, *Skip, *Distinct, *Eager, *EntityCheck:
		// One row out per row in: nothing is added to the child's scope.
		f.live, f.vars, f.beyond = first.live, first.vars, first.beyond
		if c, ok := p.(*EntityCheck); ok {
			f.checked = withAll(withAll(withAll(f.checked, c.Nodes), c.Rels), c.RelLists)
		}
	case *NamedPath:
		f.vars = viewOf(p.Vars())
		f.live = first.live.with(n.PathName)
	case *ProduceResults:
		f.vars = viewOf(p.Vars())
		f.live = first.live
		f.beyond = n.Columns
	case *SemiApply, *AntiSemiApply:
		f.outerOnly(kids[0])
	case *Foreach:
		f.outerOnly(t.facts(n.Outer))
	case *MergeActions:
		f.outerOnly(t.facts(n.Merge))
	case *RollUpApply:
		f.outerOnly(t.facts(n.Outer))
		f.vars, f.live = f.vars.with(n.CollectVar), f.live.with(n.CollectVar)
		f.loose = f.loose.with(n.CollectVar)
	case *CallSubquery:
		f.outerOnly(t.facts(n.Outer))
		f.gone = f.gone || n.InTransactions
		for _, c := range n.Columns {
			f.vars, f.live = f.vars.with(c), f.live.with(c)
			if inner := t.facts(n.Inner); inner.loose.has(c) {
				f.loose = f.loose.with(c)
			}
		}
	case *Apply, *CorrelatedApply, *OptionalApply:
		outer, inner := kids[0], kids[1]
		// The inner side of an OPTIONAL MATCH starts from an Argument that holds
		// the scope of the outer side, so its sets contain the outer ones already:
		// Vars of an operator is part of its scope.
		f.live = withAll(outer.live.union(inner.live, outer.live), outer.beyond)
		f.live = withAll(f.live, inner.beyond)
		f.vars = outer.vars.union(inner.vars, outer.live)
	case *Union, *UnionAll:
		f.live = withAll(first.live.union(kids[1].live, nameView{}), first.beyond)
		f.vars = first.vars
		// The two sides may give one column to values of two kinds.
		f.nodes, f.relations, f.plain = nameView{}, nameView{}, nameView{}
	case *Argument:
		// Reached only for an Argument the translator did not make from a scope
		// ([translator.argument]): its list is short.
		f.vars = viewOf(p.Vars())
		f.live = f.vars
	default:
		// The operator appends its own variables to its child's row.
		f.vars = viewOf(p.Vars())
		for _, k := range kids {
			f.live = f.live.union(k.live, f.live)
		}
		f.live = f.live.withOwn(f.vars)
		switch e := p.(type) {
		case *AllNodesScan:
			f.nodes = f.nodes.with(e.NodeVar)
		case *NodeByLabelScan:
			f.nodes = f.nodes.with(e.NodeVar)
		case *CreateNode:
			f.nodes = f.nodes.with(e.NodeVar)
		case *Expand:
			f.rels = f.rels.with(e.RelVar)
			f.relations = f.relations.with(e.RelVar)
			f.nodes = f.nodes.with(e.ToVar)
		case *OptionalExpand:
			f.rels = f.rels.with(e.RelVar)
			f.relations = f.relations.with(e.RelVar)
			f.nodes = f.nodes.with(e.ToVar)
		case *VarLengthExpand:
			if e.BindsFrom {
				f.nodes = f.nodes.with(e.FromVar)
			}
			f.rels = f.rels.with(e.RelVar)
			f.relations = f.relations.with(e.RelVar)
			f.nodes = f.nodes.with(e.ToVar)
			f.live = f.live.with(e.PathVar)
		case *Unwind:
			f.loose = f.loose.with(e.ElementVar)
			if first.holdsNoEntity(e.ListExpr) {
				f.plain = f.plain.with(e.ElementVar)
			}
		case *ProcedureCall:
			f.loose = withAll(f.loose, e.YieldVars)
		case *DeleteNode, *DeleteRelationship, *DetachDelete:
			f.deletes, f.gone = true, true
		}
	}
	deriveRowDistinct(f, p, &first, len(kids))
	f.oneRow = oneRow(p, kids)
	f.whole = starIsWhole(p, &first)
	return f
}

// innerIsPrivate reports whether p passes on the scope of its first child only, but for the
// relationships ([planFacts.outerOnly]).
func innerIsPrivate(p LogicalPlan) bool {
	switch p.(type) {
	case *SemiApply, *AntiSemiApply, *Foreach, *RollUpApply, *CallSubquery, *MergeActions:
		return true
	}
	return false
}

// oneRow reports whether p emits at most one row, given the facts of its children.
func oneRow(p LogicalPlan, kids []*planFacts) bool {
	switch n := p.(type) {
	case *Argument:
		return true
	case *EagerAggregation:
		return len(n.GroupBy) == 0
	case *Limit:
		if n.CountExpr == nil && n.Count <= 1 {
			return true
		}
	case *Selection, *Projection, *Sort, *Top, *Skip, *Distinct, *Eager, *EntityCheck, *NamedPath, *ProduceResults,
		*CreateNode, *CreateRelationship, *SetProperty, *SetAllProperties, *SetLabels, *RemoveLabels, *RemoveProperty,
		*DeleteNode, *DeleteRelationship, *DetachDelete, *Foreach, *SemiApply, *AntiSemiApply, *RollUpApply, *MergeActions:
		// One row at most for each row of the first child.
	default:
		return false
	}
	return len(kids) == 0 || kids[0].oneRow
}

// projectedKinds returns the columns of a Projection or an EagerAggregation known to hold
// a node, those known to hold a relationship, and those known to hold no entity
// ([planFacts.nodes]).
func projectedKinds(p LogicalPlan, child *planFacts) (nodes, relations, plain nameView) {
	add := func(name string, e ast.Expression) {
		v, isVar := e.(*ast.Variable)
		switch {
		case isVar && child.nodes.has(v.Name):
			nodes = nodes.with(name)
		case isVar && child.relations.has(v.Name):
			relations = relations.with(name)
		case child.holdsNoEntity(e):
			plain = plain.with(name)
		}
	}
	switch n := p.(type) {
	case *Projection:
		for i := range n.Items {
			add(n.Items[i].Name, n.Items[i].Expr)
		}
	case *EagerAggregation:
		for i, name := range n.GroupBy {
			if i < len(n.GroupByExprs) {
				add(name, n.GroupByExprs[i])
			}
		}
	}
	return nodes, relations, plain
}

// holdsNoEntity reports whether the value of e over the rows of f is known to hold no
// node, relationship or path. A property never holds one, and neither does a parameter.
func (f *planFacts) holdsNoEntity(e ast.Expression) bool {
	all := func(es ...ast.Expression) bool {
		return !slices.ContainsFunc(es, func(e ast.Expression) bool { return e != nil && !f.holdsNoEntity(e) })
	}
	switch n := e.(type) {
	case *ast.Parameter, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral:
		return true
	case *ast.Variable:
		return f.plain.has(n.Name)
	case *ast.Property:
		if v, ok := n.Receiver.(*ast.Variable); ok && (f.nodes.has(v.Name) || f.relations.has(v.Name)) {
			return true
		}
		return all(n.Receiver)
	case *ast.SubscriptExpr:
		return all(n.Expr)
	case *ast.BinaryOp:
		return all(n.Left, n.Right)
	case *ast.UnaryOp:
		return all(n.Operand)
	case *ast.ListLiteral:
		return all(n.Elements...)
	case *ast.MapLiteral:
		return all(n.Values...)
	case *ast.FunctionInvocation:
		return n.Builtin() != "" && all(n.Args...)
	}
	return false
}

// outerOnly gives f the scope of outer: the other side of the operator is private.
func (f *planFacts) outerOnly(outer *planFacts) {
	f.live, f.vars, f.beyond = outer.live, outer.vars, outer.beyond
	f.loose, f.checked = outer.loose, outer.checked
	f.nodes, f.relations, f.plain = outer.nodes, outer.relations, outer.plain
}

// withAll returns v extended by names.
func withAll(v nameView, names []string) nameView {
	for _, name := range names {
		v = v.with(name)
	}
	return v
}

// projectedLoose returns the columns of a Projection or an EagerAggregation that may
// hold no entity: every one but those that project a variable known to hold one.
func projectedLoose(p LogicalPlan, child *planFacts) nameView {
	var out nameView
	add := func(name string, e ast.Expression) {
		if v, ok := e.(*ast.Variable); ok && (!child.loose.has(v.Name) || child.checked.has(v.Name)) {
			return
		}
		out = out.with(name)
	}
	switch n := p.(type) {
	case *Projection:
		for i := range n.Items {
			add(n.Items[i].Name, n.Items[i].Expr)
		}
	case *EagerAggregation:
		for i, name := range n.GroupBy {
			if i < len(n.GroupByExprs) {
				add(name, n.GroupByExprs[i])
			} else {
				add(name, nil)
			}
		}
		for i := range n.Aggregates {
			add(n.Aggregates[i].OutputName, nil)
		}
	}
	return out
}

// checkEntities returns plan, or plan under an [EntityCheck], for a clause whose
// patterns are pat: a variable of unknown kind that pat names must hold what the
// place it takes asks for.
func (t *translator) checkEntities(plan LogicalPlan, paths ...*ast.PathPattern) LogicalPlan {
	if plan == nil {
		return nil
	}
	f := t.facts(plan)
	if f.loose.empty() {
		return plan
	}
	c := &EntityCheck{Child: plan}
	type place struct {
		of   *[]string
		name string
	}
	added := map[place]struct{}{}
	add := func(to *[]string, name *string) {
		if name == nil || !f.loose.has(*name) || f.checked.has(*name) {
			return
		}
		if _, dup := added[place{to, *name}]; !dup {
			added[place{to, *name}] = struct{}{}
			*to = append(*to, *name)
		}
	}
	for _, pp := range paths {
		if pp == nil {
			continue
		}
		for el := pp.Head; el != nil; el = el.Next {
			if el.Node != nil {
				add(&c.Nodes, el.Node.Variable)
			}
			if rp := el.Relationship; rp != nil {
				if rp.Range != nil {
					add(&c.RelLists, rp.Variable)
				} else {
					add(&c.Rels, rp.Variable)
				}
			}
		}
	}
	if len(c.Nodes)+len(c.Rels)+len(c.RelLists) == 0 {
		return plan
	}
	return c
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
// most one. A projection gives them the names of its columns.
func deriveRowDistinct(f *planFacts, p LogicalPlan, child *planFacts, kids int) {
	own := ""
	switch n := p.(type) {
	case *CreateNode:
		own = n.NodeVar
	case *CreateRelationship:
		own = n.RelVar
	case *Projection:
		below := child.rowDistinct()
		if kids != 1 || below.empty() {
			return
		}
		for _, it := range n.Items {
			if v, ok := it.Expr.(*ast.Variable); ok && below.has(v.Name) {
				f.distinct = f.distinct.with(it.Name)
			}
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
		f.distinct, f.leaf = child.distinct, child.leaf
	}
	f.distinct = f.distinct.with(own)
}

// rowDistinct returns the variables whose value is a different entity on every row
// the plan emits.
func (f *planFacts) rowDistinct() nameView {
	return f.distinct.with(f.leaf)
}

// argument returns an Argument leaf with the given tag that passes the scope of
// outer, the outer side of an operator, into its inner side.
//
// joined says that the inner side's variables join the outer scope, as those of an
// OPTIONAL MATCH do. Its scope then extends the list of the outer one, so uniting
// the two costs nothing and a chain of such clauses keeps one list. A private inner
// side extends a layer, which leaves that list to the clauses after it.
func (t *translator) argument(outer *planFacts, joined bool, tag uint32) *Argument {
	scope := outer.live
	a := &Argument{Variables: scope.slice(), Tag: tag}
	f := &planFacts{live: scope, vars: scope.layer(), loose: outer.loose, checked: outer.checked,
		nodes: outer.nodes, relations: outer.relations, plain: outer.plain, oneRow: true, gone: outer.gone}
	if !joined {
		f.live = scope.layer()
	}
	t.remember(a, f)
	return a
}

// expandStar returns proj with a `*` that items follow (`RETURN *, 1 AS y`) written
// out as the variables it stands for over child. A lone `*` stays as it is.
func (t *translator) expandStar(proj *ast.Projection, child LogicalPlan) (*ast.Projection, error) {
	if proj == nil || !proj.All || len(proj.Items) == 0 {
		return proj, nil
	}
	vars := t.starProjectionVars(child)
	if err := t.writeOut(len(vars)); err != nil {
		return nil, err
	}
	out := *proj
	out.All = false
	out.Items = make([]*ast.ProjectionItem, 0, len(vars)+len(proj.Items))
	for _, v := range vars {
		out.Items = append(out.Items, &ast.ProjectionItem{Pos: proj.Pos, Expr: &ast.Variable{Name: v, Pos: proj.Pos}})
	}
	out.Items = append(out.Items, proj.Items...)
	return &out, nil
}

// starColumnBytes is the memory of one column a `*` stands for: its item, its name in the
// tables of the translation, and what the operator built for it keeps
// (TestStarColumnBytes).
const starColumnBytes = 768

// writeOut accounts for columns a `*` stands for, before they are written out. A text of n
// bytes can repeat a `*` n/7 times over n/11 columns, so their number is a product, which
// nothing in the length of the text bounds (rmp #4048).
func (t *translator) writeOut(columns int) error {
	if t.reserve == nil {
		return nil
	}
	return t.reserve(int64(columns) * starColumnBytes)
}

// starIsWhole reports whether p emits exactly the columns a `*` over it stands for, given
// the facts of its first child: it ends in a projection none of whose columns is one of the
// translator, under operators that pass its rows on. A `WITH *` over it changes nothing.
func starIsWhole(p LogicalPlan, child *planFacts) bool {
	switch n := p.(type) {
	case *Projection:
		return !slices.ContainsFunc(n.Items, func(it ProjectionItem) bool {
			return it.Hidden || isTranslatorInternalVar(it.Name)
		})
	case *Selection, *Sort, *Top, *Limit, *Skip, *Distinct, *EntityCheck:
		return child.whole
	}
	return false
}

// starProjectionVars returns the variables a `*` projection (`RETURN *`,
// `WITH *`) forwards from plan: every user-visible variable in scope at the top
// of plan, sorted by name.
//
// The set is the scope, not every variable of the plan: one that an earlier WITH
// dropped is not projected. From the scope it removes the synthetic names minted by
// the translator, which the query author never bound: anonymous pattern entities
// (`__anon_N`, [IsSyntheticVar]), aggregate slots (`__agg_N`) and
// pattern-comprehension slots (`__pc_N`).
//
// The columns are sorted because the openCypher TCK fixes that order:
// `MATCH p = (a)-->(b) RETURN *` has header `a | b | p` (Return7 [1]), and
// `UNWIND xs AS x UNWIND ys AS y UNWIND zs AS z RETURN *` has header
// `x | xs | y | ys | z | zs` (Unwind1 [13]), which is neither binding order nor
// its reverse. The TCK reference harness compares headers as ordered lists
// (rmp #3212, #3213).
func (t *translator) starProjectionVars(plan LogicalPlan) []string {
	live := t.facts(plan).live
	out := make([]string, 0, live.size())
	for _, v := range live.slice() {
		if !isTranslatorInternalVar(v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}
