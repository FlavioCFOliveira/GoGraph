package cypher

// seek_start_plan.go — a single hop that starts at the end that an index seek finds (rmp #4145).
//
//	MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) DELETE r
//
// The translator starts a pattern at its first node, so this walks every relationship of h and
// keeps those whose end has the uid. With an index on :Person(uid) the plan of the same pattern written from
// p seeks p and walks the relationships of p alone. Which reads less depends on the values and the counts of
// the store, so it is decided for each execution ([seekStart.choose]), as Neo4j decides it by comparing
// the plans from both ends.
//
// This is the anchor swap (anchor_swap_plan.go) for a pattern whose ends have property conditions. It shares
// its switch, EngineOptions.DisableAnchorSwap, and its vetoes: an undirected hop, a named path, more than one
// type, a planner hint.
//
// # Why the rows are the same
//
// The mirror walks the same relationship from its other end ([mirrorAnchorSite]) and applies every condition
// that the written plan applies, of the nodes, of the relationship and between them. Each condition
// is of a form that cannot fail ([startCondition]), so it does not matter on which rows it is evaluated.
//
// # Why nothing sees the order
//
// The rows come in another order. In a statement that reads, [SuppressReorder] says whether something above
// observes that. In one that writes, [writesIgnoreOrder] does: it admits only clauses whose
// effect is that of the set of rows. Every other statement keeps the written plan.
//
// In the written plan a condition on the first node may be read while a later row is
// written, because no row of another node can change it (cypher/ir/eagerness.go). In the mirror that node
// is not the first, so an [ir.Eager] stands above the mirror when none separates the pattern from the first
// write.

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// seekStartBuildCount counts the patterns built from a seek at their far end. Tests read it.
var seekStartBuildCount atomic.Uint64

// maxStartKeys bounds the pairs of a label and a key that one end offers to an index.
const maxStartKeys = 8

// startKey is an equality of a property of an end with a constant, under one label of that end.
type startKey struct {
	label, prop string
	eq          ast.Expression
	constant    ast.Expression // the side of eq that is no property
	mirror      ir.LogicalPlan // the pattern from a seek of this key; nil at the written start
}

// seekStart is a pattern that may start at its far end. It is constant for the plan, but for covers, and
// safe for concurrent use.
type seekStart struct {
	top       *ir.Selection // the highest condition of the pattern, in whose place the mirror stands
	exp       *ir.Expand
	fromLabel string // "" for none
	fromKeys  []startKey
	toKeys    []startKey
	fromProps []string // the properties that the conditions of the written start read
	// filtered says that the written start has a condition besides its scan, more that it has others
	// than one key, and byID that one is an equality of its id.
	filtered, more, byID bool
	// relSought says that a relationship index may serve the written plan (rel_index_plan.go).
	relSought bool
	covers    atomic.Pointer[startCovers]
}

// startCovers says which keys the indexes serve, for the catalogue of mgr at epoch.
type startCovers struct {
	mgr      *index.Manager
	epoch    uint64
	from, to []keyCover
	other    bool // an index covers some property that a condition of the written start reads
}

// keyCover says of which kinds a value of a key is sought.
type keyCover struct {
	text, number bool
	unique       bool // one node at most has a value
}

// collectSeekStarts returns the patterns of root that may start at their far end, each with its mirrors.
// taken are the anchor sites of the plan, whose minted names are not free. It is a pure function of the
// plan.
func collectSeekStarts(root ir.LogicalPlan, taken []anchorSite) []*seekStart {
	if root == nil {
		return nil
	}
	writes := ir.ContainsWrite(root)
	var (
		out   []*seekStart
		names map[string]struct{}
	)
	mint := func() string {
		if names == nil {
			names = planNamespace(root)
			for i := range taken {
				names[taken[i].mirrorFrom] = struct{}{}
			}
		}
		return mintAnchorMirrorName(names)
	}
	var walk func(ir.LogicalPlan, *ancestry)
	walk = func(p ir.LogicalPlan, above *ancestry) {
		if p == nil {
			return
		}
		if sel, ok := p.(*ir.Selection); ok && (above == nil || !isSelection(above.plan) && !above.named) {
			if h, ok := matchHop(sel); ok {
				safe, eager := !above.suppressesReorder(), true
				if writes {
					safe, eager = writesIgnoreOrder(above)
				}
				if safe {
					out = append(out, h.start(sel, mint, !eager))
				}
			}
		}
		below := above.under(p)
		for _, c := range p.Children() {
			walk(c, below)
		}
	}
	walk(root, nil)
	return out
}

