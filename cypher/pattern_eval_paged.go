package cypher

// pattern_eval_paged.go — the paged-engine reads of the pattern evaluator's
// fixed hops, start and end nodes, and of the adjacency-answered counts
// (sprint 382 task 3456, catalogue need N73).
//
// # Responsibility
//
// When the evaluator's read view implements [exec.PagedSource], the fixed hops
// of a pattern predicate or comprehension read relationships through kernel
// relationship-traversal cursors at the reader's current snapshot, both
// directions and type-filtered in the cursor; node labels and properties are
// read through node and property cursors. The matching algorithm, the
// relationship-isomorphism rule and the openCypher semantics are those of
// pattern_eval.go; this file supplies only the reads that differ.
//
// # Identity on the paged path
//
// A candidate's handle and slot are the relationship-record id and its
// srcID/dstID the stored endpoints (D6b), exactly as the variable-length hop
// builds them (pattern_eval_varlen_paged.go), so the [relInstance] the
// isomorphism rule tracks — (stored source, record id) — is the same for a
// relationship crossed by a fixed hop and by a variable-length hop of one
// pattern.
//
// # Read failures
//
// The end-node and start-node tests return a bool and are shared with the
// variable-length search, so a read failure there is recorded on the view
// ([exec.PagedSource.PagedReadFailed]), which fails the statement and forbids
// its transaction's commit, and the node is rejected. Traversal reads return
// their error.
//
// # NodeID-keyed memos
//
// The verdict memo (pattern_verdict_memo.go) lives for one statement at one
// snapshot, which keeps every id it holds from being purged and reused (D5b),
// so it needs no id epoch.

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedValueNodeID is [nodeIDFromValue] on the paged engine: a node value names
// its id; an integer or a lazy node names a node only when that node exists at
// the reader's snapshot. A read failure is recorded on the view.
func pagedValueNodeID(ps exec.PagedSource, v expr.Value) (graph.NodeID, bool) {
	var id int64
	switch t := v.(type) {
	case expr.NodeValue:
		return graph.NodeID(t.ID), true
	case expr.IntegerValue:
		id = int64(t)
	case *expr.LazyNodeValue:
		return graph.NodeID(t.ID()), pagedNodeExists(ps, graph.NodeID(t.ID()))
	default:
		return 0, false
	}
	if id < 0 {
		return 0, false
	}
	return graph.NodeID(id), pagedNodeExists(ps, graph.NodeID(id))
}

// valueNodeID resolves v to the node it names on either engine.
func (pe *patternEvaluator) valueNodeID(v expr.Value) (graph.NodeID, bool) {
	return pagedValueNodeID(pe.paged, v)
}

// pagedNodePatternOK is [patternEvaluator.checkNodePattern] on the paged engine:
// the node exists at the snapshot, carries every label of np and holds every
// property of props with an equal value (openCypher equality).
func (pe *patternEvaluator) pagedNodePatternOK(np *ast.NodePattern, props *nodePropValues, id graph.NodeID) bool {
	ok, err := pagedNodeMatches(pagedReadContext(pe.paged), pe.paged, uint64(id), np.Labels, props)
	if err != nil {
		pe.paged.PagedReadFailed(err)
		return false
	}
	return ok
}

// fewLabels is the length up to which a list of labels is tested one by one.
const fewLabels = 12

// cursorHasLabels reports whether the current node of nc carries every label of labels. Of a long
// list it looks each up in the ordered labels of the node: a read of the list of the node for each
// took time with the product of the two (rmp #4131).
func cursorHasLabels(nc *kernel.NodeCursor, labels []uint32) (bool, error) {
	if len(labels) <= fewLabels {
		for _, l := range labels {
			if has, err := nc.HasLabel(l); err != nil || !has {
				return false, err
			}
		}
		return true, nil
	}
	have, err := nc.Labels(make([]uint32, 0, nc.LabelCount()))
	if err != nil {
		return false, err
	}
	for _, l := range labels {
		if _, ok := slices.BinarySearch(have, l); !ok {
			return false, nil
		}
	}
	return true, nil
}

// namesPerCheck is the number of names of a list resolved between two looks at the context.
const namesPerCheck = 1 << 10

