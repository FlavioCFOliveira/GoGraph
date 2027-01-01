package exec

// paged_index.go — property-index and relationship-index lookups over the paged
// engine (sprint 382 task 3455, catalogue need N72).
//
// The index-driven operators of this package ([NodeByIndexSeek],
// [NodeByIndexSeekSet], [NodeByIndexRangeScan], [IndexNestedLoopJoin], the
// relationship index scans) read through small lookup interfaces. [PagedPropIndex]
// implements those interfaces over the paged B+tree indexes (store/index,
// opened through store/kernel), so the operators and the plans that build them
// stay as they are and only the lookup changes.
//
// # Recheck, not proof (D9a)
//
// Index entries are unversioned candidates. Every candidate the kernel returns
// has already been rechecked against the version the reader's snapshot sees:
// the entity exists, carries the index's label or type and holds a value
// matching the seek. A seek therefore never returns an entity whose snapshot
// state does not satisfy the predicate, and an entry for an old value finds the
// entity for a reader whose snapshot predates the change. Nothing here asks the
// old engine's DescribesSnapshot proof.
//
// # Index not usable at the snapshot
//
// The planner's catalogue may name an index the store cannot serve at the
// reader's snapshot: still populating, made ONLINE after the snapshot started
// (store/kernel Kernel.FindIndex, sprint DECISION 554), or dropped meanwhile.
// The seeks and range lookups then answer by a scan of the scoping label's or
// relationship type's token index at the snapshot, every candidate rechecked
// and its value compared under openCypher equality or ordering
// ([PagedPropIndex.scanSeek]): the same answer, at scan cost. A count
// ([PagedPropIndex.CountRange]) reports itself inexact instead, which makes the
// cost gates keep the scan plan.
//
// # Index kinds (D10a)
//
// One ordered tree serves the hash and the range kinds; equality follows
// openCypher `=` (cross-type numeric equality included) and ranges openCypher
// ordering, as store/index implements them.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PagedPropIndex is the lookup of one paged property index, named by the
// entity kind, the label (nodes) or relationship type (relationships) that
// scopes it and the indexed property key. Node lookups may also require extra
// labels of every candidate — the other labels of a multi-label seek leaf
// (rmp #2207).
//
// Every lookup reads at the snapshot [PagedSource.PagedSnapshot] returns when
// it is called; an operator calls its lookups from Init, so a seek is stable
// for its statement. The names are resolved to tokens at each lookup, so a
// plan built before a token was created still answers correctly. The methods
// of the interfaces that carry a context take it; the others
// ([PagedPropIndex.LookupAppend], [PagedPropIndex.RangeBitmap],
// [PagedPropIndex.Candidates], [PagedNumericPoint.LookupAppend]) read under one
// that is never cancelled, waiting only on page latches and page I/O.
//
// A PagedPropIndex is immutable after construction and safe for concurrent use;
// each lookup takes its own cursors from the kernel's pools.
type PagedPropIndex struct {
	src    PagedSource
	token  string
	prop   string
	extra  []string
	entity index.Entity
	// taker takes the version of each node a seek finds, which the seek has read to check
	// the index entry; nil for none. Set before the first lookup.
	taker nodeseam.Taker
}

// versionPool recycles the memory that a seek hands versions on in.
var versionPool = sync.Pool{New: func() any { return new(nodeseam.Version) }}

func init() {
	nodeseam.RegisterOperators(func(op any, t nodeseam.Taker) {
		switch o := op.(type) {
		case *PagedNodeScan:
			o.taker = t
		case *PagedPropIndex:
			o.taker = t
		case *Sort:
			o.keysOnArrival = t != nil
		case *NodeByIndexSeek:
			if p, ok := o.idx.(*PagedPropIndex); ok {
				p.taker = t
			}
		case *NodeByIndexSeekSet:
			if p, ok := o.idx.(*PagedPropIndex); ok {
				p.taker = t
			}
		case *NodeByIndexRangeScan:
			if p, ok := o.idx.(*PagedPropIndex); ok && len(o.extra) == 0 {
				p.taker = t
			}
		}
	}, func(op any, t nodeseam.Test) {
		if scan, ok := op.(*PagedNodeScan); ok {
			scan.test = &scanTesting{test: t}
		}
	})
}

