package cypher

// paged_seam.go — the planner side of the paged-engine read seam (sprint 382
// tasks 3451 node scans, 3452 entity materialisation, 3453 cursor-based expand,
// 3455 index seeks).
//
// # Where the seam comes from
//
// A statement reads the paged engine through the read view its build reads
// through, *lpg.ReadView[string, float64], whose storage backend's view
// ([lpg.ReadView.Paged]) implements [exec.PagedSource] (PagedKernel,
// PagedSnapshot, PagedTokens, PagedCountDeltas, PagedReadFailed). Every graph
// is backed by the paged engine (D645); a view bound to a registered snapshot
// carries the seam, and the engine builds every statement over such a view.
//
// The seam is taken from the view, never from the graph, because the view
// carries the reader's snapshot.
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
// the value of an entity that cannot be resolved.

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/exprseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedOf returns the paged-engine seam of the read view g, or nil when g is
// nil or is bound to no snapshot.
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
	// reads, when not nil, keeps the node read last for the next read (node_reads.go).
	reads *nodeReads
}

// pagedReader returns the read of ps under the context of [pagedReadContext].
func pagedReader(ps exec.PagedSource) pagedRead {
	return pagedRead{ps: ps, ctx: pagedReadContext(ps)}
}

// pagedReadContext returns the context of a read whose caller has none: one that is never
// cancelled, or, once a read of ps has failed, one that has ended. The statement can then only
// fail, and an expression may still read thousands of entities before it looks at the context
// of the statement; none of them waits for a page frame any more (rmp #4065).
func pagedReadContext(ps exec.PagedSource) context.Context {
	if v, ok := ps.(pagedViewErr); ok {
		if err := v.Err(); err != nil {
			return readfail.Ended(err)
		}
	}
	return context.Background()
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
	// propsKeys reads only the keys of a list, with their values. An entity that
	// has some of them holds null under the others; one that has none has no map.
	propsKeys
	// propsKeyNames reads every key under a non-null placeholder value (keys()).
	propsKeyNames
)

// node reads node id: its labels when labels is set, and its properties as mode
// and keys select. ok is false when the node does not exist at the snapshot.
//
// One read gives the labels and the properties, and the kept node answers for both
// (node_reads.go). Labels alone are read without the properties when nothing is kept: a
// property block in a chain is not read for them.
func (r pagedRead) node(id uint64, labels bool, mode propMode, keys []string) (expr.NodeValue, bool, error) {
	nv := expr.NodeValue{ID: id}
	if mode == propsNone {
		if labels {
			names, ok, err := r.nodeLabels(id)
			nv.Labels = names
			return nv, ok, err
		}
		ok, err := r.nodeExists(id)
		return nv, ok, err
	}
	pc, k := r.propertyCursor(id)
	defer r.doneWith(pc, k)
	ok, err := r.nodeProperties(pc, k, id)
	if err != nil || !ok {
		return expr.NodeValue{}, false, err
	}
	if labels {
		var inline [8]uint32
		toks, lerr := pc.Labels(inline[:0])
		if nv.Labels, err = r.labelNames(id, toks, lerr); err != nil {
			return expr.NodeValue{}, false, err
		}
	}
	if nv.Properties, err = r.propMap(pc, k, mode, keys); err != nil {
		k.drop()
		return expr.NodeValue{}, false, fmt.Errorf("cypher: paged properties of node %d: %w", id, err)
	}
	return nv, true, nil
}

