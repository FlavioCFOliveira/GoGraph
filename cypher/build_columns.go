package cypher

// build_columns.go — what keeps the physical build linear in the number of
// clauses (rmp #3828, #3839).
//
// The build threads ONE column map through the plan: a node adds its columns to
// the map its child left. Three questions used to be answered by reading or
// copying that whole map at every node, which is quadratic over a chain of
// clauses. Each has its answer here, and so has the search of a join key, which read
// every variable below the join:
//
//   - the width of the row, by [buildOpts.columns], which remembers it from one
//     node to the next;
//   - the layout an operator evaluates its rows against, by [columnsRead] and
//     [columnsFor], which keep only the columns the expression can read;
//   - the relationship and path facts one arm of an Apply registers, by
//     [buildOpts.beginArm], which gives the arm maps of its own;
//   - the columns and facts a body with bindings of its own starts from — the inner
//     plan of a SemiApply, AntiSemiApply or RollUpApply, a CALL branch, a FOREACH
//     body — by [buildOpts.beginBody], which gives the body the part of both that
//     its plan names;
//   - the arm of an Apply that binds a variable, by [buildOpts.joinKey].
//
// # Keys that are not variables
//
// The build's map also holds names no statement binds: the text of a projected
// expression, and names minted for columns nobody can name (__dup, __opt_dup,
// __anon_*). A layout made by [columnsRead], [columnsFor] or [columnsForAll] leaves
// them out unless they are asked for, because its readers cannot ask for them: an
// expression reads a row by the name of an [ast.Variable], and a write operator by
// the names in its plan node, which the caller passes. The text of an expression is
// looked up only while a projection, a sort, an aggregation or a procedure call is
// built, in the build's map. A body is built from a map of beginBody, which
// therefore keeps the expression texts of its plan too ([planNames]).
//
// # Sharing
//
// The one map the build writes never leaves the build: an operator receives a map
// made for it alone, and no operator writes the map it receives. Everything in this
// file is state of one build, owned by its goroutine: a plan executed concurrently
// is built once per execution, and the cached logical plan is only read.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// knownWidth is the row width of the column map the build is at, as [schemaWidth]
// computes it. The zero value knows nothing.
//
// It does not say which map it describes: remembering the map would move the one of
// every Apply arm to the heap. The rules of [buildOpts.enterNode] make the map the
// one its reader holds.
type knownWidth struct {
	known bool
	// entries is len(schema) when the width was noted. It is a second line of
	// defence: a map that gained or lost a name since is measured again.
	entries, width int32
}

// fits reports whether k can describe schema as it is now.
func (k *knownWidth) fits(schema map[string]int) bool {
	return k.known && int(k.entries) == len(schema)
}

// enterNode and leaveNode bracket the build of plan. A width survives them only
// when a node says so: into the node when its parent called
// [buildOpts.handWidth], and out of it when the node itself called
// [buildOpts.noteWidth] or [buildOpts.keepWidth] last. A node that knows nothing
// of widths therefore forgets the width of a map it may have written, and a node
// that asks for one asks right after its child returned, with the map it gave the
// child, or first thing, with the map its parent handed in.
func (b *buildOpts) enterNode() {
	if b == nil {
		return
	}
	if !b.widthHanded {
		b.width = knownWidth{}
	}
	b.widthHanded, b.widthOf = false, nil
}

func (b *buildOpts) leaveNode(plan ir.LogicalPlan) {
	if b != nil && b.widthOf != plan {
		b.width = knownWidth{}
	}
}

// columns returns [schemaWidth] of schema, without reading the map when its width
// is known.
func (b *buildOpts) columns(schema map[string]int) int {
	if b == nil {
		return schemaWidth(schema)
	}
	if !b.width.fits(schema) {
		b.setWidth(schema, schemaWidth(schema))
	}
	return int(b.width.width)
}

func (b *buildOpts) setWidth(schema map[string]int, width int) {
	// A row has far fewer than 2^31 columns: each is a name of the statement.
	b.width = knownWidth{known: true, entries: int32(len(schema)), width: int32(width)}
}