// NewPagedNodeIndex returns the lookup of the node property index on
// (label, prop). extra lists labels every candidate must also carry; nil for
// none.
func NewPagedNodeIndex(src PagedSource, label, prop string, extra []string) *PagedPropIndex {
	return &PagedPropIndex{src: src, token: label, prop: prop, extra: extra, entity: index.EntityNode}
}

// NewPagedRelIndex returns the lookup of the relationship property index on
// (relType, prop).
func NewPagedRelIndex(src PagedSource, relType, prop string) *PagedPropIndex {
	return &PagedPropIndex{src: src, token: relType, prop: prop, entity: index.EntityRel}
}

// Resolve returns the registered paged index and true; false with a nil error
// when the scoping token or the property key has never been created, so no
// entity can be indexed under it; ErrPagedIndexUnavailable when both exist but
// no index registered on them may be sought at the source's snapshot (none
// registered, still populating, or made ONLINE after the snapshot started:
// store/kernel Kernel.FindIndex).
func (p *PagedPropIndex) Resolve(ctx context.Context) (*index.PropIndex, bool, error) {
	ts := p.src.PagedTokens()
	kind := record.TokenLabel
	if p.entity == index.EntityRel {
		kind = record.TokenRelType
	}
	tok, ok, err := pagedToken(ctx, ts, kind, p.token)
	if err != nil || !ok {
		return nil, false, err
	}
	key, ok, err := pagedToken(ctx, ts, record.TokenPropKey, p.prop)
	if err != nil || !ok {
		return nil, false, err
	}
	idx, found := p.src.PagedKernel().FindIndex(p.src.PagedSnapshot(), p.entity, tok, key)
	if !found {
		return nil, false, fmt.Errorf("%w: %s(%s)", ErrPagedIndexUnavailable, p.token, p.prop)
	}
	return idx, true, nil
}

// Snapshot returns the snapshot a lookup made now reads at.
func (p *PagedPropIndex) Snapshot() mvcc.Snapshot { return p.src.PagedSnapshot() }

// appendSeek appends to dst the ids a seek admits, in ascending order. eq
// selects an equality seek of v; otherwise the seek is the range [lo, hi].
func (p *PagedPropIndex) appendSeek(ctx context.Context, eq bool, v lpg.PropertyValue, lo, hi *index.Bound, dst []uint64) ([]uint64, error) {
	idx, ok, err := p.Resolve(ctx)
	if errors.Is(err, ErrPagedIndexUnavailable) {
		return p.scanSeek(ctx, newSeekMatch(eq, v, lo, hi), dst, nil)
	}
	if err != nil || !ok {
		return dst, err
	}
	k := p.src.PagedKernel()
	snap := p.src.PagedSnapshot()
	extra, err := p.extraLabels(ctx)
	if err != nil {
		return dst, err
	}
	if extra == nil && len(p.extra) > 0 {
		return dst, nil // an extra label never created is carried by no node
	}
	sc := k.IndexSeekCursor()
	defer sc.Close()
	if eq {
		sc.SeekEqual(ctx, snap, idx, v)
	} else {
		sc.SeekRange(ctx, snap, idx, lo, hi)
	}
	var nc *kernel.NodeCursor
	if len(extra) > 0 {
		nc = k.NodeCursor()
		defer nc.Close()
	}
	taker := p.taker
	if p.entity != index.EntityNode {
		taker = nil
	}
	if taker != nil {
		taker.BeginSeek()
	}
	from := len(dst)
	var ver *nodeseam.Version
	if taker != nil {
		ver, _ = versionPool.Get().(*nodeseam.Version)
		defer func() {
			*ver = nodeseam.Version{} // it aliases the cursor
			versionPool.Put(ver)
		}()
	}
	for sc.Next() {
		id := sc.ID()
		if nc != nil {
			keep, cerr := carriesLabels(ctx, nc, snap, id, extra)
			if cerr != nil {
				return dst[:from], cerr
			}
			if !keep {
				continue
			}
		}
		if taker != nil && nodeseam.SeekVersion(sc, ver) {
			taker.TakeSought(id, snap, ver)
		}
		dst = append(dst, id)
	}
	if err := sc.Err(); err != nil {
		return dst[:from], fmt.Errorf("exec: paged seek of %s(%s): %w", p.token, p.prop, err)
	}
	// Equality may span two key ranges (an INTEGER and a FLOAT class) and a
	// range is in key order: present the ids in the ascending order the
	// operators and their consumers rely on.
	slices.Sort(dst[from:])
	return dst, nil
}