// pollNames returns the error of ctx before each run of [namesPerCheck] names but the first.
func pollNames(ctx context.Context, i int) error {
	if i == 0 || i%namesPerCheck != 0 {
		return nil
	}
	return ctx.Err()
}

// labelTokenRoom is the room of the stack buffers the callers of
// [pagedLabelTokens] pass: a node pattern rarely names more labels.
const labelTokenRoom = 4

// pagedLabelTokens appends to dst the token of every label of names. known is
// false when a label was never created, which no node carries.
func pagedLabelTokens(ctx context.Context, ps exec.PagedSource, names []string, dst []uint32) (toks []uint32, known bool, err error) {
	ts := ps.PagedTokens()
	for i, name := range names {
		if err := pollNames(ctx, i); err != nil {
			return dst, false, err
		}
		tok, ok, err := ts.Lookup(ctx, record.TokenLabel, name)
		if err != nil {
			return dst, false, fmt.Errorf("cypher: resolve label %q: %w", name, err)
		}
		if !ok {
			return dst, false, nil
		}
		dst = append(dst, tok)
	}
	return dst, true, nil
}

// pagedNodeMatches reports whether node id exists at ps's snapshot, carries
// every label of labels and holds every property of props with an equal
// value. A label or property key that was never created is carried by no
// node.
func pagedNodeMatches(ctx context.Context, ps exec.PagedSource, id uint64, labels []string, props *nodePropValues) (bool, error) {
	var buf [labelTokenRoom]uint32
	toks, known, err := pagedLabelTokens(ctx, ps, labels, buf[:0])
	if err != nil || !known {
		return false, err
	}
	return pagedNodeHolds(ctx, ps, id, toks, props)
}

// pagedNodeHolds is [pagedNodeMatches] for labels resolved to their tokens
// ([pagedLabelTokens]), so a caller testing many nodes resolves the names once.
func pagedNodeHolds(ctx context.Context, ps exec.PagedSource, id uint64, labels []uint32, props *nodePropValues) (bool, error) {
	k := ps.PagedKernel()
	nc := k.NodeCursor()
	defer nc.Close()
	if props == nil {
		return pagedNodeHasLabels(ctx, nc, ps.PagedSnapshot(), id, labels)
	}
	exists, err := nc.Single(ctx, ps.PagedSnapshot(), id)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	if !exists {
		return false, nil
	}
	if has, err := cursorHasLabels(nc, labels); err != nil || !has {
		if err != nil {
			err = fmt.Errorf("cypher: paged labels of node %d: %w", id, err)
		}
		return false, err
	}
	ts := ps.PagedTokens()
	pc := k.PropertyCursor()
	defer pc.Close()
	if err := nc.Properties(pc); err != nil {
		return false, fmt.Errorf("cypher: paged properties of node %d: %w", id, err)
	}
	for i, want := range props.vals {
		key := props.keys[i]
		tok, ok, lerr := ts.Lookup(ctx, record.TokenPropKey, key)
		if lerr != nil {
			return false, fmt.Errorf("cypher: resolve property key %q: %w", key, lerr)
		}
		if !ok {
			return false, nil
		}
		found, ferr := pc.Find(tok)
		if ferr != nil {
			return false, fmt.Errorf("cypher: paged property %q of node %d: %w", key, id, ferr)
		}
		if !found {
			return false, nil
		}
		pv, verr := pc.Value()
		if verr != nil {
			return false, fmt.Errorf("cypher: paged property %q of node %d: %w", key, id, verr)
		}
		if !expr.IsTruthy(lpgPropToExpr(pv).Equal(want)) {
			return false, nil
		}
	}
	return true, nil
}

// pagedForEachNodeID calls fn with every node visible at ps's snapshot, in
// ascending id order, until fn reports stop or returns an error. It streams one
// kernel node scan, so no id list is built. A scan failure is returned.
func pagedForEachNodeID(ctx context.Context, ps exec.PagedSource, fn func(graph.NodeID) (stop bool, err error)) error {
	nc := ps.PagedKernel().NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, ps.PagedSnapshot(), 0, 0)
	for nc.Next() {
		stop, err := fn(graph.NodeID(nc.ID()))
		if err != nil || stop {
			return err
		}
	}
	if err := nc.Err(); err != nil {
		return fmt.Errorf("cypher: paged node scan: %w", err)
	}
	return nil
}