// noteWidth records that plan leaves schema with the given width. It must follow
// the last write plan makes to schema.
func (b *buildOpts) noteWidth(plan ir.LogicalPlan, schema map[string]int, width int) {
	if b != nil {
		b.setWidth(schema, width)
		b.widthOf = plan
	}
}

// keepWidth records that plan has not written the column map since the build of its
// last child returned.
func (b *buildOpts) keepWidth(plan ir.LogicalPlan) {
	if b != nil {
		b.widthOf = plan
	}
}

// handWidth lets the next child built start from the width known now. The caller
// must not have written the column map since that width was known, and must build
// the child next.
func (b *buildOpts) handWidth() {
	if b != nil {
		b.widthHanded = true
	}
}

// bindLeaf binds node, the variable of the access path that serves plan, to the next
// column of schema, and records the width plan leaves.
func (b *buildOpts) bindLeaf(plan ir.LogicalPlan, schema map[string]int, node string) {
	col := b.columns(schema)
	schema[node] = col
	b.noteWidth(plan, schema, col+1)
}

// pruneColumnsMin is the number of names up to which a layout is kept whole:
// finding the names an expression reads would cost more than it saves.
const pruneColumnsMin = 8

// columnsRead returns the part of schema e can read, or schema itself when schema
// is small or e can read a variable it does not name ([exprVarRefs]). The caller
// must copy the result before it keeps it.
func columnsRead(schema map[string]int, e ast.Expression) map[string]int {
	if len(schema) <= pruneColumnsMin {
		return schema
	}
	return writeEvalRowSchema(schema, e)
}

// columnsFor returns a map of its own with the columns of schema an operator reads:
// those named and those e can read. e may be nil. The map holds every column when
// schema is small or e can read a variable it does not name.
func columnsFor(schema map[string]int, e ast.Expression, names ...string) map[string]int {
	return columnsForAll(schema, []ast.Expression{e}, names)
}

// columnsForAll is [columnsFor] for several expressions. A name may be empty.
func columnsForAll(schema map[string]int, exprs []ast.Expression, names []string) map[string]int {
	if len(schema) <= pruneColumnsMin {
		return copySchema(schema)
	}
	refs := make(map[string]struct{}, 4)
	if !exprVarRefsAll(exprs, refs) {
		return copySchema(schema)
	}
	out := make(map[string]int, len(refs)+len(names))
	for name := range refs {
		if col, ok := schema[name]; ok {
			out[name] = col
		}
	}
	for _, name := range names {
		if col, ok := schema[name]; ok {
			out[name] = col
		}
	}
	return out
}

// relColumns returns the columns of the relationship variables names, those of the
// earlier hops of a clause, without the ones schema does not have. The hops of a chain
// share one list, of which each reads a prefix: a list for each would grow with the
// square of the hops (rmp #3985). The caller must not change it.
func (b *buildOpts) relColumns(names []string, schema map[string]int) []int {
	var shared []int
	if b != nil {
		shared = b.relCols
	}
	n := 0
	for _, name := range names {
		col, ok := schema[name]
		if !ok {
			continue
		}
		if n == len(shared) {
			shared = append(shared, col)
		} else if shared[n] != col {
			// Another chain: a list of its own, as operators hold this one.
			shared = append(append(make([]int, 0, len(names)), shared[:n]...), col)
		}
		n++
	}
	if b != nil {
		b.relCols = shared
	}
	return shared[:n:n]
}

// armFacts holds the relationship and path facts of the plan around an Apply while
// the Apply's inner arm is built.
type armFacts struct {
	edgeVarMeta  map[string]edgeVarInfo
	pathVarMeta  map[string]pathVarInfo
	pathVarChain map[string]pathChainInfo
	vleRelMeta   map[string]vleRelInfo
	tripletLen   int
}