func isSelection(p ir.LogicalPlan) bool {
	_, ok := p.(*ir.Selection)
	return ok
}

// writesIgnoreOrder reports whether the writing statement above a pattern has one effect and one answer
// whatever the order of its rows, and whether an Eager stands between the pattern and the first write.
//
// Admitted are the clauses that do the same for each row that names the same entity:
//
//   - DELETE and DETACH DELETE of variables. To delete twice is to delete once, and a node that still has
//     relationships is judged after the last row ([exec.DeleteNode]);
//   - SET and REMOVE of a property or a label to a value that reads no variable, each property and label
//     in one place only. Two places could meet on one entity under two names, and the last row would win.
//
// The two are not mixed, and nothing above them may look at a row: the statement ends there or counts its rows
// with count(*). CREATE gives ids in the order of the rows, MERGE and FOREACH see what the rows before
// them wrote, and a LIMIT, a collect() or a RETURN shows the order or a state in between.
func writesIgnoreOrder(above *ancestry) (safe, eager bool) {
	var deletes bool
	var items []string
	once := func(item string) bool {
		if deletes || slices.Contains(items, item) {
			return false
		}
		items = append(items, item)
		return true
	}
	labels := func(ls []string) bool {
		return !slices.ContainsFunc(ls, func(l string) bool { return !once(":" + l) })
	}
	variable := func(target ast.Expression) bool {
		_, isVar := target.(*ast.Variable)
		deletes = true
		return (target == nil || isVar) && len(items) == 0
	}
	for a := above; a != nil; a = a.parent {
		wrote := deletes || len(items) > 0
		ok := false
		switch n := a.plan.(type) {
		case *ir.Eager:
			ok, eager = true, eager || !wrote
		case *ir.Selection, *ir.Distinct, *ir.EntityCheck:
			ok = !wrote
		case *ir.Projection:
			ok = !wrote && !projectionSuppressesReorder(n)
		case *ir.DeleteNode:
			ok = variable(n.TargetExpr)
		case *ir.DetachDelete:
			ok = variable(n.TargetExpr)
		case *ir.SetProperty:
			ok = n.PropertyKey != "" && isConstantValue(n.ValueExpr) && once("."+n.PropertyKey)
		case *ir.RemoveProperty:
			ok = n.PropertyKey != "" && once("."+n.PropertyKey)
		case *ir.SetLabels:
			ok = labels(n.Labels)
		case *ir.RemoveLabels:
			ok = labels(n.Labels)
		case *ir.EagerAggregation:
			if wrote && countsRowsOnly(n) {
				return true, eager // one row: nothing above sees an order
			}
		}
		if !ok {
			return false, false
		}
	}
	return deletes || len(items) > 0, eager
}

// isConstantValue reports whether e is a literal or a parameter.
func isConstantValue(e ast.Expression) bool {
	if e == nil {
		return false
	}
	_, err := astLiteralToValue(e, nil)
	return err == nil
}

// countsRowsOnly reports whether n is an aggregation of all rows by count(*) alone.
func countsRowsOnly(n *ir.EagerAggregation) bool {
	return len(n.GroupBy) == 0 && !slices.ContainsFunc(n.Aggregates, func(a ir.AggregateExpr) bool {
		return normaliseAggName(a.Function) != "count" || a.Argument != "" || a.ArgumentExpr != nil
	})
}

// hop is a directed hop of one type over a scan, with the conditions above and below it taken apart, each
// list in the order of evaluation.
type hop struct {
	exp                *ir.Expand
	fromLabel, fromVar string
	from, to, rest     []ast.Expression // conditions on the written start, on the far end, and the others
	toLabels           []string
}