// pagedForEachStart calls fn with every start node of a pattern whose head is
// startNode, against row: the bound node when the head's variable is bound
// (none when the binding names no node), otherwise every node at the snapshot.
func (pe *patternEvaluator) pagedForEachStart(ctx context.Context, startNode *ast.NodePattern, row expr.RowContext, fn func(graph.NodeID) (stop bool, err error)) error {
	if startNode != nil && startNode.Variable != nil {
		if v, ok := row.Get(*startNode.Variable); ok {
			id, resolved := pe.valueNodeID(v)
			if !resolved {
				return nil
			}
			_, err := fn(id)
			return err
		}
	}
	return pagedForEachNodeID(ctx, pe.paged, fn)
}

// pagedFixedCandidates returns the relationships the fixed hop s may cross from
// cur in direction dir at the reader's snapshot: of an accepted type (the
// cursor's type filter, OR semantics) and satisfying the hop's property map
// when it declares one. With into set, only relationships whose other
// endpoint is nbr are read (ExpandInto). Each candidate carries the stored
// endpoints and the relationship-record id (D6b). An undirected hop reads a
// self-loop once; an incoming hop includes the node's self-loops.
//
// The candidates are collected before the caller recurses, so no cursor is
// held across a nested traversal. They are the top of the evaluator's hopBuf
// stack: the caller notes len(pe.hopBuf) before the call and gives it to
// [patternEvaluator.releaseHops] when it has read them, on every return. Until
// then a nested hop pushes above them — in the same array or, when it grows, in
// a new one — so the returned slice never changes.
func (pe *patternEvaluator) pagedFixedCandidates(ctx context.Context, cur graph.NodeID, s step, dir ast.RelDirection, into bool, nbr graph.NodeID) ([]candidateHop, error) {
	ps := pe.paged
	var typeBuf [hopTypeRoom]uint32
	types, fillable, err := pagedHopTypes(ctx, ps, s.rel, typeBuf[:0])
	if err != nil || !fillable {
		return nil, err
	}
	tc := ps.PagedKernel().RelTraversalCursor()
	defer tc.Close()
	snap := ps.PagedSnapshot()
	if into {
		tc.InitInto(ctx, snap, uint64(cur), pagedHopDirection(dir), types, uint64(nbr))
	} else {
		tc.Init(ctx, snap, uint64(cur), pagedHopDirection(dir), types)
	}
	base := len(pe.hopBuf)
	for tc.Next() {
		pe.relTypeChecks++
		rel := tc.RelID()
		if s.props != nil {
			ok, perr := pagedRelPropsMatch(ctx, ps, rel, s.props)
			if perr != nil {
				return nil, perr
			}
			if !ok {
				continue
			}
		}
		pe.hopBuf = append(pe.hopBuf, candidateHop{
			srcID:   graph.NodeID(tc.Source()),
			dstID:   graph.NodeID(tc.Target()),
			handle:  rel,
			slot:    int(rel),
			forward: tc.Dir() != record.DirIn,
		})
	}
	if err := tc.Err(); err != nil {
		return nil, fmt.Errorf("cypher: paged traversal of node %d: %w", cur, err)
	}
	return pe.hopBuf[base:], nil
}

// releaseHops pops the candidates pushed on hopBuf since its length was base.
func (pe *patternEvaluator) releaseHops(base int) { pe.hopBuf = pe.hopBuf[:base] }