// extraLabels resolves the extra labels; nil with a nil error when one has
// never been created.
func (p *PagedPropIndex) extraLabels(ctx context.Context) ([]uint32, error) {
	if len(p.extra) == 0 {
		return []uint32{}, nil
	}
	ids, all, err := pagedTokens(ctx, p.src.PagedTokens(), record.TokenLabel, p.extra, make([]uint32, 0, len(p.extra)))
	if err != nil || !all {
		return nil, err
	}
	return ids, nil
}

// carriesLabels reports whether node id exists at snap and carries every label
// of labels.
func carriesLabels(ctx context.Context, nc *kernel.NodeCursor, snap mvcc.Snapshot, id uint64, labels []uint32) (bool, error) {
	ok, err := nc.Single(ctx, snap, id)
	if err != nil {
		return false, fmt.Errorf("exec: paged label recheck of node %d: %w", id, err)
	}
	if !ok {
		return false, nil
	}
	const few = 12 // up to here one test for each label costs less than the list of the node
	if len(labels) > few {
		// One read of the list for each label took time with the product of the two (rmp #4131).
		have, herr := nc.Labels(make([]uint32, 0, nc.LabelCount()))
		if herr != nil {
			return false, fmt.Errorf("exec: paged label recheck of node %d: %w", id, herr)
		}
		return !slices.ContainsFunc(labels, func(l uint32) bool {
			_, has := slices.BinarySearch(have, l)
			return !has
		}), nil
	}
	for _, l := range labels {
		has, herr := nc.HasLabel(l)
		if herr != nil {
			return false, fmt.Errorf("exec: paged label recheck of node %d: %w", id, herr)
		}
		if !has {
			return false, nil
		}
	}
	return true, nil
}

// seekValue converts an expression value to the stored property form a seek
// compares against; ok is false for NULL (which equals nothing) and for a value
// no property can hold.
func seekValue(v expr.Value) (lpg.PropertyValue, bool) {
	if v == nil || v.Kind() == expr.KindNull {
		return lpg.PropertyValue{}, false
	}
	pv, err := exprValueToProperty(v)
	if err != nil {
		return lpg.PropertyValue{}, false
	}
	return pv, true
}

// LookupAppend implements [HashLookup]: the ids whose value equals value under
// openCypher equality, ascending, at the statement context.
func (p *PagedPropIndex) LookupAppend(value expr.Value, dst []uint64) ([]uint64, error) {
	return p.LookupAppendContext(context.Background(), value, dst)
}

// LookupAppendContext is [PagedPropIndex.LookupAppend] under ctx.
func (p *PagedPropIndex) LookupAppendContext(ctx context.Context, value expr.Value, dst []uint64) ([]uint64, error) {
	pv, ok := seekValue(value)
	if !ok {
		return dst, nil
	}
	out, err := p.appendSeek(ctx, true, pv, nil, nil, dst)
	if errors.Is(err, index.ErrUnsupportedSeek) {
		return p.scanSeek(ctx, newSeekMatch(true, pv, nil, nil), dst, nil)
	}
	return out, err
}

// rangeBound converts an inclusive expression bound to an index bound; nil is
// unbounded.
func rangeBound(v expr.Value) (*index.Bound, bool) {
	if v == nil || v.Kind() == expr.KindNull {
		return nil, true
	}
	pv, ok := seekValue(v)
	if !ok {
		return nil, false
	}
	return &index.Bound{Value: pv}, true
}

// RangeBitmap implements the range lookup of [NodeByIndexRangeScan]: the ids
// whose value lies in the inclusive [lo, hi] (nil: unbounded). A read failure is
// recorded on the source and yields an empty bitmap; the operator calls
// [PagedPropIndex.RangeBitmapContext], which returns it instead.
func (p *PagedPropIndex) RangeBitmap(lo, hi expr.Value) *roaring64.Bitmap {
	bm, err := p.RangeBitmapContext(context.Background(), lo, hi)
	if err != nil {
		p.src.PagedReadFailed(err)
		return roaring64.New()
	}
	return bm
}