// beginArm sets the facts registered so far aside and leaves the maps empty for the
// inner arm of a plain Apply. The arm runs on rows of its own and reads none of
// them. The bind plans made so far are resolved first, because they do read them:
// the subtree they belong to is complete.
func (b *buildOpts) beginArm() armFacts {
	if b == nil {
		return armFacts{}
	}
	b.flushBindPlans()
	outer := armFacts{b.edgeVarMeta, b.pathVarMeta, b.pathVarChain, b.vleRelMeta, len(b.expandTripletSeq)}
	b.edgeVarMeta, b.pathVarMeta, b.pathVarChain, b.vleRelMeta = nil, nil, nil, nil
	return outer
}

// endArm resolves the arm's bind plans, moves the columns of the facts the arm
// registered behind the outerWidth columns of the outer row, and adds the facts to
// those set aside by beginArm.
//
// A relationship variable both arms register keeps the rule that preceded this
// function: the direction of the two hops is demoted when they disagree, and the
// arm's columns are not moved.
func (b *buildOpts) endArm(outer armFacts, outerWidth int) {
	if b == nil {
		return
	}
	b.flushBindPlans()
	var both map[string]struct{}
	for name, info := range b.edgeVarMeta {
		prev, again := outer.edgeVarMeta[name]
		if !again {
			continue
		}
		b.edgeVarMeta[name] = demoteRelDirOnDisagreement(&info, &prev)
		if both == nil {
			both = make(map[string]struct{})
		}
		both[name] = struct{}{}
	}
	shiftApplyMetaColumns(b, outerWidth, both, nil, nil, nil, outer.tripletLen)
	b.edgeVarMeta = addFacts(outer.edgeVarMeta, b.edgeVarMeta)
	b.pathVarMeta = addFacts(outer.pathVarMeta, b.pathVarMeta)
	b.pathVarChain = addFacts(outer.pathVarChain, b.pathVarChain)
	b.vleRelMeta = addFacts(outer.vleRelMeta, b.vleRelMeta)
}

// addFacts adds the entries of arm to outer and returns the result; it takes
// ownership of both.
func addFacts[V any](outer, arm map[string]V) map[string]V {
	if len(outer) == 0 {
		return arm
	}
	for name, info := range arm {
		outer[name] = info
	}
	return outer
}

// outerRowKey is the key [buildOpts.beginBody] adds to a body's columns to keep the
// width of the outer row when no column it keeps is the last one. It is a scalar
// column, so nothing reads the value there as an entity.
const outerRowKey = "__outer_row"

// bodyScope holds what [buildOpts.beginBody] sets aside.
type bodyScope struct {
	facts       scopeFacts
	writeSchema map[string]int
}

// beginBody returns the column map a body with private bindings is built with, and
// sets the scope facts of the enclosing plan aside until [buildOpts.endBody]. The
// body runs on rows that start with the outer row, width columns wide, so the map
// holds the outer columns and the facts those the outer plan registered: all of
// them, or only those of the names plan mentions when it names everything it can
// read ([planNames]). schema itself is not given to the body, which rewrites its map
// at every projection.
//
// The bind plans made so far are resolved first, against the facts they were made
// under. The caller must build plan next.
func (b *buildOpts) beginBody(plan ir.LogicalPlan, schema map[string]int, width int) (map[string]int, bodyScope) {
	var names map[string]struct{}
	prune := false
	if len(schema) > pruneColumnsMin {
		facts := b.bodyNamesOf(plan)
		names, prune = facts.names, facts.all
	}
	var body map[string]int
	if prune {
		body = pick(schema, names)
	} else {
		body = copySchema(schema)
	}
	keepsWidth := !prune || schemaWidth(body) == width
	if !keepsWidth {
		body[outerRowKey] = width - 1
	}
	if b == nil {
		return body, bodyScope{}
	}
	b.flushBindPlans()
	outer := bodyScope{writeSchema: b.writeSchema, facts: scopeFacts{
		scalarCols: b.scalarCols, projAliasScalarCols: b.projAliasScalarCols, aggKeyScalarCols: b.aggKeyScalarCols,
		edgeVarMeta: b.edgeVarMeta, pathVarMeta: b.pathVarMeta, pathVarChain: b.pathVarChain, vleRelMeta: b.vleRelMeta,
	}}
	b.writeSchema = body
	if prune {
		b.scalarCols, b.projAliasScalarCols, b.aggKeyScalarCols = pick(b.scalarCols, names), pick(b.projAliasScalarCols, names), pick(b.aggKeyScalarCols, names)
		b.edgeVarMeta, b.pathVarMeta = pick(b.edgeVarMeta, names), pick(b.pathVarMeta, names)
		b.pathVarChain, b.vleRelMeta = pick(b.pathVarChain, names), pick(b.vleRelMeta, names)
	} else {
		all := b.snapshotScopeFacts()
		b.scalarCols, b.projAliasScalarCols, b.aggKeyScalarCols = all.scalarCols, all.projAliasScalarCols, all.aggKeyScalarCols
		b.edgeVarMeta, b.pathVarMeta, b.pathVarChain, b.vleRelMeta = all.edgeVarMeta, all.pathVarMeta, all.pathVarChain, all.vleRelMeta
	}
	if !keepsWidth {
		b.scalarCols = addFact(b.scalarCols, outerRowKey)
	}
	b.setWidth(body, width)
	b.handWidth()
	return body, outer
}

