package cypher

// read_tree.go — the operators of a cached read statement are built once and used again (rmp
// #4194, docs/design-plan-reuse.md).
//
// A plan-cache entry keeps built operator trees in a pool, and an execution takes one for
// itself. Four rules make that safe:
//
//   - One environment. The operators and closures of a kept tree point into the tree's own
//     [readBuildScaffold] and [treeSource], never at a value of one execution. bind fills them
//     before the use, idle empties them after it.
//   - Closed admission. [newTreePlan] admits plans by a list of nodes and expressions, and
//     [readTree.inspect] a built tree by a list of operators. What is on neither is built as
//     always and not kept.
//   - Only a clean end gives a tree back: every row was read, without an error, a panic, a
//     cancellation or a revoked snapshot. Any other tree is left to the collector.
//   - What leaves the statement is not part of the tree. Rows, the [Result], its lifecycle and
//     the entity cells that a caller may hold belong to the execution.
//
// A value that the builder computes from the parameters is the one thing the environment does
// not cover. There are three, and bind sets each again: the value of the seek, its bounds, and
// the constants of the typed row filters ([typedPred.refresh]).

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
)

// The bounds of a plan whose trees are kept. They bound the memory of an idle tree.
const (
	treeMaxItems = 16
	treeMaxSteps = 8 // expansions and filters above the leaf
)

// treeKind tells the trees of one plan apart whose leaf the kind of the seek value decides.
type treeKind uint8

const (
	treeOfString treeKind = iota // and of a plan without a seek
	treeOfInteger
	treeOfFloat
	treeKinds
)

// treePlan says how the trees of a plan are kept. It is constant for the plan, apart from the
// pools. It is safe for concurrent use.
//
// An idle tree is bounded by the plan and holds no value of an execution. There are at most as
// many as executions of the statement ran at one time, and the collector takes those that are
// not used.
type treePlan struct {
	seek                 *ir.Selection           // the equality at the leaf; nil when the leaf is a single row
	nodeVar, label, prop string                  // of the seek
	params               []string                // the parameters that the plan reads
	pools                [2][treeKinds]sync.Pool // of *readTree; the second row for streamed builds
}

// newTreePlan returns how the trees of entry are kept, or nil when they are not. The plan is
//
//	RETURN over 0 to 8 expansions and filters over a single row or a seek
//
// where the seek is one equality of a property with a constant, each filter a condition in the
// grammar of [treeCondition], and each item what [treeItem] admits.
func newTreePlan(entry *planCacheEntry) *treePlan {
	if entry.containsWrite || entry.inTx != nil || entry.planMode != parser.PlanModeNone ||
		len(entry.hints)+len(entry.hintJoins) != 0 || entry.hintErr != nil || entry.semaErr != nil ||
		len(entry.reorderCandidates) != 0 || len(entry.anchorSwapCandidates) != 0 {
		return nil
	}
	pr, ok := entry.plan.(*ir.ProduceResults)
	if !ok {
		return nil
	}
	proj, ok := pr.Child.(*ir.Projection)
	if !ok || len(proj.Items) == 0 || len(proj.Items) > treeMaxItems {
		return nil
	}
	tp := &treePlan{}
	nodes := map[string]struct{}{}
	var hops []*ir.Expand
	var filters []ast.Expression
	at := proj.Child
descent:
	for steps := 0; ; steps++ {
		switch p := at.(type) {
		case nil:
			if steps != 0 {
				return nil
			}
			break descent
		case *ir.Expand:
			if p.PathVar != "" || p.IntoVar != "" {
				return nil
			}
			hops = append(hops, p)
			if p.ToVar != "" {
				nodes[p.ToVar] = struct{}{}
			}
			at = p.Child
		case *ir.Selection:
			if p.BoundNode != "" || p.InSearch || p.PredicateExpr == nil {
				return nil
			}
			if scan, isScan := p.Child.(*ir.NodeByLabelScan); isScan {
				if !tp.seeks(p, scan) {
					return nil
				}
				nodes[scan.NodeVar] = struct{}{}
				break descent
			}
			filters = append(filters, p.PredicateExpr)
			at = p.Child
		default:
			return nil
		}
		if steps == treeMaxSteps {
			return nil
		}
	}
	for _, h := range hops {
		if _, bound := nodes[h.FromVar]; !bound {
			return nil
		}
	}
	for _, f := range filters {
		if !treeCondition(f, nodes) {
			return nil
		}
	}
	for i := range proj.Items {
		if !treeItem(proj.Items[i].Expr, nodes) {
			return nil
		}
		tp.reads(proj.Items[i].Expr)
	}
	for _, f := range filters {
		tp.reads(f)
	}
	if tp.seek != nil {
		tp.reads(tp.seek.PredicateExpr)
	}
	return tp
}