// matchHop takes apart
//
//	Selection+              the conditions of the far end, of the relationship and the WHERE
//	  Expand{fromVar, [relType], toVar}
//	    Selection*          the conditions of the written start
//	      NodeByLabelScan{fromVar} or AllNodesScan{fromVar}
//
// It declines a far end without a label or without an equality that an index could serve, and a condition
// that could fail or that reads another variable.
func matchHop(top *ir.Selection) (*hop, bool) {
	above, below := conditionsOf(top)
	exp, ok := below.(*ir.Expand)
	if !ok || above == nil || exp.IntoVar != "" || exp.PathVar != "" || len(exp.RelTypes) != 1 || len(exp.SiblingRelVars) != 0 ||
		exp.Direction == ir.DirectionBoth || exp.ToVar == "" || exp.ToVar == exp.FromVar {
		return nil, false
	}
	h := &hop{exp: exp, fromVar: exp.FromVar}
	first, leaf := conditionsOf(exp.Child)
	switch scan := leaf.(type) {
	case *ir.NodeByLabelScan:
		h.fromLabel, ok = scan.Label, scan.NodeVar == exp.FromVar && scan.Label != ""
	case *ir.AllNodesScan:
		ok = scan.NodeVar == exp.FromVar
	default:
		ok = false
	}
	if !ok || first == nil && isSelection(exp.Child) {
		return nil, false
	}
	for _, c := range first {
		if vars, ok := startCondition(c, exp); !ok || slices.ContainsFunc(vars, func(v string) bool { return v != exp.FromVar }) {
			return nil, false
		}
	}
	h.from = first
	for _, c := range above {
		vars, ok := startCondition(c, exp)
		if !ok {
			return nil, false
		}
		only := func(v string) bool {
			return v != "" && !slices.ContainsFunc(vars, func(x string) bool { return x != v })
		}
		switch {
		case only(exp.ToVar):
			if lp, isLabel := c.(*ast.LabelPredicate); isLabel {
				h.toLabels = append(h.toLabels, lp.Labels...)
			}
			h.to = append(h.to, c)
		case only(exp.FromVar):
			h.from = append(h.from, c)
		default:
			h.rest = append(h.rest, c)
		}
	}
	return h, len(h.toLabels) > 0 && len(startKeysOf(h.to, exp.ToVar, h.toLabels)) > 0
}

// conditionsOf returns the conjuncts of the Selections from p down, the lowest first, and the plan below them.
// The list is nil when there is none or when one has no parsed predicate.
func conditionsOf(p ir.LogicalPlan) (conjuncts []ast.Expression, below ir.LogicalPlan) {
	var sels []*ir.Selection
	for {
		s, ok := p.(*ir.Selection)
		if !ok {
			break
		}
		sels, p = append(sels, s), s.Child
	}
	for _, s := range slices.Backward(sels) {
		if s.PredicateExpr == nil || s.InSearch || s.BoundNode != "" {
			return nil, p
		}
		conjuncts = append(conjuncts, splitConjuncts(s.PredicateExpr)...)
	}
	return conjuncts, p
}

// startCondition returns the variables of the hop that c reads. ok is false when c may fail
// ([isTotalPredicate], [totalConjunct]) or reads another variable.
func startCondition(c ast.Expression, exp *ir.Expand) (vars []string, ok bool) {
	for _, v := range [...]string{exp.FromVar, exp.ToVar, exp.RelVar} {
		if (v != "" || v == exp.FromVar) && isTotalPredicate(c, v, nil) {
			return []string{v}, true
		}
	}
	left, right, ok := totalConjunct(c)
	for _, v := range [...]string{left, right} {
		if v == "" {
			continue
		}
		if v != exp.FromVar && v != exp.ToVar && v != exp.RelVar {
			return nil, false
		}
		vars = append(vars, v)
	}
	return vars, ok && len(vars) > 0
}

// startKeysOf returns the equalities of v with a constant among conjuncts, under each of labels.
func startKeysOf(conjuncts []ast.Expression, v string, labels []string) []startKey {
	var keys []startKey
	for _, c := range conjuncts {
		prop, _, ok := extractEqFromAST(c, v, nil)
		if !ok || prop == "" {
			continue
		}
		for _, l := range labels {
			if len(keys) < maxStartKeys && !slices.ContainsFunc(keys, func(k startKey) bool { return k.label == l && k.prop == prop }) {
				keys = append(keys, startKey{label: l, prop: prop, eq: c, constant: constantOf(c)})
			}
		}
	}
	return keys
}

// constantOf returns the constant of an equality that [extractEqFromAST] takes.
func constantOf(eq ast.Expression) ast.Expression {
	if b, ok := eq.(*ast.BinaryOp); ok {
		for _, side := range [...]ast.Expression{b.Left, b.Right} {
			if isConstantValue(side) {
				return side
			}
		}
	}
	return nil
}