// nodeLabels returns the label names of node id, in ascending token order, and whether the
// node exists at the snapshot: from the kept node when it is that one, else from a read of
// the node that keeps nothing.
func (r pagedRead) nodeLabels(id uint64) ([]string, bool, error) {
	var inline [8]uint32
	if toks, exists, known, err := r.keptLabels(id, inline[:0]); known {
		names, err := r.labelNames(id, toks, err)
		return names, exists && err == nil, err
	}
	nc := r.ps.PagedKernel().NodeCursor()
	defer nc.Close()
	r.countRead(readWholeNode)
	ok, err := nc.Single(r.ctx, r.ps.PagedSnapshot(), id)
	if err != nil {
		return nil, false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	if !ok {
		return nil, false, nil
	}
	toks, err := nc.Labels(inline[:0])
	names, err := r.labelNames(id, toks, err)
	return names, err == nil, err
}

// labelNames returns the names of toks, the label tokens of node id, whose read returned err.
func (r pagedRead) labelNames(id uint64, toks []uint32, err error) ([]string, error) {
	if err != nil {
		return nil, fmt.Errorf("cypher: paged labels of node %d: %w", id, err)
	}
	if len(toks) == 0 {
		return nil, nil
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
// select. An entity with no selected property yields a nil map. k is the kept node whose cursor
// pc is, nil for none and for a relationship.
func (r pagedRead) propMap(pc *kernel.PropertyCursor, k *keptNode, mode propMode, keys []string) (expr.MapValue, error) {
	var props expr.MapValue
	if mode == propsKeys {
		for _, name := range keys {
			e, found, err := r.property(pc, k, name, 0)
			if err != nil {
				return nil, err
			}
			if !found {
				continue
			}
			v, verr := entryValue(pc, e)
			if verr != nil {
				return nil, verr
			}
			if props == nil {
				props = make(expr.MapValue, len(keys))
				for _, k := range keys {
					props[k] = expr.Null
				}
			}
			props[name] = v
		}
		return props, nil
	}
	ts := r.ps.PagedTokens()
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
		v, verr := propertyValue(pc)
		if verr != nil {
			return nil, verr
		}
		props[name] = v
	}
	if err := pc.Err(); err != nil {
		return nil, err
	}
	return props, nil
}

// nodeProperty reads property key of node id. exists reports whether the node
// exists at the snapshot, found whether it holds the property.
func (r pagedRead) nodeProperty(id uint64, key string) (pv lpg.PropertyValue, found, exists bool, err error) {
	pc, k := r.propertyCursor(id)
	defer r.doneWith(pc, k)
	e, found, exists, err := r.findNodeProperty(pc, k, id, key, 0)
	if err != nil || !found {
		return pv, false, exists, err
	}
	pv, err = propEntryValue(pc, e)
	if err != nil {
		return pv, false, true, propertyReadError(key, id, err)
	}
	return pv, true, true, nil
}

// nodePropertyValue is [pagedRead.nodeProperty] returning what [lpgPropToExpr] makes of the
// value.
func (r pagedRead) nodePropertyValue(id uint64, key string) (v expr.Value, found bool, err error) {
	pc, k := r.propertyCursor(id)
	defer r.doneWith(pc, k)
	e, found, _, err := r.findNodeProperty(pc, k, id, key, 0)
	if err != nil || !found {
		return nil, false, err
	}
	if v, err = entryValue(pc, e); err != nil {
		return nil, false, propertyReadError(key, id, err)
	}
	return v, true, nil
}

// propertyValue is [entryValue] for the property that pc is on.
func propertyValue(pc *kernel.PropertyCursor) (expr.Value, error) {
	return entryValue(pc, pc.Entry())
}

// entryValue returns the value of e, an entry of the block of pc, as [lpgPropToExpr] makes it.
// What [inlineScalar] decodes gets no [lpg.PropertyValue] around it, which would be read once
// and dropped (rmp #4236).
func entryValue(pc *kernel.PropertyCursor, e record.PropEntry) (expr.Value, error) {
	if sv, ok := inlineScalar(e); ok {
		if v, known := scalarToExpr(sv); known {
			return v, nil
		}
	}
	pv, err := propEntryValue(pc, e)
	if err != nil {
		return nil, err
	}
	return lpgPropToExpr(pv), nil
}

// propertyReadError returns err, the failure of the read of property key of node id, with what
// was read.
func propertyReadError(key string, id uint64, err error) error {
	return fmt.Errorf("cypher: paged property %q of node %d: %w", key, id, err)
}

// nodePropertyScalar is [pagedRead.nodeProperty] returning what
// [lpg.ScalarOf] makes of the value. An inline int64, float64, bool, string or
// Date is decoded in place, without the boxed [lpg.PropertyValue] that
// heap-allocates it (rmp #3596); every other value is read boxed. A comparison with a
// constant does not come here: it reads a string without a copy ([pagedRead.testNodeProperty]).
func (r pagedRead) nodePropertyScalar(id uint64, key string) (sv lpg.PropertyScalar, found, exists bool, err error) {
	pc, k := r.propertyCursor(id)
	defer r.doneWith(pc, k)
	e, found, exists, err := r.findNodeProperty(pc, k, id, key, 0)
	if err != nil || !found {
		return sv, false, exists, err
	}
	if sv, ok := inlineScalar(e); ok {
		return sv, true, true, nil
	}
	pv, err := propEntryValue(pc, e)
	if err != nil {
		return sv, false, true, propertyReadError(key, id, err)
	}
	return lpg.ScalarOf(pv), true, true, nil
}

// findNodeProperty returns the entry of property key of node id, through pc, the cursor of k.
// exists reports whether the node exists at the snapshot, found whether it holds the property.
// The bytes of the entry are valid until pc moves; bound is as in [cellTable.position].
func (r pagedRead) findNodeProperty(pc *kernel.PropertyCursor, k *keptNode, id uint64, key string, bound uint8) (e record.PropEntry, found, exists bool, err error) {
	if exists, err = r.onNode(pc, k, id); err != nil || !exists {
		return e, false, exists, err
	}
	e, found, err = r.property(pc, k, key, bound)
	return e, found, true, err
}

// inlineScalar returns what [lpg.ScalarOf] makes of the value of e, decoded in
// place, when it is an inline int64, float64, bool, string or Date; ok is false
// for every other value, which the caller reads boxed. Only a string allocates:
// its bytes alias the entry and are copied.
func inlineScalar(e record.PropEntry) (sv lpg.PropertyScalar, ok bool) {
	switch e.Kind {
	case record.KindInt64:
		if i, isInt := e.Int64(); isInt {
			return scalarseam.MakeScalar[lpg.PropertyKind, lpg.PropertyScalar](lpg.PropInt64, uint64(i), ""), true
		}
	case record.KindFloat64:
		if f, isFloat := e.Float64(); isFloat {
			return scalarseam.MakeScalar[lpg.PropertyKind, lpg.PropertyScalar](lpg.PropFloat64, math.Float64bits(f), ""), true
		}
	case record.KindBool:
		if b, isBool := e.Bool(); isBool {
			var n uint64
			if b {
				n = 1
			}
			return scalarseam.MakeScalar[lpg.PropertyKind, lpg.PropertyScalar](lpg.PropBool, n, ""), true
		}
	case record.KindString:
		if text, isText := e.Text(); isText {
			return scalarseam.MakeScalar[lpg.PropertyKind, lpg.PropertyScalar](lpg.PropString, 0, string(text)), true
		}
	case record.KindTemporal:
		if days, isDate := e.DateDays(); isDate {
			return scalarseam.MakeScalar[lpg.PropertyKind, lpg.PropertyScalar](lpg.PropTemporal, uint64(days), ""), true
		}
	}
	return sv, false
}

// nodeHasLabel reports whether node id exists and carries label. It reads the
// node's slot and the label section of its body only (task 3600), and nothing when it is
// the kept node.
func (r pagedRead) nodeHasLabel(id uint64, label string) (bool, error) {
	tok, ok, err := r.ps.PagedTokens().Lookup(r.ctx, record.TokenLabel, label)
	if err != nil {
		return false, fmt.Errorf("cypher: resolve label %q: %w", label, err)
	}
	if !ok {
		return false, nil
	}
	var inline [8]uint32
	if toks, exists, known, err := r.keptLabels(id, inline[:0]); known {
		if err != nil {
			return false, fmt.Errorf("cypher: paged labels of node %d: %w", id, err)
		}
		return exists && slices.Contains(toks, tok), nil
	}
	nc := r.ps.PagedKernel().NodeCursor()
	defer nc.Close()
	// One slot read answers existence and the label; only the label section
	// of the body is read, never its properties or adjacency (task 3600).
	exists, has, err := nc.ExistsWithLabel(r.ctx, r.ps.PagedSnapshot(), id, tok)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	return exists && has, nil
}

// nodeHasLabels reports whether node id exists and carries every one of labels. Of a long
// list it reads the labels of the node once: one read for each took time with the square of
// their number (rmp #4131).
func (r pagedRead) nodeHasLabels(id uint64, labels []string) (bool, error) {
	first := labels[:min(fewLabels, len(labels))] // most nodes lack one of these
	for _, label := range first {
		if has, err := r.nodeHasLabel(id, label); err != nil || !has {
			return false, err
		}
	}
	if len(labels) == len(first) {
		return true, nil
	}
	nv, ok, err := r.node(id, true, propsNone, nil)
	if err != nil || !ok {
		return false, err
	}
	carried := make(map[string]struct{}, len(nv.Labels))
	for _, label := range nv.Labels {
		carried[label] = struct{}{}
	}
	for _, label := range labels[len(first):] {
		if _, ok := carried[label]; !ok {
			return false, nil
		}
	}
	return true, nil
}

// rel reads relationship relID: its stored endpoints and type, and its
// properties as mode selects. ok is false when the relationship does not exist
// at the snapshot.
func (r pagedRead) rel(relID uint64, mode propMode, keys []string) (expr.RelationshipValue, bool, error) {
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
	if rv.Properties, err = r.propMap(pc, nil, mode, keys); err != nil {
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

// relPropMode returns which properties the use of a relationship variable needs, and their
// keys when it is some of them: none when the use reads only identity fields
// (id/type/startNode/endNode, #1659), those that the expression names when it names them all
// (rmp #4235), and every property otherwise. keys(r) reads all: the key names alone are
// a subset of that answer.
func relPropMode(use *nodeScalarUse) (propMode, []string) {
	switch {
	case use == nil || use.needsWholeNode || use.needsKeyNames:
		return propsAll, nil
	case len(use.keys)+len(use.presenceKeys) == 0:
		return propsNone, nil
	case len(use.prefetchKeys) == len(use.keys)+len(use.presenceKeys):
		return propsKeys, use.prefetchKeys
	}
	return propsAll, nil // the use was not finished: which keys it names is not known
}

// pagedNodeValue is the paged buildNodeValueFromID: the whole node, or a deleted
// node when it does not exist at the snapshot.
func pagedNodeValue(ps exec.PagedSource, id graph.NodeID) expr.NodeValue {
	return pagedReader(ps).nodeValue(id)
}

// nodeValue is [pagedNodeValue] through r.
func (r pagedRead) nodeValue(id graph.NodeID) expr.NodeValue {
	nv, ok, err := r.node(uint64(id), true, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return expr.NodeValue{ID: uint64(id)}
	}
	if !ok {
		return expr.NodeValue{ID: uint64(id), Deleted: true}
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
	return pagedReader(ps).upgradeNodeID(iv)
}

// upgradeNodeID is [pagedUpgradeNodeID] through r, for a value that is not negative.
func (r pagedRead) upgradeNodeID(v expr.IntegerValue) expr.Value {
	nv, exists, err := r.node(uint64(v), true, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return v
	}
	if !exists {
		return v
	}
	return nv
}

// markPartialNode and markPartialRel mark a value whose property map holds only
// what one expression reads, so that reading any other property fails the
// statement instead of answering null (rmp #3831).
var (
	markPartialNode = exprseam.PartialNode[expr.NodeValue]()
	markPartialRel  = exprseam.PartialRel[expr.RelationshipValue]()
)

// partialNode is the paged buildPartialNodeValueForFn: a concrete node
// carrying only what use needs, marked partial unless it holds every key. bound is that v
// is known to be a node of the snapshot when it is an integer ([nodeReads.bindsNode]).
func (r pagedRead) partialNode(v expr.Value, use *nodeScalarUse, bound bool) (expr.NodeValue, bool) {
	iv, ok := v.(expr.IntegerValue)
	if !ok || iv < 0 {
		return expr.NodeValue{}, false
	}
	mode := propsNone
	switch {
	case use.needsKeyNames && len(use.keys) > 0:
		mode = propsAll
	case use.needsKeyNames:
		mode = propsKeyNames // the placeholders also answer IS [NOT] NULL
	case len(use.prefetchKeys) > 0:
		mode = propsKeys
	}
	labels := use.needsLabelList || use.needsLabels
	if bound && !labels && mode == propsNone {
		return markPartialNode(expr.NodeValue{ID: uint64(iv)}), true // the id is all that is asked
	}
	nv, exists, err := r.node(uint64(iv), labels, mode, use.prefetchKeys)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return expr.NodeValue{}, false
	}
	if mode == propsKeys && nv.Properties == nil {
		nv.Properties = use.absentProps
	}
	if mode == propsNone || mode == propsKeys {
		nv = markPartialNode(nv)
	}
	return nv, exists
}

// pagedNodeExists reports whether id names a node at the view's current
// snapshot, recording a read failure on the view; see [pagedRead.nodeExists].
func pagedNodeExists(ps exec.PagedSource, id graph.NodeID) bool {
	return pagedReader(ps).checkNode(uint64(id))
}

// pagedFillScalarProperty writes one scalar property of node id, which
// the caller has not checked: handled is false when id names no node at the
// snapshot, and the caller then takes its row-at-a-time fallback.
func pagedFillScalarProperty(ps exec.PagedSource, dst *exec.Chunk, col int, id graph.NodeID, propName string) (handled bool, err error) {
	return pagedReader(ps).fillScalarProperty(dst, col, id, propName, 0)
}

// fillScalarProperty is [pagedFillScalarProperty] through r. bound is as in
// [cellTable.position].
func (r pagedRead) fillScalarProperty(dst *exec.Chunk, col int, id graph.NodeID, propName string, bound uint8) (handled bool, err error) {
	pc, k := r.propertyCursor(uint64(id))
	defer r.doneWith(pc, k)
	e, found, exists, err := r.findNodeProperty(pc, k, uint64(id), propName, bound)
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
	// An inline scalar or Date is decoded in place, unboxed (rmp #3596).
	if sv, ok := inlineScalar(e); ok {
		putScalar(dst, col, sv)
		return true, nil
	}
	pv, err := propEntryValue(pc, e)
	if err != nil {
		return false, r.fail(propertyReadError(propName, uint64(id), err))
	}
	if putPlainScalar(dst, col, lpg.ScalarOf(pv)) {
		return true, nil
	}
	dst.PutValue(col, lpgPropToExpr(pv))
	return true, nil
}

// keptScalar returns property key of the node in column nodeCol of row row of src as the scan
// that filled src read it, when that scan read at the snapshot a read would use now and the value
// is one [inlineScalar] decodes; otherwise its state is [exec.KeptUnknown] and the caller reads
// the store. A statement that writes moves its snapshot, so it never gets a value from before.
func keptScalar(ps exec.PagedSource, reads *nodeReads, src *exec.Chunk, row, nodeCol int, key string) (sv lpg.PropertyScalar, st exec.KeptState) {
	if nodeCol != 0 || !src.KeepsNodeProperties() {
		return sv, exec.KeptUnknown
	}
	e, st := src.KeptNodeProperty(row, key, reads.snapshotNow(ps))
	if st == exec.KeptValue {
		var ok bool
		if sv, ok = inlineScalar(e); !ok {
			st = exec.KeptUnknown
		}
	}
	return sv, st
}

// fillKeptScalar is [pagedFillScalarProperty] for the node in column nodeCol of row srcRow of src,
// from what the scan that filled src handed on; it reports false when the store must be read.
func fillKeptScalar(ps exec.PagedSource, reads *nodeReads, src *exec.Chunk, srcRow, nodeCol int, dst *exec.Chunk, col int, propName string) bool {
	sv, st := keptScalar(ps, reads, src, srcRow, nodeCol, propName)
	switch st {
	case exec.KeptAbsent:
		dst.PutNull(col)
	case exec.KeptValue:
		putScalar(dst, col, sv)
	default:
		return false
	}
	return true
}

// keepNodeProperties tells the scan below op which properties of its variable, the one in
// column 0 of schema, the expressions es read.
func keepNodeProperties(op exec.Operator, schema map[string]int, es ...ast.Expression) {
	for _, e := range es {
		for n := range ast.Walk(e) {
			p, ok := n.(*ast.Property)
			if !ok {
				continue
			}
			if v, ok := p.Receiver.(*ast.Variable); ok {
				if col, bound := schema[v.Name]; bound && col == 0 {
					exec.KeepNodeProperties(op, p.Key)
				}
			}
		}
	}
}

// putScalar writes sv, a value [inlineScalar] decoded, into dst's column col:
// a plain scalar unboxed, a Date as the value [lpgPropToExpr] makes of it.
func putScalar(dst *exec.Chunk, col int, sv lpg.PropertyScalar) {
	if putPlainScalar(dst, col, sv) {
		return
	}
	v, _ := scalarToExpr(sv) // a Date: inlineScalar decodes no other kind
	dst.PutValue(col, v)
}

// putPlainScalar writes sv into dst's column col unboxed and reports true when
// sv is an int64, float64, bool or string; it writes nothing otherwise.
func putPlainScalar(dst *exec.Chunk, col int, sv lpg.PropertyScalar) bool {
	switch sv.Kind() {
	case lpg.PropInt64:
		v, _ := sv.Int64()
		dst.PutInt64(col, v)
	case lpg.PropFloat64:
		v, _ := sv.Float64()
		dst.PutFloat64(col, v)
	case lpg.PropBool:
		v, _ := sv.Bool()
		dst.PutBool(col, v)
	case lpg.PropString:
		v, _ := sv.String()
		dst.PutString(col, v)
	default:
		return false
	}
	return true
}

// pagedRelValue is the paged buildRelationshipValueFromRow for relationship
// relID: endpoints and type from the record (D6b), so no orientation has to be
// recovered from a slot. One the statement deleted keeps its endpoints and
// type and is marked Deleted (rmp #3793). Any other relationship absent at the
// snapshot yields the value the old engine yields for one whose endpoints do not
// resolve: the row's endpoints, the declared type and no property.
func pagedRelValue(ps exec.PagedSource, relID, rowSrc, rowDst uint64, declaredType string, use *nodeScalarUse) expr.RelationshipValue {
	r := pagedReader(ps)
	mode, keys := relPropMode(use)
	rv, ok, err := r.rel(relID, mode, keys)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		ok = false
	}
	if ok {
		if mode == propsAll {
			return rv
		}
		if mode == propsKeys && rv.Properties == nil {
			rv.Properties = use.absentProps // null under each key, which is not "not loaded"
		}
		return markPartialRel(rv)
	}
	if err == nil {
		if rv, ok = r.deletedRel(relID); ok {
			return rv
		}
	}
	return expr.RelationshipValue{ID: relID, StartID: rowSrc, EndID: rowDst, Type: declaredType}
}

// pagedNodeResolver is the paged [expr.NodeResolver] of lazy node values.
//
// It holds only the seam and the node reads of its build, nil for none, and is safe for
// concurrent use.
type pagedNodeResolver struct {
	ps    exec.PagedSource
	reads *nodeReads
}

// NodeProperty implements [expr.NodeResolver].
func (r pagedNodeResolver) NodeProperty(id uint64, key string) (expr.Value, bool) {
	rd := r.reads.reader(r.ps)
	v, found, err := rd.nodePropertyValue(id, key)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
		return nil, false
	}
	return v, found
}

// HasNodeLabel implements [expr.NodeResolver].
func (r pagedNodeResolver) HasNodeLabel(id uint64, label string) bool {
	rd := r.reads.reader(r.ps)
	ok, err := rd.nodeHasLabel(id, label)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok
}

// HasNodeLabels reports whether node id carries every label of labels, which
// [expr.LazyNodeValue] asks of a resolver that can tell at once.
func (r pagedNodeResolver) HasNodeLabels(id uint64, labels []string) bool {
	rd := r.reads.reader(r.ps)
	ok, err := rd.nodeHasLabels(id, labels)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok
}

// pagedWalkNodeIDs calls fn with every node visible at ps's current snapshot in
// ascending id order, through one kernel node scan, until fn returns false. A
// read failure ends the walk and is recorded on the view.
func pagedWalkNodeIDs(ps exec.PagedSource, fn func(graph.NodeID) bool) {
	ctx := pagedReadContext(ps)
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
	ctx := pagedReadContext(ps)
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
// and exact). A failed read declines too and is recorded on the view, which ends
// the statement ([planReadFailed]).
func pagedNodeCount(ctx context.Context, ps exec.PagedSource, label string) (int64, bool) {
	n, exact, err := readNodeCount(ctx, ps, label)
	if err != nil {
		planReadFailed(ps, err)
	}
	return n, exact
}

// planReadFailed records err, the failure of a read that decides on a plan, on the view of the
// statement, which ends with it. The alternative to what could not be read is often a scan of a
// whole label, and when the read failed for want of a page frame, that scan takes many more of
// them (rmp #4096).
func planReadFailed(ps exec.PagedSource, err error) {
	ps.PagedReadFailed(fmt.Errorf("cypher: choose the plan: %w", err))
}

// readNodeCount is [pagedNodeCount] for a caller that returns the read failure.
func readNodeCount(ctx context.Context, ps exec.PagedSource, label string) (int64, bool, error) {
	tok := count.AnyLabel
	if label != "" {
		t, ok, err := ps.PagedTokens().Lookup(ctx, record.TokenLabel, label)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, true, nil
		}
		tok = t
	}
	n, exact, err := ps.PagedKernel().Counts(ps.PagedSnapshot(), ps.PagedCountDeltas()).Nodes(ctx, tok)
	if err != nil || !exact {
		return 0, false, err
	}
	return n, true, nil
}

// pagedLabelsCountBound is the label-intersection gate's cardinality on the
// paged engine: an upper bound of the nodes carrying every label of names,
// from the token index alone ([kernel.Kernel.LabelsCountBound]). A label never
// created makes the conjunction empty, (0, true); ok is false when the token
// lookup or the index read fails, which ends the statement ([planReadFailed]).
// At most 8 names are read (the gate's own limit); more decline.
func pagedLabelsCountBound(ctx context.Context, ps exec.PagedSource, names []string) (uint64, bool) {
	var buf [8]uint32
	if len(names) > len(buf) {
		return 0, false
	}
	ts := ps.PagedTokens()
	toks := buf[:0]
	for _, l := range names {
		t, ok, err := ts.Lookup(ctx, record.TokenLabel, l)
		if err != nil {
			planReadFailed(ps, err)
			return 0, false
		}
		if !ok {
			return 0, true
		}
		toks = append(toks, t)
	}
	n, err := ps.PagedKernel().LabelsCountBound(ctx, toks)
	if err != nil {
		planReadFailed(ps, err)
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
// and endNode bound to the statement's view v. The engine-wide overlay
// ([newGraphAwareRegistry]) reads a view with no snapshot, which has no paged
// seam, so startNode(r).name was null (FINDING 5342). Bound to the statement's
// view, the endpoint is materialised through the paged seam at the statement's
// snapshot and command id, so it sees the statement's own earlier writes. It
// costs one allocation per statement build.
//
// When reg is the statement's [nowAwareRegistry], which hosts the statement's
// call-site table, the overlay forwards that capability
// ([statementGraphAwareRegistry]); without it the evaluator finds no table
// behind the overlay and resolves, and re-evaluates, every call on every row,
// statement constants such as date($ref) included (rmp #3596).
func pagedStatementRegistry(reg expr.FunctionRegistry, v *lpg.ReadView[string, float64]) expr.FunctionRegistry {
	return new(statementGraphAwareRegistry).bind(reg, v)
}

// statementGraphAwareRegistry is the [graphAwareRegistry] overlay of one
// statement build over the statement's [nowAwareRegistry], forwarding the
// evaluator's call-site host capability (see cypher/expr/callsite.go) to it.
//
// startNode and endNode are never memoised: the function the overlay
// resolves for them is bound to this build's view, while the host's table
// serves every build of the statement, and a build of a later batch reads
// through another view. Every other function resolves through the host's
// delegate, as it does without the overlay.
//
// # Concurrency
//
// Safe for concurrent use by the goroutines evaluating one statement, as its
// host is: every field is written once, before the build runs.
type statementGraphAwareRegistry struct {
	graphAwareRegistry
	host *nowAwareRegistry
}

// bind is [pagedStatementRegistry] over storage the caller owns, r's own when
// reg is a [nowAwareRegistry]. The registry it returns then aliases r, so a
// caller binds one r once.
func (r *statementGraphAwareRegistry) bind(reg expr.FunctionRegistry, v *lpg.ReadView[string, float64]) expr.FunctionRegistry {
	host, ok := reg.(*nowAwareRegistry)
	if !ok {
		return newGraphAwareRegistry(reg, v)
	}
	r.graphAwareRegistry, r.host = graphAwareRegistry{delegate: reg, g: v}, host
	return r
}

// isViewBoundCall reports whether n calls a function the overlay binds to its
// build's view: startNode or endNode, matched as [graphAwareRegistry.Resolve]
// matches them.
func isViewBoundCall(n *ast.FunctionInvocation) bool {
	// Asked for every call of every row, so without the copy [ast.FunctionInvocation.Builtin]
	// makes of a name in mixed case.
	return !n.Host && len(n.Namespace) == 0 && (strings.EqualFold(n.Name, "startnode") || strings.EqualFold(n.Name, "endnode"))
}

// LoadCallSite implements the evaluator's call-site host capability.
func (r *statementGraphAwareRegistry) LoadCallSite(key *ast.FunctionInvocation) (any, bool) {
	if isViewBoundCall(key) {
		return nil, false
	}
	return r.host.LoadCallSite(key)
}

// StoreCallSite implements the evaluator's call-site host capability. It
// stores nothing for a view-bound call, which the evaluator then evaluates
// unmemoised.
func (r *statementGraphAwareRegistry) StoreCallSite(key *ast.FunctionInvocation, site any) any {
	if isViewBoundCall(key) {
		return nil
	}
	return r.host.StoreCallSite(key, site)
}

// FoldsStatementConstants implements the evaluator's call-site host capability:
// the host's answer, as the overlay's overrides are not statement-constant
// functions.
func (r *statementGraphAwareRegistry) FoldsStatementConstants() bool {
	return r.host.FoldsStatementConstants()
}