// RangeBitmapContext is [PagedPropIndex.RangeBitmap] under ctx, returning the
// read failure.
func (p *PagedPropIndex) RangeBitmapContext(ctx context.Context, lo, hi expr.Value) (*roaring64.Bitmap, error) {
	lb, okLo := rangeBound(lo)
	hb, okHi := rangeBound(hi)
	bm := roaring64.New()
	if !okLo || !okHi {
		return bm, nil // a bound no property can hold admits nothing
	}
	ids, err := p.appendSeek(ctx, false, lpg.PropertyValue{}, lb, hb, nil)
	if err != nil {
		return nil, err
	}
	bm.AddMany(ids)
	return bm, nil
}

// SeekRangeAppend appends the ids whose value lies between lo and hi (exact
// open or closed ends; nil: unbounded), ascending.
func (p *PagedPropIndex) SeekRangeAppend(ctx context.Context, lo, hi *index.Bound, dst []uint64) ([]uint64, error) {
	return p.appendSeek(ctx, false, lpg.PropertyValue{}, lo, hi, dst)
}

// CountRange returns an upper bound of the number of entities between lo and hi at the
// current snapshot, stopping past budget; see index.PropIndex.CountRangeBound. It serves
// the choice of a plan, never an answer. One closed bound given as both lo and hi counts the
// values equal to it, of any kind an equality seek serves. A missing token
// counts zero; an index not usable at the snapshot reports an inexact count
// and no error.
func (p *PagedPropIndex) CountRange(ctx context.Context, lo, hi *index.Bound, budget uint64) (uint64, bool, error) {
	idx, ok, err := p.Resolve(ctx)
	if errors.Is(err, ErrPagedIndexUnavailable) {
		// Not usable at this snapshot: no count is known, so the cost gates
		// keep the scan plan.
		return 0, false, nil
	}
	if err != nil || !ok {
		return 0, err == nil, err
	}
	return idx.CountRangeBound(ctx, lo, hi, p.src.PagedSnapshot(), budget)
}

// Candidates implements [MergeIndexProbe] for a node index: the ids whose value
// equals v at the transaction's current snapshot, which sees its own earlier
// writes (index entries are written with the records, D9a) — a complete
// candidate set, so ok is true. A value the index cannot seek
// ([index.ErrUnsupportedSeek]: a list holding numbers, DateTime or Time) declines (ok false), which
// leaves MERGE on its label walk (rmp #3779). A read failure is recorded on the
// source and declines too.
func (p *PagedPropIndex) Candidates(v lpg.PropertyValue, dst []uint64) ([]uint64, bool) {
	out, err := p.appendSeek(context.Background(), true, v, nil, nil, dst)
	if errors.Is(err, index.ErrUnsupportedSeek) {
		return dst, false
	}
	if err != nil {
		p.src.PagedReadFailed(err)
		return dst, false
	}
	return out, true
}

// PagedNumericPoint is the [NumericPointLookup] of a paged node index: the ids
// whose value equals a float64 key under openCypher numeric equality.
//
// It is immutable and safe for concurrent use.
type PagedNumericPoint struct{ idx *PagedPropIndex }

// NumericPoint returns the numeric point lookup of p.
func (p *PagedPropIndex) NumericPoint() PagedNumericPoint { return PagedNumericPoint{idx: p} }

// LookupAppend implements [NumericPointLookup]. A read failure is recorded on
// the source and yields no id; [IndexNestedLoopJoin] calls
// [PagedNumericPoint.LookupAppendContext], which returns it instead.
func (n PagedNumericPoint) LookupAppend(value float64, dst []uint64) []uint64 {
	out, err := n.LookupAppendContext(context.Background(), value, dst)
	if err != nil {
		n.idx.src.PagedReadFailed(err)
		return dst
	}
	return out
}