// start makes the seekStart of h, whose highest condition is top. mint gives a name to a first node that has none.
func (h *hop) start(top *ir.Selection, mint func() string, eager bool) *seekStart {
	s := &seekStart{top: top, exp: h.exp, fromLabel: h.fromLabel, filtered: len(h.from) > 0, more: len(h.from) > 1, relSought: len(h.rest) > 0 || h.fromLabel == ""}
	if h.fromLabel != "" {
		s.fromKeys = startKeysOf(h.from, h.fromVar, []string{h.fromLabel})
	}
	for _, c := range h.from {
		for n := range ast.Walk(c) {
			if p, ok := n.(*ast.Property); ok && !slices.Contains(s.fromProps, p.Key) {
				s.fromProps = append(s.fromProps, p.Key)
			}
			if f, ok := n.(*ast.FunctionInvocation); ok && f.Builtin() == "id" {
				s.byID = true
			}
		}
	}
	from := h.fromVar
	if from == "" {
		from = mint()
		for i, c := range h.from {
			h.from[i] = withVariable(c, from)
		}
	}
	s.toKeys = startKeysOf(h.to, h.exp.ToVar, h.toLabels)
	for i := range s.toKeys {
		s.toKeys[i].mirror = h.mirror(&s.toKeys[i], from, eager)
	}
	return s
}

// mirror returns the plan that the translator makes of the hop written from its far end, with the equality of
// k directly above the scan, where the seeks look for it.
func (h *hop) mirror(k *startKey, from string, eager bool) ir.LogicalPlan {
	where := func(p ir.LogicalPlan, conjuncts []ast.Expression) ir.LogicalPlan {
		for _, c := range conjuncts {
			p = ir.NewSelectionExpr(c.String(), c, p)
		}
		return p
	}
	// The scan, or the seek in its place, tests one label, which is enough when there is no other.
	tested := func(c ast.Expression) bool {
		_, isLabel := c.(*ast.LabelPredicate)
		return c == k.eq || isLabel && len(h.toLabels) == 1
	}
	var p ir.LogicalPlan = ir.NewSelectionExpr(k.eq.String(), k.eq, ir.NewNodeByLabelScan(h.exp.ToVar, k.label))
	p = where(p, slices.DeleteFunc(slices.Clone(h.to), tested))
	p = ir.NewExpand(h.exp.ToVar, h.exp.RelVar, h.exp.RelTypes, reverseSingleEdgeDir(h.exp.Direction), from, p)
	if h.fromLabel != "" {
		p = anchorLabelSelection(from, h.fromLabel, p)
	}
	p = where(where(p, h.from), h.rest)
	if eager {
		p = ir.NewEager(p)
	}
	return p
}

// withVariable returns c, a condition of an inline property map on a node without a name, with name
// for the node. Such a node has no other conditions: a WHERE cannot name it.
func withVariable(c ast.Expression, name string) ast.Expression {
	switch x := c.(type) {
	case *ast.LabelPredicate:
		y := *x
		y.Receiver = withVariable(x.Receiver, name)
		return &y
	case *ast.BinaryOp:
		y := *x
		y.Left, y.Right = withVariable(x.Left, name), withVariable(x.Right, name)
		return &y
	case *ast.Property:
		y := *x
		y.Receiver = withVariable(x.Receiver, name)
		return &y
	case *ast.Variable:
		if x.Name == "" {
			return &ast.Variable{Name: name}
		}
	}
	return c
}

// startGate is what one execution knows when it chooses the starts of its patterns.
type startGate struct {
	src    labelResolverIface
	idxMgr *index.Manager
	params map[string]expr.Value
	rels   bool // the statement may use a relationship index
	unique *exec.ConstraintRegistry
	// counted are the equalities whose index entries are counted and few enough for a seek. The build
	// that follows at the same snapshot need not count them again.
	counted []ast.Expression
}

// startChoice is what one execution chose: the mirrors of the patterns that start at their far end, by the highest
// condition of each, and [startGate.counted].
type startChoice struct {
	mirrors map[*ir.Selection]ir.LogicalPlan
	counted []ast.Expression
}

// admits reports whether the entries of the equality e are known to be few enough for a seek.
func (c *startChoice) admits(e ast.Expression) bool { return slices.Contains(c.counted, e) }

// seekStarts chooses the starts of the patterns of entry for an execution with params that reads through view. A read that fails is recorded on
// view and ends the statement ([planReadFailed]).
func (e *Engine) seekStarts(ctx context.Context, entry *planCacheEntry, view *lpg.ReadView[string, float64], params map[string]expr.Value) (c startChoice) {
	if len(entry.seekStarts) == 0 || !e.anchorSwapEnabled || !e.indexSeekEnabled || !e.rangeSeekEnabled || e.idxMgr == nil {
		return c
	}
	g := startGate{src: &lpgLabelResolver{g: view, eng: e, ctx: ctx}, idxMgr: e.idxMgr, params: params, unique: e.constraintReg, rels: e.relIndexSeekEnabled && !entry.containsWrite}
	for _, s := range entry.seekStarts {
		if m := s.choose(&g); m != nil {
			if c.mirrors == nil {
				c.mirrors = make(map[*ir.Selection]ir.LogicalPlan, len(entry.seekStarts))
			}
			c.mirrors[s.top] = m
		}
	}
	c.counted = g.counted
	return c
}

