package cypher

// paged_seam.go — the planner side of the paged-engine read seam (sprint 382
// tasks 3451 node scans, 3452 entity materialisation, 3453 cursor-based expand,
// 3455 index seeks).
//
// # What selects the paged path
//
// A statement reads the paged engine when the read view its build reads
// through, *lpg.ReadView[string, float64], carries a storage backend's view
// ([lpg.ReadView.Paged]) that implements [exec.PagedSource] (PagedKernel,
// PagedSnapshot, PagedTokens, PagedCountDeltas, PagedReadFailed). The
// store-backed graph of graph/lpg/paged (task 3434) attaches that backend to
// the lpg.Graph; a graph without one yields a nil view, and every operator and
// materialiser keeps its old-engine code path unchanged (D16a).
//
// The seam is taken from the view, never from the graph, because the view
// carries the reader's snapshot. [walkMutatorNodeIDs], whose caller holds only
// the graph, takes it from [lpg.Graph.Paged], which reads the newest committed
// state.
//
// # Identity mapping
//
// On the paged path a [graph.NodeID] is the paged node id (D5b dense ids) and
// a relationship cell carries the relationship-record id (D6b). Every paged
// operator emits those ids and every paged materialiser decodes them.
//
// # Errors
//
// Paged operators return cursor errors from Init/Next wrapped with %w. The
// materialisers below serve call sites whose signatures return a value and no
// error; they record a read failure on the view ([exec.PagedSource.PagedReadFailed]),
// which fails the statement and forbids its transaction's commit, and return
// the value the old engine returns for an entity it cannot resolve.