// reads adds the parameters of e to those of tp.
func (tp *treePlan) reads(e ast.Expression) {
	for n := range ast.Walk(e) {
		if p, ok := n.(*ast.Parameter); ok && !slices.Contains(tp.params, p.Name) {
			tp.params = append(tp.params, p.Name)
		}
	}
}

// seeks records the equality of sel over scan as the leaf of tp, and reports whether it is one.
func (tp *treePlan) seeks(sel *ir.Selection, scan *ir.NodeByLabelScan) bool {
	eq, ok := sel.PredicateExpr.(*ast.BinaryOp)
	if !ok || eq.Operator != "=" || scan.Label == "" || scan.NodeVar == "" {
		return false
	}
	side := eq.Left
	if treeConstant(side) {
		side = eq.Right
	} else if !treeConstant(eq.Right) {
		return false
	}
	p, ok := side.(*ast.Property)
	if !ok || p.Key == "" {
		return false
	}
	v, ok := p.Receiver.(*ast.Variable)
	if !ok || v.Name != scan.NodeVar {
		return false
	}
	tp.seek, tp.nodeVar, tp.label, tp.prop = sel, scan.NodeVar, scan.Label, p.Key
	return true
}

func treeConstant(e ast.Expression) bool {
	switch e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		return true
	}
	return false
}

func treeProperty(e ast.Expression, nodes map[string]struct{}) bool {
	p, ok := e.(*ast.Property)
	if !ok || p.Key == "" {
		return false
	}
	v, ok := p.Receiver.(*ast.Variable)
	if !ok {
		return false
	}
	_, isNode := nodes[v.Name]
	return isNode
}

// treeItem reports whether e is a constant, a node of the row, or a property of one.
func treeItem(e ast.Expression, nodes map[string]struct{}) bool {
	if v, ok := e.(*ast.Variable); ok {
		_, isNode := nodes[v.Name]
		return isNode
	}
	return treeConstant(e) || treeProperty(e, nodes)
}

// treeCondition reports whether e is a test of labels, a comparison of a property with a
// constant or with a property, or an AND or OR of those. It is a part of the grammar of
// [parseTypedPredicate]: the parts left out keep a memo or a list of values.
func treeCondition(e ast.Expression, nodes map[string]struct{}) bool {
	switch x := e.(type) {
	case *ast.LabelPredicate:
		v, ok := x.Receiver.(*ast.Variable)
		if !ok {
			return false
		}
		_, isNode := nodes[v.Name]
		return isNode
	case *ast.BinaryOp:
		switch x.Operator {
		case "AND", "OR":
			return treeCondition(x.Left, nodes) && treeCondition(x.Right, nodes)
		case "=", "<>", "<", "<=", ">", ">=":
			left, right := treeProperty(x.Left, nodes), treeProperty(x.Right, nodes)
			return left && (right || treeConstant(x.Right)) || right && treeConstant(x.Left)
		}
	}
	return false
}

// treeSeek is what one execution looks for at the leaf.
type treeSeek struct {
	value expr.Value
	pred  numericRangePred // of a number
	kind  treeKind
}

// seekFor returns the seek of an execution with params; ok is false for a value that no kept
// tree serves.
func (tp *treePlan) seekFor(params map[string]expr.Value) (s treeSeek, ok bool) {
	if tp.seek == nil {
		return s, true
	}
	v, _, err := extractSeekFromSelection(tp.seek, params, tp.nodeVar)
	if err != nil {
		return s, false
	}
	switch v.(type) {
	case expr.StringValue:
		return treeSeek{value: v}, true
	case expr.IntegerValue:
		s.kind = treeOfInteger
	case expr.FloatValue:
		s.kind = treeOfFloat
	default:
		return s, false
	}
	s.pred, ok = extractNumericRangePred(tp.seek.PredicateExpr, tp.nodeVar, params)
	return s, ok
}

