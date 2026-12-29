package query

// store.go — the store-backed engine (sprint 382 task 3459; D2b, D16a).
//
// [StoreEngine] answers MATCH patterns against a paged store
// (graph/lpg/paged), the engine behind every lpg.Graph. A
// [StorePattern] pins one read snapshot when it is opened, so every step of
// the pattern reads the same committed state; it reads that snapshot only
// through store/kernel cursors:
//
//   - the seed of the first [StorePattern.Vertex] call comes from the label
//     token index (kernel.LabelScanCursor) when the call constrains a label,
//     else from a node scan (kernel.NodeCursor);
//   - a WithProperty or WithRange predicate whose (label, property) pair has a
//     registered property index is narrowed by an index seek
//     (kernel.IndexSeekCursor) intersected into the working set; the seek is
//     attempted only for the value kinds whose index order and equality agree
//     with this package's (STRING, BOOLEAN, INTEGER, FLOAT; non-NaN);
//   - every predicate is then rechecked per node against the snapshot's node
//     version (labels through kernel.NodeCursor, properties through
//     kernel.PropertyCursor), with this package's comparators
//     ([equalValue], [valueInRange]), so the answer never depends on whether an
//     index exists;
//   - [StorePattern.Out] expands through kernel.RelTraversalCursor.

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// storeCheckEvery is the number of nodes a store pattern step reads between
// two checks of its context.
const storeCheckEvery = 4096

var (
	// ErrUnsupportedPredicate reports a [Predicate] a [StorePattern] cannot
	// evaluate: one not built by [WithLabel], [WithProperty] or [WithRange],
	// whose semantics the pattern cannot evaluate against its snapshot.
	ErrUnsupportedPredicate = errors.New("query: predicate cannot be evaluated against a paged store")
	// ErrUnorderedBound reports a [WithRange] with a bound of a kind that has no order, so
	// that no value could match.
	ErrUnorderedBound = errors.New("query: range bound of a kind without an order")
	// ErrPatternClosed reports a step of a [StorePattern] after Close.
	ErrPatternClosed = errors.New("query: pattern closed")
)

// StoreEngine runs MATCH patterns against a paged store.
//
// A StoreEngine holds only the store and is safe for concurrent use by any
// number of goroutines; each [StorePattern] it opens is owned by one
// goroutine.
type StoreEngine[N comparable, W any] struct {
	g *paged.Graph[N, W]
}

// NewStore returns a StoreEngine over the paged store g.
func NewStore[N comparable, W any](g *paged.Graph[N, W]) *StoreEngine[N, W] {
	return &StoreEngine[N, W]{g: g}
}

// Match opens a new MATCH expression at the store's newest committed state:
// the snapshot is pinned until [StorePattern.Close], which the caller must
// call. The pattern starts empty and its first [StorePattern.Vertex] call
// seeds it.
func (e *StoreEngine[N, W]) Match(ctx context.Context) (*StorePattern[N, W], error) {
	v, err := e.g.View(ctx)
	if err != nil {
		return nil, err
	}
	rv, ok := v.(*paged.ReadView[N, W])
	if !ok {
		v.Close()
		return nil, fmt.Errorf("query: unexpected view type %T", v)
	}
	return &StorePattern[N, W]{
		g:    e.g,
		view: rv,
		snap: rv.Snapshot(),
		k:    e.g.Kernel(),
	}, nil
}

// StorePattern is a MATCH expression over one snapshot of a paged store. Its
// working set — node ids, held as a compressed bitmap — is mutated in place by
// each builder call. A failed read latches the pattern's error: later steps
// do nothing, and [StorePattern.Err], [StorePattern.Cardinality] and
// [StorePattern.Collect] report it.
//
// A StorePattern is owned by one goroutine and is not safe for concurrent
// use. Its memory is the working set plus a fixed set of pooled cursors.
type StorePattern[N comparable, W any] struct {
	g    *paged.Graph[N, W]
	view *paged.ReadView[N, W]
	snap mvcc.Snapshot
	k    *kernel.Kernel

	node *kernel.NodeCursor
	prop *kernel.PropertyCursor
	trav *kernel.RelTraversalCursor

	bm  *roaring64.Bitmap
	err error
}