// endBody resolves the bind plans of the body and puts back the facts beginBody set
// aside. The body wrote neither them nor the column map of the enclosing plan.
func (b *buildOpts) endBody(outer bodyScope) {
	if b == nil {
		return
	}
	b.flushBindPlans()
	f := &outer.facts
	b.scalarCols, b.projAliasScalarCols, b.aggKeyScalarCols = f.scalarCols, f.projAliasScalarCols, f.aggKeyScalarCols
	b.edgeVarMeta, b.pathVarMeta, b.pathVarChain, b.vleRelMeta = f.edgeVarMeta, f.pathVarMeta, f.pathVarChain, f.vleRelMeta
	b.writeSchema = outer.writeSchema
}

// pick returns a map of its own with the entries of m whose key is in names, or nil
// when m is empty.
func pick[V any](m map[string]V, names map[string]struct{}) map[string]V {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]V, min(len(m), len(names)))
	for name := range names {
		if v, ok := m[name]; ok {
			out[name] = v
		}
	}
	return out
}

// bodyNames is the answer of [planNames] for one body: the names it mentions, and whether
// they are all it can read. Read-only once made.
type bodyNames struct {
	names map[string]struct{}
	all   bool
}

// bodyNamesOf returns the [bodyNames] of plan, walked once for a cached plan (rmp #3381).
func (b *buildOpts) bodyNamesOf(plan ir.LogicalPlan) bodyNames {
	if b == nil || b.layoutMemo == nil {
		return deriveBodyNames(plan)
	}
	return planFact(b.layoutMemo, &b.layoutMemo.bodyNames, plan, deriveBodyNames)
}

func deriveBodyNames(plan ir.LogicalPlan) bodyNames {
	names := make(map[string]struct{}, 8)
	return bodyNames{names: names, all: planNames(plan, names)}
}