// served reports whether the builder is going to seek s in an index, so that a build into a tree
// is worth its price: a scan must not pay for the indirection of [treeSource].
func (tp *treePlan) served(e *Engine, entry *planCacheEntry, s *treeSeek) bool {
	if tp.seek == nil {
		return true
	}
	if !e.indexSeekEnabled || !e.rangeSeekEnabled {
		return false
	}
	hash := false
	for _, sub := range (&buildOpts{accessMemo: &entry.accessPaths}).coveringHashIndexes(e.idxMgr, tp.label, tp.prop) {
		switch sub.(type) {
		case hashStringLookup:
			hash = hash || s.kind == treeOfString
		case hashInt64Lookup:
			hash = hash || s.kind == treeOfInteger
		}
	}
	if s.kind == treeOfString {
		return hash
	}
	_, ranged := findBoundNumericRange(e.idxMgr, tp.label, tp.prop)
	return ranged && !hash // the builder tries the hash index first
}

// treeSource is the paged source that everything in a kept tree reads through: one address for
// the life of the tree, and behind it the view of the execution that uses the tree. It is empty
// while the tree is idle, and a read then panics.
type treeSource struct{ exec.PagedSource }

// Err implements [pagedViewErr] and [readfail.Source].
func (s *treeSource) Err() error {
	if v, ok := s.PagedSource.(pagedViewErr); ok {
		return v.Err()
	}
	return nil
}

var (
	_ pagedViewErr    = (*treeSource)(nil)
	_ readfail.Source = (*treeSource)(nil)
)

// readTree is a built operator tree with the environment it points into. It belongs to one
// execution at a time, and to the pool between two.
type readTree struct {
	sc     readBuildScaffold
	src    treeSource
	now    nowAwareRegistry
	params map[string]expr.Value // of names
	names  []string              // the parameters that the plan reads; the caller may give many more

	op   exec.Operator
	cols []string

	// The leaf, one of the two, and the lookup that it reads through once the tree is used
	// again. The builder makes the first ones itself.
	point *exec.NodeByIndexSeek
	span  *exec.NodeByIndexRangeScan
	index *exec.PagedPropIndex

	preds []*rowTypedPredicate // of the filters
	cells []*nodeSlot          // of the items that are whole nodes, in a streamed build

	view  lpg.ReadView[string, float64] // the view of the execution itself, for cells
	home  *sync.Pool
	epoch uint64 // of the index catalogue, read before the build
	keep  bool   // [readTree.inspect] admits it
}

// treesOff reports whether a test wants to see what a build does. Production never sets any of
// these.
func (e *Engine) treesOff() bool {
	return e.disableTreesForTest || e.treeForTest != nil || e.countMemoHitsForTest || e.disableKeptNodesForTest ||
		e.disableBoundExprForTest || e.disableRelTypeIndexForTest || e.disableLazyNodeListsForTest ||
		e.forceColumnarChainDeclineForTest || projFusionDisabled.Load() || rowFilterHook.Load() != nil
}

// readPhysical returns the operator tree of a read statement for the execution of life, whose
// snapshot is open: a kept one when there is one, else a new one. now is the instant of the
// statement and mem its memory account, nil for none.
func (e *Engine) readPhysical(ctx context.Context, entry *planCacheEntry, params map[string]expr.Value, now time.Time, notes *[]Notification, streamed bool, life *stmtLife, mem *memtrack.Stmt) (exec.Operator, []string, error) {
	if entry.trees != nil && !e.treesOff() {
		if e.checkTrees {
			if err := e.checkTree(ctx, entry, params, now, streamed, life.snap, mem); err != nil {
				return nil, nil, err
			}
		}
		t, err := e.treeFor(ctx, entry, params, now, streamed, life, mem)
		if err != nil {
			return nil, nil, err
		}
		if t != nil {
			return t.op, t.cols, nil
		}
	}
	return e.buildReadPhysicalNotes(ctx, entry, entry.plan, params, newNowAwareRegistry(e.reg, now), nil, life.snap, nil, notes, nil, streamed, life)
}