// pagedMatchHop is [patternEvaluator.matchUnboundHop] on the paged engine: it
// tries every relationship the fixed hop s may cross from srcID and recurses
// into the remaining steps from the node it reaches, stopping at the first
// complete match. A bound end node restricts the read to the relationships
// into that node. With a non-nil used a relationship already on the path is
// skipped (relationship isomorphism, rmp #2895).
func (pe *patternEvaluator) pagedMatchHop(ctx context.Context, srcID graph.NodeID, s step, remaining []step, row expr.RowContext, used relPath) (bool, error) {
	endID, endBound, endOK := pe.boundEndID(s.node, row)
	if endBound && !endOK {
		return false, nil
	}
	// The end node's labels are resolved once for all its candidates (rmp #3535).
	// A label never created is carried by no node, so nothing is read then.
	var endLabels []uint32
	var labelBuf [labelTokenRoom]uint32
	checkEnd := s.node != nil && (len(s.node.Labels) > 0 || s.nodeProps != nil)
	if checkEnd {
		toks, known, err := pagedLabelTokens(pagedReadContext(pe.paged), pe.paged, s.node.Labels, labelBuf[:0])
		if err != nil {
			pe.paged.PagedReadFailed(err)
		}
		if !known {
			return false, nil
		}
		endLabels = toks
	}
	defer pe.releaseHops(len(pe.hopBuf))
	cands, err := pe.pagedFixedCandidates(ctx, srcID, s, hopDirection(s.rel), endBound, endID)
	if err != nil {
		return false, err
	}
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		inst := c.instance()
		if relUsed(used, inst) {
			continue
		}
		dst := c.traversalDst()
		if checkEnd {
			ok, err := pagedNodeHolds(pagedReadContext(pe.paged), pe.paged, uint64(dst), endLabels, s.nodeProps)
			if err != nil {
				pe.paged.PagedReadFailed(err)
			}
			if !ok {
				continue
			}
		}
		found, merr := pe.matchSteps(ctx, dst, remaining, row, pushRel(used, inst))
		if merr != nil || found {
			return found, merr
		}
	}
	return false, nil
}

// startGone reports whether the head of a pattern names a node of row that is deleted or null, for a
// pattern that does not see it by itself: a hop reads the relationships of the node, but a path
// of length zero reads nothing, and a property map is evaluated before the first hop (rmp
// #4139). A pattern in an expression is a read that is not stable (cypher/ir/eagerness.go), so
// no later clause deletes while it runs.
func (pe *patternEvaluator) startGone(start *ast.NodePattern, steps []step, row expr.RowContext) bool {
	if start == nil || start.Variable == nil {
		return false
	}
	needed := len(steps) == 0 || start.Properties != nil
	for i := range steps {
		needed = needed || steps[i].hasProps()
	}
	if !needed && steps[0].isVarLen() {
		minDepth, _ := varLenBounds(steps[0].rel)
		needed = minDepth == 0
	}
	if !needed {
		return false
	}
	v, bound := row.Get(*start.Variable)
	if !bound {
		return false
	}
	id, ok := pe.valueNodeID(v)
	return !ok || !pagedNodeExists(pe.paged, id)
}

// pagedMatchPattern is [patternEvaluator.matchPattern] on the paged engine.
func (pe *patternEvaluator) pagedMatchPattern(ctx context.Context, pp *ast.PathPattern, row expr.RowContext) (bool, error) {
	startNode := pp.Head.Node
	steps := collectSteps(pp.Head)
	if pe.startGone(startNode, steps, row) {
		return false, nil
	}
	if len(steps) == 0 {
		// Single-node pattern: some start node exists.
		seen := false
		err := pe.pagedForEachStart(ctx, startNode, row, func(graph.NodeID) (bool, error) {
			seen = true
			return true, nil
		})
		if err != nil || !seen {
			return false, err
		}
		return startNode == nil || pe.nodePatternFilter(startNode, row), nil
	}
	startProps, ok, err := pe.resolveNodeProps(ctx, startNode, row)
	if err != nil || !ok {
		return false, err
	}
	for i := range steps {
		if !steps[i].hasProps() {
			continue
		}
		s, ok, err := pe.resolveStep(ctx, steps[i], row)
		if err != nil || !ok {
			return false, err
		}
		steps[i] = s
	}
	used := newRelPath(steps)
	found := false
	err = pe.pagedForEachStart(ctx, startNode, row, func(sid graph.NodeID) (bool, error) {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if !pe.checkStartNode(startNode, startProps, sid, row) {
			return false, nil
		}
		ok, merr := pe.matchSteps(ctx, sid, steps, row, used)
		if merr != nil {
			return true, merr
		}
		found = ok
		return ok, nil
	})
	return found, err
}