// LookupAppendContext is [PagedNumericPoint.LookupAppend] under ctx, returning
// the read failure.
func (n PagedNumericPoint) LookupAppendContext(ctx context.Context, value float64, dst []uint64) ([]uint64, error) {
	return n.idx.appendSeek(ctx, true, lpg.Float64Value(value), nil, nil, dst)
}

// lookupValue is [PagedNumericPoint.LookupAppendContext] for a key of any kind: the ids
// whose value equals key under openCypher equality.
func (n PagedNumericPoint) lookupValue(ctx context.Context, key expr.Value, dst []uint64) ([]uint64, error) {
	return n.idx.LookupAppendContext(ctx, key, dst)
}

// RelHitsEqual returns the relationships of a relationship property index whose
// value equals v, with their stored endpoints, at the current snapshot.
func (p *PagedPropIndex) RelHitsEqual(ctx context.Context, v lpg.PropertyValue) ([]RelIndexHit, error) {
	return p.relHits(ctx, true, v, nil, nil)
}

// RelHitsRange returns the relationships of a relationship property index whose
// value lies between lo and hi (exact ends; nil: unbounded).
func (p *PagedPropIndex) RelHitsRange(ctx context.Context, lo, hi *index.Bound) ([]RelIndexHit, error) {
	return p.relHits(ctx, false, lpg.PropertyValue{}, lo, hi)
}

// relHits runs one relationship property seek.
func (p *PagedPropIndex) relHits(ctx context.Context, eq bool, v lpg.PropertyValue, lo, hi *index.Bound) ([]RelIndexHit, error) {
	idx, ok, err := p.Resolve(ctx)
	if errors.Is(err, ErrPagedIndexUnavailable) {
		var hits []RelIndexHit
		if _, serr := p.scanSeek(ctx, newSeekMatch(eq, v, lo, hi), nil, &hits); serr != nil {
			return nil, serr
		}
		return hits, nil
	}
	if err != nil || !ok {
		return nil, err
	}
	snap := p.src.PagedSnapshot()
	var rc index.RelCursor
	defer rc.Close()
	if eq {
		err = rc.SeekEqual(ctx, idx, v, snap)
	} else {
		err = rc.SeekRange(ctx, idx, lo, hi, snap)
	}
	if eq && errors.Is(err, index.ErrUnsupportedSeek) {
		var hits []RelIndexHit
		_, err = p.scanSeek(ctx, newSeekMatch(true, v, nil, nil), nil, &hits)
		return hits, err
	}
	if err != nil {
		return nil, fmt.Errorf("exec: paged relationship seek of %s(%s): %w", p.token, p.prop, err)
	}
	var hits []RelIndexHit
	for rc.Next() {
		h := rc.Hit()
		hits = append(hits, RelIndexHit{Handle: h.ID, Start: graph.NodeID(h.Start), End: graph.NodeID(h.End)})
	}
	if err := rc.Err(); err != nil {
		return nil, fmt.Errorf("exec: paged relationship seek of %s(%s): %w", p.token, p.prop, err)
	}
	return hits, nil
}

// PagedRelTypeHits returns every relationship of type relType visible at src's
// current snapshot, with its stored endpoints, from the relationship-type token
// index (the LOOKUP index): every candidate is rechecked (D9a) and its
// endpoints read from the relationship record (D6b).
func PagedRelTypeHits(ctx context.Context, src PagedSource, relType string) ([]RelIndexHit, error) {
	tok, ok, err := pagedToken(ctx, src.PagedTokens(), record.TokenRelType, relType)
	if err != nil || !ok {
		return nil, err
	}
	k := src.PagedKernel()
	snap := src.PagedSnapshot()
	lc := k.LabelScanCursor()
	defer lc.Close()
	rc := k.RelCursor()
	defer rc.Close()
	lc.InitRelType(ctx, snap, tok, 0, 0)
	var hits []RelIndexHit
	for lc.Next() {
		id := lc.ID()
		found, serr := rc.Single(ctx, snap, id)
		if serr != nil {
			return nil, fmt.Errorf("exec: paged relationship-type scan of %s: %w", relType, serr)
		}
		if !found {
			continue
		}
		hits = append(hits, RelIndexHit{Handle: id, Start: graph.NodeID(rc.Source()), End: graph.NodeID(rc.Target())})
	}
	if err := lc.Err(); err != nil {
		return nil, fmt.Errorf("exec: paged relationship-type scan of %s: %w", relType, err)
	}
	return hits, nil
}