// planNames adds to names every name the build of plan can look up in its column map
// or in the scope facts — the variables of its nodes, the variables its expressions
// mention at any depth, subquery bodies and patterns included, and the text of the
// expressions it projects, groups or sorts by — and reports whether it listed them
// all. It reports false for a node kind it does not know, such as a MERGE or a
// procedure call, and for an expression with a nested `*`. A superset is harmless: an
// extra name keeps a column.
//
// [ir.Argument] mentions nothing: its Variables list the whole outer row, which its
// operator forwards by position.
func planNames(plan ir.LogicalPlan, names map[string]struct{}) bool {
	if plan == nil {
		return true
	}
	add := func(ns ...string) {
		for _, n := range ns {
			names[n] = struct{}{}
		}
	}
	ok := true
	exprs := func(es ...ast.Expression) {
		for _, e := range es {
			ok = ok && exprNames(e, names)
		}
	}
	sortItems := func(items []ir.SortItem) {
		for i := range items {
			add(items[i].Expression)
			exprs(items[i].Expr)
		}
	}
	switch p := plan.(type) {
	case *ir.Argument, *ir.Distinct, *ir.Eager, *ir.Union, *ir.UnionAll,
		*ir.CorrelatedApply, *ir.OptionalApply, *ir.SemiApply, *ir.AntiSemiApply, *ir.Foreach:
	case *ir.Apply:
		if p.Disjoint != nil {
			add(p.Disjoint.Outer...)
			add(p.Disjoint.Inner...)
		}
	case *ir.RollUpApply:
		add(p.CollectVar)
	case *ir.CallSubquery:
		if p.InTransactions {
			return false
		}
		add(p.Columns...)
	case *ir.AllNodesScan:
		add(p.NodeVar)
	case *ir.NodeByLabelScan:
		add(p.NodeVar)
	case *ir.Expand:
		add(p.FromVar, p.RelVar, p.ToVar, p.PathVar, p.IntoVar)
		add(p.SiblingRelVars...)
	case *ir.OptionalExpand:
		add(p.FromVar, p.RelVar, p.ToVar)
	case *ir.VarLengthExpand:
		add(p.FromVar, p.RelVar, p.ToVar, p.PathVar, p.ListVar)
		add(p.ExcludedRelVars...)
	case *ir.ShortestPath:
		add(p.FromVar, p.ToVar, p.PathVar, p.RelVar)
	case *ir.ProjectEndpoints:
		add(p.RelVar, p.StartVar, p.EndVar)
	case *ir.NamedPath:
		add(p.PathName)
		for i := range p.Chain {
			add(p.Chain[i].NodeVar, p.Chain[i].RelVar)
		}
	case *ir.Selection:
		if p.PredicateExpr == nil {
			return false
		}
		exprs(p.PredicateExpr)
	case *ir.Projection:
		for i := range p.Items {
			if p.Items[i].Expr == nil {
				return false
			}
			add(p.Items[i].Name, p.Items[i].Expression)
			exprs(p.Items[i].Expr)
		}
	case *ir.EagerAggregation:
		add(p.GroupBy...)
		exprs(p.GroupByExprs...)
		for i := range p.Aggregates {
			add(p.Aggregates[i].OutputName, p.Aggregates[i].Argument)
			exprs(p.Aggregates[i].ArgumentExpr, p.Aggregates[i].SecondArgExpr)
		}
	case *ir.Sort:
		sortItems(p.SortItems)
	case *ir.Top:
		sortItems(p.SortItems)
		exprs(p.LimitExpr, p.OffsetExpr)
	case *ir.Limit:
		exprs(p.CountExpr)
	case *ir.Skip:
		exprs(p.CountExpr)
	case *ir.Unwind:
		if p.ListExpr == nil {
			return false
		}
		add(p.ElementVar, p.ListExpression)
		exprs(p.ListExpr)
	case *ir.ProduceResults:
		add(p.Columns...)
	case *ir.CreateNode:
		add(p.NodeVar)
		exprs(p.PropertiesExpr, p.Properties)
	case *ir.CreateRelationship:
		add(p.StartVar, p.EndVar, p.RelVar)
		exprs(p.PropertiesExpr, p.Properties)
	case *ir.SetProperty:
		add(p.EntityVar, p.Value)
		exprs(p.ValueExpr)
	case *ir.SetAllProperties:
		add(p.EntityVar, p.SourceVar)
		exprs(p.MapAST, p.ExprAST)
		if p.MapLiteral != nil {
			exprs(p.MapLiteral)
		}
	case *ir.SetLabels:
		add(p.NodeVar)
	case *ir.RemoveProperty:
		add(p.EntityVar)
	case *ir.RemoveLabels:
		add(p.NodeVar)
	case *ir.DeleteNode:
		add(p.NodeVar)
		exprs(p.TargetExpr)
	case *ir.DetachDelete:
		add(p.NodeVar)
		exprs(p.TargetExpr)
	case *ir.DeleteRelationship:
		add(p.RelVar)
	default:
		return false
	}
	for _, c := range plan.Children() {
		ok = ok && planNames(c, names)
	}
	return ok
}