// Err returns the error latched by a step of the pattern, or nil.
func (p *StorePattern[N, W]) Err() error { return p.err }

// Close releases the pattern's cursors and its snapshot. It is idempotent.
func (p *StorePattern[N, W]) Close() {
	if p.view == nil {
		return
	}
	if p.node != nil {
		p.node.Close()
	}
	if p.prop != nil {
		p.prop.Close()
	}
	if p.trav != nil {
		p.trav.Close()
	}
	p.node, p.prop, p.trav = nil, nil, nil
	p.view.Close()
	p.view = nil
	if p.err == nil {
		p.err = ErrPatternClosed
	}
}

// fail latches err as the pattern's error; the first error wins.
func (p *StorePattern[N, W]) fail(err error) {
	if p.err == nil && err != nil {
		p.err = storeerr.Map(err)
	}
}

// storePred is one predicate resolved against the store's tokens.
type storePred struct {
	lo, hi lpg.PropertyValue // range bounds; lo is the expected value of an equality
	kind   uint8             // predLabel, predEqual or predRange
	token  uint32            // label or property-key token
	absent bool              // the token does not exist: nothing matches
}

const (
	predLabel uint8 = iota
	predEqual
	predRange
)

// resolve maps preds to their store form.
func (p *StorePattern[N, W]) resolve(ctx context.Context, preds []Predicate[N, W]) ([]storePred, error) {
	tokens := p.g.Tokens()
	out := make([]storePred, 0, len(preds))
	for _, pr := range preds {
		var (
			sp   storePred
			kind record.TokenKind
			name string
		)
		switch pred := pr.(type) {
		case withLabel[N, W]:
			sp.kind, kind, name = predLabel, record.TokenLabel, pred.name
		case withProperty[N, W]:
			sp.kind, kind, name, sp.lo = predEqual, record.TokenPropKey, pred.key, pred.expected
		case withRange[N, W]:
			for _, b := range []lpg.PropertyValue{pred.lo, pred.hi} {
				if !ordered(b) {
					return nil, fmt.Errorf("%w: property %q", ErrUnorderedBound, pred.key)
				}
			}
			sp.kind, kind, name, sp.lo, sp.hi = predRange, record.TokenPropKey, pred.key, pred.lo, pred.hi
		default:
			return nil, fmt.Errorf("%w: %T", ErrUnsupportedPredicate, pr)
		}
		id, ok, err := tokens.Lookup(ctx, kind, name)
		if err != nil {
			return nil, err
		}
		sp.token, sp.absent = id, !ok
		out = append(out, sp)
	}
	return out, nil
}

// Vertex constrains the working set by the conjunction of preds. The first
// call seeds the working set — from the label token index when preds holds a
// [WithLabel], else from every node — and later calls filter it.
func (p *StorePattern[N, W]) Vertex(ctx context.Context, preds ...Predicate[N, W]) *StorePattern[N, W] {
	if p.err != nil {
		return p
	}
	sps, err := p.resolve(ctx, preds)
	if err != nil {
		p.fail(err)
		return p
	}
	for _, sp := range sps {
		if sp.absent {
			// A label or property key that was never created matches nothing.
			p.bm = roaring64.New()
			return p
		}
	}
	if p.bm == nil {
		if p.bm, err = p.seed(ctx, sps); err != nil {
			p.fail(err)
			return p
		}
	}
	if err := p.seek(ctx, sps); err != nil {
		p.fail(err)
		return p
	}
	if p.bm, err = p.filter(ctx, sps); err != nil {
		p.fail(err)
	}
	return p
}