// hashLookupContext is the cancellable, fallible form of [HashLookup] a lookup
// may offer; [NodeByIndexSeek] and [NodeByIndexSeekSet] prefer it.
type hashLookupContext interface {
	LookupAppendContext(ctx context.Context, value expr.Value, dst []uint64) ([]uint64, error)
}

// rangeLookupContext is the fallible form of the range lookup a
// [NodeByIndexRangeScan] prefers when its index offers it.
type rangeLookupContext interface {
	RangeBitmapContext(ctx context.Context, lo, hi expr.Value) (*roaring64.Bitmap, error)
}

// numericPointLookupContext is the fallible form of [NumericPointLookup] an
// [IndexNestedLoopJoin] prefers when its index offers it.
type numericPointLookupContext interface {
	LookupAppendContext(ctx context.Context, value float64, dst []uint64) ([]uint64, error)
}

// lookupAppend runs idx's lookup under ctx when it offers the fallible form.
func lookupAppend(ctx context.Context, idx HashLookup, value expr.Value, dst []uint64) ([]uint64, error) {
	if c, ok := idx.(hashLookupContext); ok {
		return c.LookupAppendContext(ctx, value, dst)
	}
	return idx.LookupAppend(value, dst)
}

// rangeBitmap runs idx's range lookup under ctx when it offers the fallible
// form.
func rangeBitmap(ctx context.Context, idx rangeLookup, lo, hi expr.Value) (*roaring64.Bitmap, error) {
	if c, ok := idx.(rangeLookupContext); ok {
		return c.RangeBitmapContext(ctx, lo, hi)
	}
	return idx.RangeBitmap(lo, hi), nil
}

// seekMatch is the predicate of one seek, evaluated on a value read from the
// store by [PagedPropIndex.scanSeek]: openCypher equality with target, or the
// range between lo and hi under openCypher ordering (a bound of another type
// class admits nothing, as the comparison is null). It is a plain value.
type seekMatch struct {
	eq     bool
	target expr.Value
	lo, hi expr.Value
	loExcl bool
	hiExcl bool
	// none reports a seek no value can satisfy (a value or bound with no
	// expression form).
	none bool
}

// newSeekMatch returns the predicate of an equality seek of v (eq) or of the
// range [lo, hi].
func newSeekMatch(eq bool, v lpg.PropertyValue, lo, hi *index.Bound) seekMatch {
	m := seekMatch{eq: eq}
	if eq {
		t, ok := lpgPropToExprBinding(v)
		m.target, m.none = t, !ok
		return m
	}
	if lo != nil {
		b, ok := lpgPropToExprBinding(lo.Value)
		m.lo, m.loExcl, m.none = b, lo.Exclusive, m.none || !ok
	}
	if hi != nil {
		b, ok := lpgPropToExprBinding(hi.Value)
		m.hi, m.hiExcl, m.none = b, hi.Exclusive, m.none || !ok
	}
	return m
}

// sameOrderClass reports whether a and b are ordered against each other by
// openCypher's comparison operators: two numbers, or two values of one kind.
func sameOrderClass(a, b expr.Value) bool {
	ka, kb := a.Kind(), b.Kind()
	num := func(k expr.Kind) bool { return k == expr.KindInteger || k == expr.KindFloat }
	return ka == kb || (num(ka) && num(kb))
}

// matches reports whether stored value pv satisfies the seek.
func (m *seekMatch) matches(pv lpg.PropertyValue) bool {
	if m.none {
		return false
	}
	v, ok := lpgPropToExprBinding(pv)
	if !ok || v.Kind() == expr.KindNull {
		return false
	}
	if m.eq {
		return expr.IsTruthy(v.Equal(m.target))
	}
	if m.lo != nil {
		if !sameOrderClass(v, m.lo) {
			return false
		}
		if c := expr.Compare(v, m.lo); c < 0 || (c == 0 && m.loExcl) {
			return false
		}
	}
	if m.hi != nil {
		if !sameOrderClass(v, m.hi) {
			return false
		}
		if c := expr.Compare(v, m.hi); c > 0 || (c == 0 && m.hiExcl) {
			return false
		}
	}
	return true
}