// exprNames adds to names every variable e mentions, wherever [ast.Walk] finds it,
// and reports false when e holds a clause whose reads are not names: a projection of
// `*`, or an updating or CALL { } clause.
func exprNames(e ast.Expression, names map[string]struct{}) bool {
	if e == nil {
		return true
	}
	add := func(n *string) {
		if n != nil {
			names[*n] = struct{}{}
		}
	}
	for n := range ast.Walk(e) {
		switch v := n.(type) {
		case *ast.Variable:
			names[v.Name] = struct{}{}
		case *ast.NodePattern:
			add(v.Variable)
		case *ast.RelationshipPattern:
			add(v.Variable)
		case *ast.PathPattern:
			add(v.Variable)
		case *ast.With:
			if v.Projection == nil || v.Projection.All {
				return false
			}
		case *ast.Return:
			if v.Projection == nil || v.Projection.All {
				return false
			}
		case *ast.CallSubquery, ast.UpdatingClause:
			return false
		}
	}
	return true
}

// planIndex answers, for the arms of every Apply of one plan, whether an arm binds a
// variable and whether it writes. One walk of the plan makes it, where a walk per
// question would read a chain of clauses once per clause. It is written only while it
// is made.
type planIndex struct {
	// arms holds the positions of an Apply in the walk: the outer arm is
	// [lo, mid) and the inner arm [mid, hi). lead is the leaf the outer arm starts
	// from: the first child of the first child, down to the end.
	arms map[*ir.Apply]planSpan
	// binds holds the ascending positions of the nodes that bind a name.
	binds map[string][]int32
	// writes holds the ascending positions of the nodes that write.
	writes []int32
}

type planSpan struct {
	lo, mid, hi int32
	lead        ir.LogicalPlan
}

func newPlanIndex(root ir.LogicalPlan) *planIndex {
	x := &planIndex{arms: make(map[*ir.Apply]planSpan), binds: make(map[string][]int32)}
	x.walk(root, 0)
	return x
}

// walk numbers the nodes of p from pos in preorder and returns the next number and
// the leaf p starts from.
func (x *planIndex) walk(p ir.LogicalPlan, pos int32) (next int32, lead ir.LogicalPlan) {
	if p == nil {
		return pos, nil
	}
	if a, ok := p.(*ir.Apply); ok {
		span := planSpan{lo: pos}
		span.mid, span.lead = x.walk(a.Outer, pos)
		span.hi, _ = x.walk(a.Inner, span.mid)
		x.arms[a] = span
		return span.hi, span.lead
	}
	bind := func(names ...string) {
		for _, n := range names {
			if n != "" {
				x.binds[n] = append(x.binds[n], pos)
			}
		}
	}
	switch n := p.(type) {
	case *ir.CreateNode, *ir.CreateRelationship, *ir.SetProperty, *ir.SetAllProperties, *ir.SetLabels,
		*ir.RemoveProperty, *ir.RemoveLabels, *ir.DeleteNode, *ir.DeleteRelationship, *ir.DetachDelete,
		*ir.Merge, *ir.MergeRelationship, *ir.MergePattern, *ir.MergeActions, *ir.Foreach:
		x.writes = append(x.writes, pos)
	// The Vars of these two repeat those of the outer plan, which the walk visits.
	case *ir.RollUpApply:
		bind(n.CollectVar)
	case *ir.CallSubquery:
		bind(n.Columns...)
	default:
		if !passesVarsOn(p) {
			bind(p.Vars()...)
		}
	}
	next, lead = pos+1, p
	for i, c := range p.Children() {
		end, first := x.walk(c, next)
		if next = end; i == 0 {
			lead = first
		}
	}
	return next, lead
}