// treeFor returns a tree bound to the execution of life and records it there, or nil when the
// statement is to be built as always.
func (e *Engine) treeFor(ctx context.Context, entry *planCacheEntry, params map[string]expr.Value, now time.Time, streamed bool, life *stmtLife, mem *memtrack.Stmt) (*readTree, error) {
	tp := entry.trees
	s, ok := tp.seekFor(params)
	if !ok {
		return nil, nil
	}
	view := *e.g.ReadAt(life.snap)
	ps := pagedOf(&view)
	if ps == nil || life.snap == nil {
		return nil, nil
	}
	mode := 0
	if streamed {
		mode = 1
	}
	home := &tp.pools[mode][s.kind]
	// Before the build reads the catalogue: a change in between makes the tree too old.
	epoch := e.idxMgr.CatalogEpoch()
	t, _ := home.Get().(*readTree)
	if t != nil && t.epoch != epoch {
		cmetrics.IncCounter("cypher.plan_tree.dropped", 1)
		t = nil
	}
	if t == nil && !tp.served(e, entry, &s) {
		return nil, nil
	}
	if s.kind != treeOfString {
		wins := pagedNumericSeekWins(ctx, &view, ps, tp.label, &s.pred)
		if v, isErr := ps.(pagedViewErr); isErr && v.Err() != nil {
			return nil, v.Err() // the gate was answered without what could not be read
		}
		if !wins {
			if t != nil {
				home.Put(t) // still idle
			}
			life.declined = tp.seek // the build that follows need not ask again
			return nil, nil
		}
	}
	if t != nil && !t.setConstants(params) {
		t.idle()
		home.Put(t)
		return nil, nil
	}
	if streamed {
		ctx, life.cancel = context.WithCancel(ctx)
	}
	built := t != nil
	if !built {
		t = &readTree{params: make(map[string]expr.Value, len(tp.params)), names: tp.params, home: home, epoch: epoch}
	}
	life.tree, life.pv = t, ps
	life.ctx = t.bind(ctx, e, &view, life.snap, params, now, mem)
	if built {
		t.setLeaf(&s)
		return t, nil
	}
	op, cols, err := e.buildReadPhysicalNotes(ctx, entry, entry.plan, t.params, &t.now, nil, life.snap, nil, nil, nil, streamed, life)
	if err != nil {
		return nil, err
	}
	cmetrics.IncCounter("cypher.plan_tree.builds", 1)
	t.op, t.cols = op, cols
	t.keep = t.inspect(tp, s.kind)
	if t.keep && tp.seek != nil {
		t.index = exec.NewPagedNodeIndex(&t.src, tp.label, tp.prop, nil)
		if t.point != nil {
			t.sc.bopts.handSought(t.index, tp.nodeVar, &t.sc.view)
		} else {
			t.sc.bopts.handNodes(t.index, tp.nodeVar, &t.sc.view)
		}
	}
	return t, nil
}

// bind makes t read for one execution, and returns the context of its operators. It returns the
// same context, by address, for every use of t: the operators and the label tests keep it.
func (t *readTree) bind(ctx context.Context, e *Engine, view *lpg.ReadView[string, float64], snap *lpg.Snapshot, params map[string]expr.Value, now time.Time, mem *memtrack.Stmt) context.Context {
	t.view = *view
	t.src.PagedSource = pagedOf(view)
	t.sc.view = *e.g.ReadAtBackendView(snap, &t.src)
	t.now.bind(e.reg, now)
	for _, name := range t.names {
		if v, given := params[name]; given {
			t.params[name] = v
		}
	}
	t.sc.bopts.memStmt = mem
	for _, c := range t.cells {
		c.renew(t)
	}
	return t.sc.readCtx.Bind(ctx, &t.src)
}

// setLeaf makes the leaf look for s. The operator is made whole again, so nothing of an earlier
// seek stays in it.
func (t *readTree) setLeaf(s *treeSeek) {
	switch {
	case t.point != nil:
		*t.point = *exec.NewNodeByIndexSeek(t.index, s.value)
	case t.span != nil:
		lo, hi := s.pred.seekBounds()
		*t.span = *exec.NewNodeByIndexRangeScan(t.index, lo, hi)
	}
}

// setConstants gives the filters their constants from params, and reports false when one has no
// value that a typed filter can use: the statement is then built.
func (t *readTree) setConstants(params map[string]expr.Value) bool {
	for _, rp := range t.preds {
		if !rp.tp.refresh(params, rp.reg) {
			return false
		}
	}
	return true
}

// refresh evaluates the constants of tp again, as [parseTypedPredicate] does. It reports false for
// a leaf that is not in the grammar of [treeCondition], and for a constant that the parse refuses.
func (tp *typedPred) refresh(params map[string]expr.Value, reg expr.FunctionRegistry) bool {
	switch tp.kind {
	case typedPredAnd, typedPredOr:
		for i := range tp.kids {
			if !tp.kids[i].refresh(params, reg) {
				return false
			}
		}
		return true
	case typedPredLabel, typedPredPropCmp:
		return true
	case typedPredCompare:
		v, ok := columnarConstValue(tp.src, params, reg)
		tp.cv = v
		return ok && tp.op != startsWithOp
	}
	return false
}