// scanSeek answers a seek of p without its index: a scan of the scoping
// label's (nodes) or relationship type's (relationships) token index at the
// current snapshot, every candidate rechecked — it exists, carries the token
// and the extra labels — and its value of the property compared by m. Node
// ids are appended to dst in ascending order; relationship hits are appended
// to *hits (dst is then unused). It reads every entity of the token: the cost
// of the scan the index would have avoided.
func (p *PagedPropIndex) scanSeek(ctx context.Context, m seekMatch, dst []uint64, hits *[]RelIndexHit) ([]uint64, error) {
	ts := p.src.PagedTokens()
	kind := record.TokenLabel
	if p.entity == index.EntityRel {
		kind = record.TokenRelType
	}
	tok, ok, err := pagedToken(ctx, ts, kind, p.token)
	if err != nil || !ok {
		return dst, err
	}
	key, ok, err := pagedToken(ctx, ts, record.TokenPropKey, p.prop)
	if err != nil || !ok {
		return dst, err
	}
	k := p.src.PagedKernel()
	snap := p.src.PagedSnapshot()
	lc := k.LabelScanCursor()
	defer lc.Close()
	pc := k.PropertyCursor()
	defer pc.Close()
	// value reads the property of the entity pc was positioned on and reports
	// whether it satisfies m.
	value := func(id uint64) (bool, error) {
		found, ferr := pc.Find(key)
		if ferr != nil || !found {
			return false, ferr
		}
		pv, verr := pc.Value()
		if verr != nil {
			return false, fmt.Errorf("exec: paged property %s of entity %d: %w", p.prop, id, verr)
		}
		return m.matches(pv), nil
	}
	from := len(dst)
	if p.entity == index.EntityRel {
		rc := k.RelCursor()
		defer rc.Close()
		lc.InitRelType(ctx, snap, tok, 0, 0)
		for lc.Next() {
			id := lc.ID()
			found, serr := rc.Single(ctx, snap, id)
			if serr != nil {
				return dst, fmt.Errorf("exec: paged scan of %s(%s): %w", p.token, p.prop, serr)
			}
			if !found || rc.Type() != tok {
				continue
			}
			if perr := rc.Properties(pc); perr != nil {
				return dst, fmt.Errorf("exec: paged scan of %s(%s): %w", p.token, p.prop, perr)
			}
			keep, verr := value(id)
			if verr != nil {
				return dst, verr
			}
			if keep {
				*hits = append(*hits, RelIndexHit{Handle: id, Start: graph.NodeID(rc.Source()), End: graph.NodeID(rc.Target())})
			}
		}
		if err := lc.Err(); err != nil {
			return dst, fmt.Errorf("exec: paged scan of %s(%s): %w", p.token, p.prop, err)
		}
		return dst, nil
	}
	extra, err := p.extraLabels(ctx)
	if err != nil {
		return dst, err
	}
	if extra == nil && len(p.extra) > 0 {
		return dst, nil // an extra label never created is carried by no node
	}
	labels := make([]uint32, 0, len(extra)+1)
	labels = append(labels, tok)
	labels = append(labels, extra...)
	nc := k.NodeCursor()
	defer nc.Close()
	lc.InitLabel(ctx, snap, tok, 0, 0)
	for lc.Next() {
		id := lc.ID()
		keep, cerr := carriesLabels(ctx, nc, snap, id, labels)
		if cerr != nil {
			return dst[:from], cerr
		}
		if !keep {
			continue
		}
		if perr := nc.Properties(pc); perr != nil {
			return dst[:from], fmt.Errorf("exec: paged scan of %s(%s): %w", p.token, p.prop, perr)
		}
		if keep, err = value(id); err != nil {
			return dst[:from], err
		}
		if keep {
			dst = append(dst, id)
		}
	}
	if err := lc.Err(); err != nil {
		return dst[:from], fmt.Errorf("exec: paged scan of %s(%s): %w", p.token, p.prop, err)
	}
	slices.Sort(dst[from:])
	return dst, nil
}