// pagedEnumeratePatternMatches is [patternEvaluator.enumeratePatternMatches] on
// the paged engine.
func (pe *patternEvaluator) pagedEnumeratePatternMatches(ctx context.Context, pp *ast.PathPattern, row expr.RowContext, cb func(expr.RowContext) error) error {
	startNode := pp.Head.Node
	steps := collectSteps(pp.Head)
	if pe.startGone(startNode, steps, row) {
		return nil
	}
	refs := pe.sameHopRefsOf(pp)
	lateStart := refs != nil && refs.start
	var startProps *nodePropValues
	if !lateStart {
		var ok bool
		var err error
		if startProps, ok, err = pe.resolveNodeProps(ctx, startNode, row); err != nil || !ok {
			return err
		}
	}
	var late []bool
	if refs != nil {
		late = refs.hops
	}
	used := newRelPath(steps)
	return pe.pagedForEachStart(ctx, startNode, row, func(sid graph.NodeID) (bool, error) {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		base := cloneRow(row)
		if lateStart {
			// The start node's map reads the start node itself: bind it first
			// (rmp #2916).
			base.Set(*startNode.Variable, pe.varLenNodeValue(sid))
			props, ok, err := pe.resolveNodeProps(ctx, startNode, base)
			if err != nil {
				return true, err
			}
			if !ok || !pe.checkStartNode(startNode, props, sid, row) {
				return false, nil
			}
			return false, pe.enumerateSteps(ctx, sid, steps, late, base, used, cb)
		}
		if !pe.checkStartNode(startNode, startProps, sid, row) {
			return false, nil
		}
		if startNode != nil && startNode.Variable != nil {
			base.Set(*startNode.Variable, pe.varLenNodeValue(sid))
		}
		return false, pe.enumerateSteps(ctx, sid, steps, late, base, used, cb)
	})
}

// pagedBoundRel completes [patternEvaluator.boundRelHop] on the paged engine
// for the relationship value bound on the row: its id is the record id (D6b),
// start and end its stored endpoints. The relationship fills the hop when its
// record exists at the snapshot with those endpoints, an accepted type and
// the hop's properties. A read failure is recorded on the view and fills no
// hop.
func (pe *patternEvaluator) pagedBoundRel(c candidateHop, id uint64, start, end graph.NodeID, s step) (candidateHop, bool) {
	ok, err := pe.pagedRelFillsHop(pagedReadContext(pe.paged), id, start, end, s)
	if err != nil {
		pe.paged.PagedReadFailed(err)
		return c, false
	}
	if !ok {
		return c, false
	}
	c.srcID, c.dstID, c.handle, c.slot = start, end, id, int(id)
	return c, true
}

// pagedRelFillsHop reports whether relationship id exists at the snapshot as
// start → end, carries one of the hop's types and satisfies its property map.
func (pe *patternEvaluator) pagedRelFillsHop(ctx context.Context, id uint64, start, end graph.NodeID, s step) (bool, error) {
	ps := pe.paged
	var typeBuf [hopTypeRoom]uint32
	types, fillable, err := pagedHopTypes(ctx, ps, s.rel, typeBuf[:0])
	if err != nil || !fillable {
		return false, err
	}
	rc := ps.PagedKernel().RelCursor()
	defer rc.Close()
	exists, err := rc.Single(ctx, ps.PagedSnapshot(), id)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of relationship %d: %w", id, err)
	}
	if !exists || rc.Source() != uint64(start) || rc.Target() != uint64(end) {
		return false, nil
	}
	pe.relTypeChecks++
	if len(types) > 0 && !containsToken(types, rc.Type()) {
		return false, nil
	}
	if s.props == nil {
		return true, nil
	}
	return pagedRelPropsMatch(ctx, ps, id, s.props)
}

// containsToken reports whether toks holds t. A pattern names a handful of
// types, so a linear scan beats any set.
func containsToken(toks []uint32, t uint32) bool {
	for _, x := range toks {
		if x == t {
			return true
		}
	}
	return false
}