// forget takes the constants out of tp.
func (tp *typedPred) forget() {
	tp.cv = nil
	for i := range tp.kids {
		tp.kids[i].forget()
	}
}

// inspect reports whether the built tree is one that may be kept, and finds its leaf. Its
// operators are those whose state ends with an execution: Init, Close and bind set every field
// (TestReadTreeFields_4194 holds the list). A tree that it refuses is right all the same, as it
// is bound, and runs once.
func (t *readTree) inspect(tp *treePlan, kind treeKind) bool {
	switch t.op.(type) {
	case *exec.Project, *exec.ColumnarProject:
	default:
		return false
	}
	at, filters := t.op, 0
	for {
		switch op := at.(type) {
		case *exec.Project, *exec.ColumnarProject:
			if at != t.op {
				return false // it would keep its last row
			}
		case *exec.PagedExpand:
		case *exec.Filter:
			filters++
		case *exec.SingleRow:
			return tp.seek == nil && t.settled(filters)
		case *exec.NodeByIndexSeek:
			t.point = op
			return tp.seek != nil && kind == treeOfString && t.settled(filters)
		case *exec.NodeByIndexRangeScan:
			t.span = op
			return tp.seek != nil && kind != treeOfString && t.settled(filters)
		default:
			return false
		}
		parent, ok := at.(exec.PlanChildren)
		if !ok {
			return false
		}
		kids := parent.PlanChildren()
		if len(kids) != 1 {
			return false
		}
		at = kids[0]
	}
}

// settled reports whether each filter of the tree is a typed one whose constants can be set, and
// nothing else of the build waits for an execution.
func (t *readTree) settled(filters int) bool {
	return filters == len(t.preds) && t.sc.evals == nil && t.sc.bopts.scanMem == nil && t.setConstants(t.params)
}

// idle takes everything of the execution that ended out of t. The view keeps its source, which
// is empty: without one some readers would answer that a node is not there.
func (t *readTree) idle() {
	t.src = treeSource{}
	t.view = lpg.ReadView[string, float64]{}
	t.sc.view = *t.sc.view.Raw().ReadAtBackendView(nil, &t.src)
	t.sc.readCtx = readfail.Statement{}
	t.sc.bopts.memStmt = nil
	clear(t.params)
	t.setLeaf(&treeSeek{})
	for _, rp := range t.preds {
		rp.tp.forget()
	}
	for m := t.sc.bopts.labelMemos; m != nil; m = m.next {
		m.restart(mvcc.Snapshot{})
	}
	for _, c := range t.cells {
		c.retire()
	}
}

// nodeSlot is an item of a streamed result that is a whole node. The caller may hold the cell of
// its row ([Entity]), so each execution has a cell of its own, and the tree finds it here.
type nodeSlot struct {
	cell  *entityCell
	reads *nodeReads
	bound bool
}

// slot returns the slot of an item, with a cell for the execution that builds t.
func (t *readTree) slot(reads *nodeReads, bound bool) *nodeSlot {
	c := &nodeSlot{reads: reads, bound: bound}
	c.renew(t)
	t.cells = append(t.cells, c)
	return c
}

func (c *nodeSlot) renew(t *readTree) {
	own := &struct {
		cell entityCell
		view lpg.ReadView[string, float64]
	}{view: t.view}
	own.cell = entityCell{g: &own.view, reads: c.reads, bound: c.bound}
	c.cell = &own.cell
}

// retire leaves the cell to whoever holds it: it reads through the view of its own execution and
// no more through the nodes that the tree keeps.
func (c *nodeSlot) retire() {
	if c.cell != nil {
		c.cell.reads = nil
		c.cell = nil
	}
}

// endTree ends the use of the tree of l, if it has one. clean is that every row was read and
// nothing failed; only then may another execution use the tree. It comes before the account of
// the statement ends, and after the operators are closed.
func (l *stmtLife) endTree(clean bool) {
	t := l.tree
	if t == nil {
		return
	}
	// The context is the tree's. Nothing asks for it any more.
	l.tree, l.ctx = nil, nil
	if !clean || !t.keep || t.sc.evals != nil {
		cmetrics.IncCounter("cypher.plan_tree.dropped", 1)
		return
	}
	t.idle()
	t.home.Put(t)
}