// seed returns the initial working set: the nodes of the first label
// predicate from the token index, else every node.
func (p *StorePattern[N, W]) seed(ctx context.Context, sps []storePred) (*roaring64.Bitmap, error) {
	bm := roaring64.New()
	buf := make([]uint64, 0, seedChunkSize)
	add := func(id uint64) {
		buf = append(buf, id)
		if len(buf) == seedChunkSize {
			bm.AddMany(buf)
			buf = buf[:0]
		}
	}
	for _, sp := range sps {
		if sp.kind == predLabel {
			if err := p.seedLabel(ctx, sp.token, add); err != nil {
				return nil, err
			}
			bm.AddMany(buf)
			return bm, nil
		}
	}
	cur := p.nodeCursor()
	cur.Scan(ctx, p.snap, 0, 0)
	for n := 0; cur.Next(); n++ {
		if n%storeCheckEvery == storeCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		add(cur.ID())
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	bm.AddMany(buf)
	return bm, nil
}

// seedLabel calls add with every node carrying label at the snapshot, from
// the label token index.
func (p *StorePattern[N, W]) seedLabel(ctx context.Context, label uint32, add func(uint64)) error {
	cur := p.k.LabelScanCursor()
	defer cur.Close()
	cur.InitLabel(ctx, p.snap, label, 0, 0)
	for n := 0; cur.Next(); n++ {
		if n%storeCheckEvery == storeCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		add(cur.ID())
	}
	return cur.Err()
}

// seek narrows the working set by a property-index seek for every property
// predicate a registered index of one of the call's labels covers. A seek
// only narrows: [StorePattern.filter] rechecks every predicate afterwards.
func (p *StorePattern[N, W]) seek(ctx context.Context, sps []storePred) error {
	for _, sp := range sps {
		if sp.kind == predLabel || !seekable(sp) {
			continue
		}
		for _, lab := range sps {
			if lab.kind != predLabel {
				continue
			}
			idx, ok := p.k.FindIndex(p.snap, index.EntityNode, lab.token, sp.token)
			if !ok {
				continue
			}
			hits, done, err := p.seekIndex(ctx, idx, sp)
			if err != nil {
				return err
			}
			if done {
				p.bm.And(hits)
				break
			}
		}
	}
	return nil
}

// seekable reports whether an index seek for sp returns a superset of the
// nodes the per-node comparison accepts: only for value kinds whose index
// equality and order are exactly this package's.
func seekable(sp storePred) bool {
	switch sp.kind {
	case predEqual:
		return seekableValue(sp.lo)
	case predRange:
		if !seekableValue(sp.lo) || !seekableValue(sp.hi) {
			return false
		}
		lk, hk := sp.lo.Kind(), sp.hi.Kind()
		return (isNumericKind(lk) && isNumericKind(hk)) || (lk == lpg.PropString && hk == lpg.PropString)
	}
	return false
}

// seekableValue reports whether v is of a kind an index seek serves exactly.
func seekableValue(v lpg.PropertyValue) bool {
	switch v.Kind() {
	case lpg.PropString, lpg.PropBool, lpg.PropInt64:
		return true
	case lpg.PropFloat64:
		f, _ := v.Float64()
		return !math.IsNaN(f)
	}
	return false
}

// seekIndex runs sp's seek on idx and returns the ids it admits. done is
// false when the index cannot answer the seek (index.ErrUnsupportedSeek):
// the per-node comparison then decides alone.
func (p *StorePattern[N, W]) seekIndex(ctx context.Context, idx *index.PropIndex, sp storePred) (hits *roaring64.Bitmap, done bool, err error) {
	cur := p.k.IndexSeekCursor()
	defer cur.Close()
	if sp.kind == predEqual {
		cur.SeekEqual(ctx, p.snap, idx, sp.lo)
	} else {
		cur.SeekRange(ctx, p.snap, idx, &index.Bound{Value: sp.lo}, &index.Bound{Value: sp.hi})
	}
	hits = roaring64.New()
	for n := 0; cur.Next(); n++ {
		if n%storeCheckEvery == storeCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		hits.Add(cur.ID())
	}
	if err := cur.Err(); err != nil {
		if errors.Is(err, index.ErrUnsupportedSeek) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return hits, true, nil
}

// filter returns the ids of the working set whose snapshot version satisfies
// every predicate.
func (p *StorePattern[N, W]) filter(ctx context.Context, sps []storePred) (*roaring64.Bitmap, error) {
	if len(sps) == 0 {
		return p.bm, nil
	}
	hasProps := false
	for _, sp := range sps {
		hasProps = hasProps || sp.kind != predLabel
	}
	nc := p.nodeCursor()
	var pc *kernel.PropertyCursor
	if hasProps {
		pc = p.propCursor()
	}
	out := roaring64.New()
	it := p.bm.Iterator()
	for n := 0; it.HasNext(); n++ {
		if n%storeCheckEvery == storeCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		id := it.Next()
		found, err := nc.Single(ctx, p.snap, id)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if hasProps {
			if err := nc.Properties(pc); err != nil {
				return nil, err
			}
		}
		keep, err := matchAll(nc, pc, sps)
		if err != nil {
			return nil, err
		}
		if keep {
			out.Add(id)
		}
	}
	return out, nil
}

// matchAll reports whether the node nc is positioned on, with its properties
// in pc, satisfies every predicate in sps.
func matchAll(nc *kernel.NodeCursor, pc *kernel.PropertyCursor, sps []storePred) (bool, error) {
	for _, sp := range sps {
		if sp.kind == predLabel {
			has, err := nc.HasLabel(sp.token)
			if err != nil || !has {
				return false, err
			}
			continue
		}
		found, err := pc.Find(sp.token)
		if err != nil || !found {
			return false, err
		}
		v, err := pc.Value()
		if err != nil {
			return false, err
		}
		if sp.kind == predEqual {
			if !propeq.Equal(v, sp.lo) {
				return false, nil
			}
		} else if !valueInRange(v, sp.lo, sp.hi) {
			return false, nil
		}
	}
	return true, nil
}

// Out expands the working set to the out-neighbours of every node in it, at
// the pattern's snapshot.
func (p *StorePattern[N, W]) Out(ctx context.Context) *StorePattern[N, W] {
	if p.err != nil {
		return p
	}
	if p.bm == nil {
		p.bm = roaring64.New()
		return p
	}
	if p.trav == nil {
		p.trav = p.k.RelTraversalCursor()
	}
	next := roaring64.New()
	it := p.bm.Iterator()
	for n := 0; it.HasNext(); n++ {
		if n%storeCheckEvery == storeCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				p.fail(err)
				return p
			}
		}
		p.trav.Init(ctx, p.snap, it.Next(), record.Outgoing, nil)
		for p.trav.Next() {
			next.Add(p.trav.Target())
		}
		if err := p.trav.Err(); err != nil {
			p.fail(err)
			return p
		}
	}
	p.bm = next
	return p
}