// pagedAnchorExists reports whether node id exists at ps's snapshot; a read
// failure is recorded on the view and reports false, which sends an
// adjacency-answered count back to its inner plan.
func pagedAnchorExists(ctx context.Context, ps exec.PagedSource, id graph.NodeID) bool {
	nc := ps.PagedKernel().NodeCursor()
	defer nc.Close()
	ok, err := nc.Single(ctx, ps.PagedSnapshot(), uint64(id))
	if err != nil {
		ps.PagedReadFailed(fmt.Errorf("cypher: paged read of node %d: %w", id, err))
		return false
	}
	return ok
}

// pagedOutDegree counts the outgoing relationships of anchor (self-loops once)
// of relType when typed, whose far endpoint carries every label of farLabels,
// at ps's snapshot, stopping at ceiling. It reads through a relationship
// traversal cursor: the durable per-node DEGREE counter exists only for a
// dense node and the seam exposes no density test, so an absent counter
// cannot be told from a zero degree, and the cursor is the exact path (D24).
//
// ok is false when the anchor does not exist at the snapshot or a read fails
// (recorded on the view); the caller then drives its inner plan. A type or
// label that was never created yields an exact zero.
func pagedOutDegree(ps exec.PagedSource, anchor graph.NodeID, relType string, typed bool, farLabels []string, ceiling int) (int64, bool) {
	ctx := pagedReadContext(ps)
	if !pagedAnchorExists(ctx, ps, anchor) {
		return 0, false
	}
	ts := ps.PagedTokens()
	var typeBuf [1]uint32
	var types []uint32
	if typed {
		tok, ok, err := ts.Lookup(ctx, record.TokenRelType, relType)
		if err != nil {
			ps.PagedReadFailed(fmt.Errorf("cypher: resolve relationship type %q: %w", relType, err))
			return 0, false
		}
		if !ok {
			return 0, true
		}
		typeBuf[0] = tok
		types = typeBuf[:]
	}
	var labelBuf [4]uint32
	labels := labelBuf[:0]
	for _, name := range farLabels {
		tok, ok, err := ts.Lookup(ctx, record.TokenLabel, name)
		if err != nil {
			ps.PagedReadFailed(fmt.Errorf("cypher: resolve label %q: %w", name, err))
			return 0, false
		}
		if !ok {
			return 0, true
		}
		labels = append(labels, tok)
	}
	if ceiling <= 0 {
		return 0, true
	}
	k := ps.PagedKernel()
	snap := ps.PagedSnapshot()
	tc := k.RelTraversalCursor()
	defer tc.Close()
	var nc *kernel.NodeCursor
	if len(labels) > 0 {
		nc = k.NodeCursor()
		defer nc.Close()
	}
	tc.Init(ctx, snap, uint64(anchor), record.Outgoing, types)
	n := 0
	for n < ceiling && tc.Next() {
		if nc != nil {
			ok, err := pagedNodeHasLabels(ctx, nc, snap, tc.Other(), labels)
			if err != nil {
				ps.PagedReadFailed(err)
				return 0, false
			}
			if !ok {
				continue
			}
		}
		n++
	}
	if err := tc.Err(); err != nil {
		ps.PagedReadFailed(fmt.Errorf("cypher: paged traversal of node %d: %w", anchor, err))
		return 0, false
	}
	return int64(n), true
}

// pagedNodeHasLabels reports whether node id exists at snap and carries every label token of
// labels. It reads the slot and the label section of the node, never its properties or adjacency
// ([kernel.NodeCursor.ExistsWithLabel]), and leaves nc without a position to rely on. Of a long
// list it reads the labels once ([cursorHasLabels]).
func pagedNodeHasLabels(ctx context.Context, nc *kernel.NodeCursor, snap mvcc.Snapshot, id uint64, labels []uint32) (ok bool, err error) {
	switch {
	case len(labels) == 0:
		ok, err = nc.Exists(ctx, snap, id)
	case len(labels) > fewLabels:
		if ok, err = nc.Single(ctx, snap, id); ok && err == nil {
			ok, err = cursorHasLabels(nc, labels)
		}
	default:
		for _, t := range labels {
			var exists bool
			if exists, ok, err = nc.ExistsWithLabel(ctx, snap, id, t); err != nil || !exists || !ok {
				ok = false
				break
			}
		}
	}
	if err != nil {
		return false, fmt.Errorf("cypher: paged labels of node %d: %w", id, err)
	}
	return ok, nil
}