import (
	"context"
	"fmt"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedOf returns the paged-engine seam of the read view g, or nil when g is
// nil or reads the old engine.
func pagedOf(g *lpg.ReadView[string, float64]) exec.PagedSource {
	if g == nil {
		return nil
	}
	if ps, ok := g.Paged().(exec.PagedSource); ok {
		return ps
	}
	return nil
}

// pagedOfLabelSrc returns the paged seam of the view a label resolver reads, or
// nil.
func pagedOfLabelSrc(src labelResolverIface) exec.PagedSource {
	if r, ok := src.(*lpgLabelResolver); ok {
		return pagedOf(r.g)
	}
	return nil
}

// pagedRead is one materialisation read against the paged store: the seam and
// the context its cursors wait under. The materialisers' call sites carry no
// context, so they read under one that is never cancelled; a cursor waits only
// on page latches and page I/O.
//
// A pagedRead is a plain value, safe for concurrent use when its seam is.
type pagedRead struct {
	ps  exec.PagedSource
	ctx context.Context //nolint:containedctx // a per-call value, never stored beyond the call
}

// pagedReader returns the read of ps under a context that is never cancelled.
func pagedReader(ps exec.PagedSource) pagedRead {
	return pagedRead{ps: ps, ctx: context.Background()}
}

// fail records err on the view and returns it.
func (r pagedRead) fail(err error) error {
	r.ps.PagedReadFailed(err)
	return err
}

// propMode selects which properties a node or relationship read materialises.
type propMode uint8

const (
	// propsNone reads no property.
	propsNone propMode = iota
	// propsAll reads every property with its value.
	propsAll
	// propsKeys reads only the keys of a key set, with their values.
	propsKeys
	// propsKeyNames reads every key under a non-null placeholder value (keys()).
	propsKeyNames
)

// nodeExists reports whether node id exists at the reader's current snapshot.
func (r pagedRead) nodeExists(id uint64) (bool, error) {
	nc := r.ps.PagedKernel().NodeCursor()
	defer nc.Close()
	ok, err := nc.Single(r.ctx, r.ps.PagedSnapshot(), id)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	return ok, nil
}

// node reads node id: its labels when labels is set, and its properties as mode
// and keys select. ok is false when the node does not exist at the snapshot.
func (r pagedRead) node(id uint64, labels bool, mode propMode, keys map[string]struct{}) (expr.NodeValue, bool, error) {
	k := r.ps.PagedKernel()
	nc := k.NodeCursor()
	defer nc.Close()
	ok, err := nc.Single(r.ctx, r.ps.PagedSnapshot(), id)
	if err != nil {
		return expr.NodeValue{}, false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	if !ok {
		return expr.NodeValue{}, false, nil
	}
	nv := expr.NodeValue{ID: id}
	if labels {
		if nv.Labels, err = r.labelNames(nc); err != nil {
			return expr.NodeValue{}, false, err
		}
	}
	if mode == propsNone {
		return nv, true, nil
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	if err := nc.Properties(pc); err != nil {
		return expr.NodeValue{}, false, fmt.Errorf("cypher: paged properties of node %d: %w", id, err)
	}
	if nv.Properties, err = r.propMap(pc, mode, keys); err != nil {
		return expr.NodeValue{}, false, fmt.Errorf("cypher: paged properties of node %d: %w", id, err)
	}
	return nv, true, nil
}

// labelNames returns the label names of the node nc is positioned on, in
// ascending token order.
func (r pagedRead) labelNames(nc *kernel.NodeCursor) ([]string, error) {
	n := nc.LabelCount()
	if n == 0 {
		return nil, nil
	}
	var inline [8]uint32
	toks, err := nc.Labels(inline[:0])
	if err != nil {
		return nil, fmt.Errorf("cypher: paged labels of node %d: %w", nc.ID(), err)
	}
	names := make([]string, 0, len(toks))
	ts := r.ps.PagedTokens()
	for _, t := range toks {
		name, ok, rerr := ts.Resolve(r.ctx, record.TokenLabel, t)
		if rerr != nil {
			return nil, fmt.Errorf("cypher: resolve label token %d: %w", t, rerr)
		}
		if ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// propMap materialises the properties pc is positioned on as mode and keys
// select. A version with no selected property yields a nil map, as the old
// engine's nodePropsToExprMap does.
func (r pagedRead) propMap(pc *kernel.PropertyCursor, mode propMode, keys map[string]struct{}) (expr.MapValue, error) {
	ts := r.ps.PagedTokens()
	var props expr.MapValue
	if mode == propsKeys {
		for name := range keys {
			tok, ok, err := ts.Lookup(r.ctx, record.TokenPropKey, name)
			if err != nil {
				return nil, fmt.Errorf("cypher: resolve property key %q: %w", name, err)
			}
			if !ok {
				continue
			}
			found, ferr := pc.Find(tok)
			if ferr != nil {
				return nil, ferr
			}
			if !found {
				continue
			}
			pv, verr := pc.Value()
			if verr != nil {
				return nil, verr
			}
			if props == nil {
				props = make(expr.MapValue, len(keys))
			}
			props[name] = lpgPropToExpr(pv)
		}
		return props, nil
	}
	for pc.Next() {
		name, ok, err := ts.Resolve(r.ctx, record.TokenPropKey, pc.Key())
		if err != nil {
			return nil, fmt.Errorf("cypher: resolve property key token %d: %w", pc.Key(), err)
		}
		if !ok {
			continue
		}
		if props == nil {
			props = make(expr.MapValue)
		}
		if mode == propsKeyNames {
			props[name] = nodeKeyNamesPlaceholder
			continue
		}
		pv, verr := pc.Value()
		if verr != nil {
			return nil, verr
		}
		props[name] = lpgPropToExpr(pv)
	}
	if err := pc.Err(); err != nil {
		return nil, err
	}
	return props, nil
}

// nodeProperty reads property key of node id. exists reports whether the node
// exists at the snapshot, found whether it holds the property.
func (r pagedRead) nodeProperty(id uint64, key string) (pv lpg.PropertyValue, found, exists bool, err error) {
	k := r.ps.PagedKernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	exists, err = pc.InitNode(r.ctx, r.ps.PagedSnapshot(), id)
	if err != nil || !exists {
		if err != nil {
			err = fmt.Errorf("cypher: paged read of node %d: %w", id, err)
		}
		return pv, false, exists, err
	}
	tok, ok, err := r.ps.PagedTokens().Lookup(r.ctx, record.TokenPropKey, key)
	if err != nil {
		return pv, false, true, fmt.Errorf("cypher: resolve property key %q: %w", key, err)
	}
	if !ok {
		return pv, false, true, nil
	}
	if found, err = pc.Find(tok); err != nil || !found {
		return pv, false, true, err
	}
	pv, err = pc.Value()
	if err != nil {
		return pv, false, true, fmt.Errorf("cypher: paged property %q of node %d: %w", key, id, err)
	}
	return pv, true, true, nil
}

// nodeHasLabel reports whether node id exists and carries label.
func (r pagedRead) nodeHasLabel(id uint64, label string) (bool, error) {
	tok, ok, err := r.ps.PagedTokens().Lookup(r.ctx, record.TokenLabel, label)
	if err != nil {
		return false, fmt.Errorf("cypher: resolve label %q: %w", label, err)
	}
	if !ok {
		return false, nil
	}
	nc := r.ps.PagedKernel().NodeCursor()
	defer nc.Close()
	exists, err := nc.Single(r.ctx, r.ps.PagedSnapshot(), id)
	if err != nil || !exists {
		if err != nil {
			err = fmt.Errorf("cypher: paged read of node %d: %w", id, err)
		}
		return false, err
	}
	return nc.HasLabel(tok)
}

// rel reads relationship relID: its stored endpoints and type, and its
// properties as mode selects. ok is false when the relationship does not exist
// at the snapshot.
func (r pagedRead) rel(relID uint64, mode propMode, keys map[string]struct{}) (expr.RelationshipValue, bool, error) {
	k := r.ps.PagedKernel()
	rc := k.RelCursor()
	defer rc.Close()
	ok, err := rc.Single(r.ctx, r.ps.PagedSnapshot(), relID)
	if err != nil {
		return expr.RelationshipValue{}, false, fmt.Errorf("cypher: paged read of relationship %d: %w", relID, err)
	}
	if !ok {
		return expr.RelationshipValue{}, false, nil
	}
	rv := expr.RelationshipValue{ID: relID, StartID: rc.Source(), EndID: rc.Target()}
	name, named, err := r.ps.PagedTokens().Resolve(r.ctx, record.TokenRelType, rc.Type())
	if err != nil {
		return expr.RelationshipValue{}, false, fmt.Errorf("cypher: resolve relationship type token %d: %w", rc.Type(), err)
	}
	if named {
		rv.Type = name
	}
	if mode == propsNone {
		return rv, true, nil
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	if err := rc.Properties(pc); err != nil {
		return expr.RelationshipValue{}, false, fmt.Errorf("cypher: paged properties of relationship %d: %w", relID, err)
	}
	if rv.Properties, err = r.propMap(pc, mode, keys); err != nil {
		return expr.RelationshipValue{}, false, fmt.Errorf("cypher: paged properties of relationship %d: %w", relID, err)
	}
	return rv, true, nil
}

// relProperty reads property key of relationship relID.
func (r pagedRead) relProperty(relID uint64, key string) (lpg.PropertyValue, bool, error) {
	pc := r.ps.PagedKernel().PropertyCursor()
	defer pc.Close()
	exists, err := pc.InitRel(r.ctx, r.ps.PagedSnapshot(), relID)
	if err != nil {
		return lpg.PropertyValue{}, false, fmt.Errorf("cypher: paged read of relationship %d: %w", relID, err)
	}
	if !exists {
		return lpg.PropertyValue{}, false, nil
	}
	tok, ok, err := r.ps.PagedTokens().Lookup(r.ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		return lpg.PropertyValue{}, false, err
	}
	found, err := pc.Find(tok)
	if err != nil || !found {
		return lpg.PropertyValue{}, false, err
	}
	pv, err := pc.Value()
	if err != nil {
		return lpg.PropertyValue{}, false, fmt.Errorf("cypher: paged property %q of relationship %d: %w", key, relID, err)
	}
	return pv, true, nil
}

// relEndpoints returns the stored source and target of relationship relID and
// whether it exists at the snapshot.
func (r pagedRead) relEndpoints(relID uint64) (src, dst uint64, ok bool, err error) {
	rc := r.ps.PagedKernel().RelCursor()
	defer rc.Close()
	ok, err = rc.Single(r.ctx, r.ps.PagedSnapshot(), relID)
	if err != nil {
		return 0, 0, false, fmt.Errorf("cypher: paged read of relationship %d: %w", relID, err)
	}
	if !ok {
		return 0, 0, false, nil
	}
	return rc.Source(), rc.Target(), true, nil
}

// relPropMode returns the property materialisation a relationship variable's
// use needs: none when the use is proven to read only identity fields
// (id/type/startNode/endNode, #1659), every property otherwise. Every other
// use of the old engine's shaping (key names, presence placeholders) is a
// subset of the full map's answer, so the full map is the correct value for it.
func relPropMode(use *nodeScalarUse) propMode {
	if use != nil && !use.needsWholeNode && !use.needsKeyNames &&
		len(use.keys) == 0 && len(use.presenceKeys) == 0 {
		return propsNone
	}
	return propsAll
}

// pagedNodeValue is the paged buildNodeValueFromID: the whole node, or a value
// carrying only the id when the node does not exist at the snapshot.
func pagedNodeValue(ps exec.PagedSource, id graph.NodeID) expr.NodeValue {
	r := pagedReader(ps)
	nv, ok, err := r.node(uint64(id), true, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return expr.NodeValue{ID: uint64(id)}
	}
	if !ok {
		return expr.NodeValue{ID: uint64(id)}
	}
	return nv
}

// pagedUpgradeNodeID is the paged upgradeNodeIDToValue: v unchanged unless it
// is the id of a node that exists at the snapshot, then the whole node.
func pagedUpgradeNodeID(ps exec.PagedSource, v expr.Value) expr.Value {
	iv, ok := v.(expr.IntegerValue)
	if !ok || iv < 0 {
		return v
	}
	r := pagedReader(ps)
	nv, exists, err := r.node(uint64(iv), true, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return v
	}
	if !exists {
		return v
	}
	return nv
}

// pagedPartialNode is the paged buildPartialNodeValueForFn: a concrete node
// carrying only what use needs.
func pagedPartialNode(ps exec.PagedSource, v expr.Value, use *nodeScalarUse) (expr.NodeValue, bool) {
	iv, ok := v.(expr.IntegerValue)
	if !ok || iv < 0 {
		return expr.NodeValue{}, false
	}
	mode := propsNone
	switch {
	case use.needsKeyNames && len(use.keys) > 0:
		mode = propsAll
	case use.needsKeyNames:
		mode = propsKeyNames
	case len(use.keys) > 0:
		mode = propsKeys
	}
	r := pagedReader(ps)
	nv, exists, err := r.node(uint64(iv), use.needsLabelList || use.needsLabels, mode, use.keys)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return expr.NodeValue{}, false
	}
	return nv, exists
}

// pagedNodeExists reports whether id names a node at the snapshot, recording a
// read failure on the view.
func pagedNodeExists(ps exec.PagedSource, id graph.NodeID) bool {
	r := pagedReader(ps)
	ok, err := r.nodeExists(uint64(id))
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok
}

// pagedFillScalarProperty is the paged fillScalarProperty for node id, which
// the caller has not checked: handled is false when id names no node at the
// snapshot, and the caller then takes its row-at-a-time fallback.
func pagedFillScalarProperty(ps exec.PagedSource, dst *exec.Chunk, col int, id graph.NodeID, propName string) (handled bool, err error) {
	r := pagedReader(ps)
	pv, found, exists, err := r.nodeProperty(uint64(id), propName)
	if err != nil {
		return false, r.fail(err)
	}
	if !exists {
		return false, nil
	}
	if !found {
		dst.PutNull(col)
		return true, nil
	}
	switch pv.Kind() {
	case lpg.PropInt64:
		if v, ok := pv.Int64(); ok {
			dst.PutInt64(col, v)
			return true, nil
		}
	case lpg.PropFloat64:
		if v, ok := pv.Float64(); ok {
			dst.PutFloat64(col, v)
			return true, nil
		}
	case lpg.PropBool:
		if v, ok := pv.Bool(); ok {
			dst.PutBool(col, v)
			return true, nil
		}
	case lpg.PropString:
		if s, ok := pv.String(); ok {
			dst.PutString(col, s)
			return true, nil
		}
	}
	dst.PutValue(col, lpgPropToExpr(pv))
	return true, nil
}

// pagedRelValue is the paged buildRelationshipValueFromRow for relationship
// relID: endpoints and type from the record (D6b), so no orientation has to be
// recovered from a slot. A relationship absent at the snapshot yields the
// value the old engine yields for one whose endpoints do not resolve: the
// row's endpoints, the declared type and no property.
func pagedRelValue(ps exec.PagedSource, relID, rowSrc, rowDst uint64, declaredType string, use *nodeScalarUse) expr.RelationshipValue {
	r := pagedReader(ps)
	rv, ok, err := r.rel(relID, relPropMode(use), nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		ok = false
	}
	if !ok {
		return expr.RelationshipValue{ID: relID, StartID: rowSrc, EndID: rowDst, Type: declaredType}
	}
	return rv
}

// pagedNodeResolver is the paged [expr.NodeResolver] of lazy node values.
//
// It holds only the seam and is safe for concurrent use.
type pagedNodeResolver struct{ ps exec.PagedSource }

// NodeProperty implements [expr.NodeResolver].
func (r pagedNodeResolver) NodeProperty(id uint64, key string) (expr.Value, bool) {
	rd := pagedReader(r.ps)
	pv, found, _, err := rd.nodeProperty(id, key)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
		return nil, false
	}
	if !found {
		return nil, false
	}
	return lpgPropToExpr(pv), true
}

// HasNodeLabel implements [expr.NodeResolver].
func (r pagedNodeResolver) HasNodeLabel(id uint64, label string) bool {
	rd := pagedReader(r.ps)
	ok, err := rd.nodeHasLabel(id, label)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok
}

// pagedRelResolver is the paged [expr.RelationshipResolver] of lazy
// relationship values: src.Handle is the relationship id.
//
// It holds only the seam and is safe for concurrent use.
type pagedRelResolver struct{ ps exec.PagedSource }

// RelProperty implements [expr.RelationshipResolver].
func (r pagedRelResolver) RelProperty(src expr.RelSource, key string) (expr.Value, bool) {
	rd := pagedReader(r.ps)
	pv, found, err := rd.relProperty(src.Handle, key)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
		return nil, false
	}
	if !found {
		return nil, false
	}
	return lpgPropToExpr(pv), true
}

// pagedWalkNodeIDs calls fn with every node visible at ps's current snapshot in
// ascending id order, through one kernel node scan, until fn returns false. A
// read failure ends the walk and is recorded on the view.
func pagedWalkNodeIDs(ps exec.PagedSource, fn func(graph.NodeID) bool) {
	ctx := context.Background()
	nc := ps.PagedKernel().NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, ps.PagedSnapshot(), 0, 0)
	for nc.Next() {
		if !fn(graph.NodeID(nc.ID())) {
			return
		}
	}
	if err := nc.Err(); err != nil {
		ps.PagedReadFailed(fmt.Errorf("cypher: paged node walk: %w", err))
	}
}

// pagedWalkLabel calls fn with every node carrying label at ps's current
// snapshot in ascending id order, through the token index (every candidate
// rechecked, D9a), until fn returns false.
func pagedWalkLabel(ps exec.PagedSource, label string, fn func(graph.NodeID) bool) {
	ctx := context.Background()
	tok, ok, err := ps.PagedTokens().Lookup(ctx, record.TokenLabel, label)
	if err != nil {
		ps.PagedReadFailed(fmt.Errorf("cypher: resolve label %q: %w", label, err))
		return
	}
	if !ok {
		return
	}
	lc := ps.PagedKernel().LabelScanCursor()
	defer lc.Close()
	lc.InitLabel(ctx, ps.PagedSnapshot(), tok, 0, 0)
	for lc.Next() {
		if !fn(graph.NodeID(lc.ID())) {
			return
		}
	}
	if err := lc.Err(); err != nil {
		ps.PagedReadFailed(fmt.Errorf("cypher: paged label walk of %q: %w", label, err))
	}
}

// pagedNodeCount returns the number of nodes carrying label ("" for every node)
// at ps's current snapshot when the durable counter is exact for it, and false
// when it declines (D24) or the label does not exist yet (then the count is 0
// and exact).
func pagedNodeCount(ctx context.Context, ps exec.PagedSource, label string) (int64, bool) {
	tok := count.AnyLabel
	if label != "" {
		t, ok, err := ps.PagedTokens().Lookup(ctx, record.TokenLabel, label)
		if err != nil {
			return 0, false
		}
		if !ok {
			return 0, true
		}
		tok = t
	}
	n, exact, err := ps.PagedKernel().Counts(ps.PagedSnapshot(), ps.PagedCountDeltas()).Nodes(ctx, tok)
	if err != nil || !exact {
		return 0, false
	}
	return n, true
}

// pagedLabelsCountBound is the label-intersection gate's cardinality on the
// paged engine: an upper bound of the nodes carrying every label of names,
// from the token index alone ([kernel.Kernel.LabelsCountBound]). A label never
// created makes the conjunction empty, (0, true); ok is false when the token
// lookup or the index read fails, and the planner then keeps its default
// plan. At most 8 names are read (the gate's own limit); more decline.
func pagedLabelsCountBound(ps exec.PagedSource, names []string) (uint64, bool) {
	var buf [8]uint32
	if len(names) > len(buf) {
		return 0, false
	}
	ctx := context.Background()
	ts := ps.PagedTokens()
	toks := buf[:0]
	for _, l := range names {
		t, ok, err := ts.Lookup(ctx, record.TokenLabel, l)
		if err != nil {
			return 0, false
		}
		if !ok {
			return 0, true
		}
		toks = append(toks, t)
	}
	n, err := ps.PagedKernel().LabelsCountBound(ctx, toks)
	if err != nil {
		return 0, false
	}
	return n, true
}

// pagedLabelBitmap returns the nodes carrying every label of labels at ps's
// current snapshot as a bitmap: the paged answer of the label resolver for the
// consumers that still take a bitmap. One label is a token-index scan; several
// are the AND of their token-index bitsets, rechecked once per surviving node
// ([kernel.LabelScanCursor.InitLabels]).
func pagedLabelBitmap(ctx context.Context, ps exec.PagedSource, labels []string) (*roaring64.Bitmap, error) {
	bm := roaring64.New()
	if len(labels) == 0 {
		return bm, nil
	}
	ts := ps.PagedTokens()
	toks := make([]uint32, 0, len(labels))
	for _, l := range labels {
		t, ok, err := ts.Lookup(ctx, record.TokenLabel, l)
		if err != nil {
			return nil, fmt.Errorf("cypher: resolve label %q: %w", l, err)
		}
		if !ok {
			return bm, nil
		}
		toks = append(toks, t)
	}
	k := ps.PagedKernel()
	lc := k.LabelScanCursor()
	defer lc.Close()
	// The labels' token-index bitsets are ANDed before any recheck, so a
	// conjunction rechecks only the nodes that carry every label's bit.
	lc.InitLabels(ctx, ps.PagedSnapshot(), toks, 0, 0)
	for lc.Next() {
		bm.Add(lc.ID())
	}
	if err := lc.Err(); err != nil {
		return nil, fmt.Errorf("cypher: paged label scan: %w", err)
	}
	return bm, nil
}

// pagedRelInverted reports whether relationship relID is stored dst -> src
// rather than in the traversal order src -> dst: a comparison of the record's
// endpoints with the traversal (D6b), replacing the old engine's handle,
// topology and slot ladder. A self-loop, an absent relationship and a read
// failure (recorded on the view) report false.
func pagedRelInverted(ps exec.PagedSource, src, dst graph.NodeID, relID uint64) bool {
	r := pagedReader(ps)
	s, t, ok, err := r.relEndpoints(relID)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok && s != t && s == uint64(dst) && t == uint64(src)
}

// PagedNodeRanges returns the id ranges of the walker's whole-graph scan on the
// paged engine, captured at its current snapshot, so a morsel-parallel leaf
// over it scans disjoint ranges with one cursor per worker instead of
// collecting every id (task 3451). It returns nil for an old-engine view and
// for a morsel walker. It satisfies exec's range-source seam.
func (w *lpgNodeWalker) PagedNodeRanges(_ context.Context) (*exec.PagedNodeRanges, error) {
	if w.morsel != nil {
		return nil, nil
	}
	ps := pagedOf(w.g)
	if ps == nil {
		return nil, nil
	}
	return exec.NewPagedNodeRanges(ps), nil
}

// PagedNodeRanges returns the id ranges of the paged label scan at the
// statement's current snapshot (task 3451), or nil on the old engine.
func (w *lpgLabelWalker) PagedNodeRanges(ctx context.Context) (*exec.PagedNodeRanges, error) {
	if w.paged == nil {
		return nil, nil
	}
	return exec.NewPagedLabelRanges(ctx, w.paged, w.label)
}

// pagedRangesOf forwards the range-source seam of a wrapped leaf source, nil
// when it offers none.
func pagedRangesOf(ctx context.Context, src nodeWalkerIface) (*exec.PagedNodeRanges, error) {
	if r, ok := src.(interface {
		PagedNodeRanges(ctx context.Context) (*exec.PagedNodeRanges, error)
	}); ok {
		return r.PagedNodeRanges(ctx)
	}
	return nil, nil
}

// PagedNodeRanges forwards the wrapped source's id ranges; the embedded
// interface does not carry the method.
func (s *serialPlanSource) PagedNodeRanges(ctx context.Context) (*exec.PagedNodeRanges, error) {
	return pagedRangesOf(ctx, s.nodeWalkerIface)
}

// PagedNodeRanges forwards the wrapped source's id ranges; the embedded
// interface does not carry the method.
func (s *leafColumnsSource) PagedNodeRanges(ctx context.Context) (*exec.PagedNodeRanges, error) {
	return pagedRangesOf(ctx, s.nodeWalkerIface)
}

// columnarExpandOf presents the expansion op (behind any profiling wrapper) as
// a column-major [exec.ChunkOperator] when its child is a chunk producer: the
// in-memory [exec.Expand] through [exec.NewColumnarExpand], the paged
// [exec.PagedExpand] through [exec.NewColumnarPagedExpand] (D575). setDstAdmit
// installs a far-endpoint predicate on the expansion. ok is false for any other
// operator or a row-mode child.
func columnarExpandOf(op exec.Operator) (setDstAdmit func(exec.DstAdmit), col exec.ChunkOperator, ok bool) {
	switch exp := exec.UnwrapProfiled(op).(type) {
	case *exec.Expand:
		col, ok = exec.NewColumnarExpand(exp)
		return func(a exec.DstAdmit) { exp.WithDstAdmit(a) }, col, ok
	case *exec.PagedExpand:
		col, ok = exec.NewColumnarPagedExpand(exp)
		return func(a exec.DstAdmit) { exp.WithDstAdmit(a) }, col, ok
	}
	return nil, nil, false
}

// pagedStatementRegistry returns reg overlaid with the graph-aware startNode
// and endNode bound to the statement's view v when v reads the paged engine,
// and reg unchanged otherwise. The engine-wide overlay ([newGraphAwareRegistry])
// reads a view with no snapshot, which on a store-backed graph has no paged
// seam: it read the empty in-memory skeleton, so startNode(r).name was null
// (FINDING 5342). Bound to the statement's view, the endpoint is materialised
// through the paged seam at the statement's snapshot and command id, so it sees
// the statement's own earlier writes. It costs one allocation per paged
// statement and nothing on the in-memory engine.
func pagedStatementRegistry(reg expr.FunctionRegistry, v *lpg.ReadView[string, float64]) expr.FunctionRegistry {
	if pagedOf(v) == nil {
		return reg
	}
	return newGraphAwareRegistry(reg, v)
}