// Cardinality returns the size of the working set, or the pattern's error.
func (p *StorePattern[N, W]) Cardinality() (uint64, error) {
	if p.err != nil {
		return 0, p.err
	}
	if p.bm == nil {
		return 0, nil
	}
	return p.bm.GetCardinality(), nil
}

// Collect returns the user keys of the nodes in the working set, in node-id
// order, or the pattern's error. A node without a user key has no N value
// and is not returned.
func (p *StorePattern[N, W]) Collect(ctx context.Context) ([]N, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.bm == nil {
		return nil, nil
	}
	keys := p.g.UserKeys()
	out := make([]N, 0, p.bm.GetCardinality())
	it := p.bm.Iterator()
	for n := 0; it.HasNext(); n++ {
		if n%storeCheckEvery == storeCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		key, ok, err := keys.KeyOf(ctx, it.Next())
		if err != nil {
			return nil, storeerr.Map(err)
		}
		if ok {
			out = append(out, key)
		}
	}
	return out, nil
}

// NodeIDs returns an iterator over the node ids of the working set, in
// ascending order. It reads the set when it is ranged over: a sequence kept over
// a later step of the pattern yields the ids that step left. It yields nothing
// once the pattern has failed; check [StorePattern.Err].
func (p *StorePattern[N, W]) NodeIDs() iter.Seq[uint64] {
	return func(yield func(uint64) bool) {
		if p.err != nil || p.bm == nil {
			return
		}
		it := p.bm.Iterator()
		for it.HasNext() {
			if !yield(it.Next()) {
				return
			}
		}
	}
}

func (p *StorePattern[N, W]) nodeCursor() *kernel.NodeCursor {
	if p.node == nil {
		p.node = p.k.NodeCursor()
	}
	return p.node
}

func (p *StorePattern[N, W]) propCursor() *kernel.PropertyCursor {
	if p.prop == nil {
		p.prop = p.k.PropertyCursor()
	}
	return p.prop
}