// seekStarts returns the choice made before the build of the statement of l, when there was one, and otherwise
// makes it ([Engine.seekStarts]). l is nil for a plan that is only rendered.
func (l *stmtLife) seekStarts(ctx context.Context, e *Engine, entry *planCacheEntry, view *lpg.ReadView[string, float64], params map[string]expr.Value) startChoice {
	switch {
	case l != nil && l.startsKnown:
		return l.starts
	case entry == nil:
		return startChoice{}
	}
	return e.seekStarts(ctx, entry, view, params)
}

// covered returns which keys of s the indexes of g serve, from the last answer while the catalogue is
// the same.
func (s *seekStart) covered(g *startGate) *startCovers {
	mgr := g.idxMgr
	epoch := mgr.CatalogEpoch() // before the walk, as in [buildOpts.coveringHashIndexes]
	if c := s.covers.Load(); c != nil && c.mgr == mgr && c.epoch == epoch {
		return c
	}
	of := func(keys []startKey) []keyCover {
		out := make([]keyCover, len(keys))
		for i := range keys {
			k := &keys[i]
			for _, sub := range walkCoveringHashIndexes(mgr, k.label, k.prop) {
				_, text := sub.(hashStringLookup)
				out[i].text = out[i].text || text
			}
			if _, ok := findBoundStringBTree(mgr, k.label, k.prop); ok {
				out[i].text = true
			}
			_, out[i].number = findBoundNumericRange(mgr, k.label, k.prop)
			out[i].unique = g.unique != nil && g.unique.HasUnique(k.label, k.prop) // its index moves the epoch
		}
		return out
	}
	c := &startCovers{mgr: mgr, epoch: epoch, from: of(s.fromKeys), to: of(s.toKeys)}
	c.other = s.fromLabel != "" && slices.ContainsFunc(s.fromProps, func(p string) bool { return hasSeekSetIndex(mgr, s.fromLabel, p) })
	s.covers.Store(c)
	return c
}

// fewest returns the key of keys with the fewest index entries for the values of the execution, and their
// number. ok is false when no index serves one within the bound of every seek ([pagedLabelBudget]).
func (g *startGate) fewest(keys []startKey, covers []keyCover) (best int, entries uint64, ok bool) {
	ps := pagedSeamOf(g.src)
	for i := range keys {
		k := &keys[i]
		if !covers[i].text && !covers[i].number {
			continue
		}
		v, err := astLiteralToValue(k.constant, g.params)
		if err != nil {
			continue
		}
		switch x := v.(type) {
		case expr.StringValue:
			if !covers[i].text {
				continue
			}
		case expr.IntegerValue:
			if !covers[i].number {
				continue
			}
		case expr.FloatValue:
			if !covers[i].number || isNaNValue(x) {
				continue
			}
		default:
			continue
		}
		budget, large := pagedLabelBudget(resolverContext(g.src), ps, k.label)
		if !large {
			continue
		}
		key, storable := exprValueToLPGProp(v)
		if !storable {
			continue
		}
		vals := [1]lpg.PropertyValue{key}
		if ok {
			budget = min(budget, entries)
		}
		if n, within := pagedPostingCount(resolverContext(g.src), ps, k.label, k.prop, vals[:], budget); within && (!ok || n < entries) {
			best, entries, ok = i, n, true
		}
	}
	if ok {
		g.counted = append(g.counted, keys[best].eq)
	}
	return best, entries, ok
}

// choose returns the mirror that the execution starts from, or nil for the written plan.
//
// Both plans cost the nodes that they read to find their start and the relationships that they walk from
// there, in the units of [anchorSwapNodeCost]. An index entry costs as much as a relationship. The nodes that a seek
// finds are its entries, which are counted, or one for a UNIQUE property. A node of either end is taken to have the
// average number of relationships of its label. What is not known of the written start speaks for it: with a
// condition that no index counts it is one node, and it is found at once when an index may serve the condition.
// The mirror has to cost at most half ([anchorSwapPays]) at the ends of the error intervals that speak
// against it ([relTypeCount.decide]).
//
// The entries of the far end are counted last, and only when a seek that finds one node would pay: most patterns
// with a key at both ends are settled before.
//
// The average hides the degree of a single node: a key that names a node with far more relationships
// than others of its label can make the mirror the dearer plan.
func (s *seekStart) choose(g *startGate) ir.LogicalPlan {
	ps := pagedSeamOf(g.src)
	if ps == nil {
		return nil
	}
	cover := s.covered(g)
	// The nodes with the label of each key that an index serves, 0 for a key that is not sought.
	var toNodes [maxStartKeys]int64
	sought := false
	for i := range s.toKeys {
		if !cover.to[i].text && !cover.to[i].number {
			continue
		}
		if n, ok := pagedNodeCount(resolverContext(g.src), ps, s.toKeys[i].label); ok && n >= rangeSeekMinLabelPopulation {
			toNodes[i], sought = n, true
		}
	}
	if !sought {
		return nil
	}
	nFrom, ok := pagedNodeCount(resolverContext(g.src), ps, s.fromLabel)
	if !ok || nFrom == 0 {
		return nil
	}
	w := writtenStart{nodes: float64(nFrom), starts: float64(nFrom), found: anchorSwapNodeCost * float64(nFrom)}
	if s.filtered {
		w.starts = 1
		if s.byID || cover.other {
			w.found = anchorSwapEdgeCost
		}
		if !slices.ContainsFunc(cover.from, func(c keyCover) bool { return c.unique }) {
			if _, n, ok := g.fewest(s.fromKeys, cover.from); ok && (n == 0 || !s.more) {
				w.starts, w.found = float64(n), anchorSwapEdgeCost*float64(n)
			}
		}
	}
	rels := countRelType(g.src, s.exp.RelTypes[0])
	one := false
	for i := range s.toKeys {
		one = one || toNodes[i] > 0 && s.pays(&rels, &w, &s.toKeys[i], toNodes[i], 1)
	}
	if !one {
		return nil
	}
	best, entries, ok := g.fewest(s.toKeys, cover.to)
	if !ok || (entries > 1 || len(s.toKeys) > 1) && !s.pays(&rels, &w, &s.toKeys[best], toNodes[best], max(entries, 1)) ||
		s.relSought && g.rels && g.relIndexServes(s.top) {
		return nil
	}
	return s.toKeys[best].mirror
}

// relIndexServes reports whether the written plan under sel would be read through a relationship index.
func (g *startGate) relIndexServes(sel *ir.Selection) bool {
	view := viewOfLabelSrc(g.src)
	return relIndexPathApplies(sel, g.idxMgr, g.params, &buildOpts{relIndexSeekEnabled: true, idxSnap: indexSeekSnapshotOf(view), queryCtx: resolverContext(g.src)})
}

// writtenStart is what the written plan is taken to do: it finds starts of the nodes with its label at the cost found.
type writtenStart struct{ nodes, starts, found float64 }

// pays reports whether the plan from a seek of k, whose label nodes have, that finds entries of them costs at most
// half of w.
func (s *seekStart) pays(rels *relTypeCount, w *writtenStart, k *startKey, nodes int64, entries uint64) bool {
	out, in := count.Out, count.In
	if s.exp.Direction == ir.DirectionIncoming {
		out, in = in, out
	}
	estFrom, estTo := estimate{rows: w.nodes, source: estExact}, estimate{rows: float64(nodes), source: estExact}
	return rels.decide(relEnd{s.fromLabel, out, &estFrom}, relEnd{k.label, in, &estTo}, func(atFrom, atTo float64) bool {
		perHop := float64(anchorSwapEdgeCost)
		if in == count.In {
			perHop += anchorSwapProbeBase + anchorSwapProbeCost*probeDepthEstimate(atFrom)
		}
		return anchorSwapPays(w.found+anchorSwapEdgeCost*w.starts*atFrom/estFrom.rows,
			float64(entries)*(anchorSwapEdgeCost+perHop*atTo/estTo.rows))
	})
}

// seekStartOf returns the plan that stands in the place of sel, or nil.
func (b *buildOpts) seekStartOf(sel *ir.Selection) ir.LogicalPlan {
	if b == nil {
		return nil
	}
	return b.seekStart.mirrors[sel]
}

// asWritten reports whether the build makes no pattern in another order than the cached plan has.
func (b *buildOpts) asWritten() bool {
	return len(b.reorderSwap) == 0 && len(b.anchorSwap) == 0 && len(b.seekStart.mirrors) == 0
}
