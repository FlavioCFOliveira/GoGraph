package cypher

// node_prop_prefetch.go — reading the properties an expression reads off a
// lazy node in one snapshot call (rmp #3336).
//
// A lazy node ([expr.LazyNodeValue]) answers each `n.k` the evaluator asks for
// with its own storage read: a property-shard read lock, a map lookup of the
// node, a search of its property bag, and for a Date a conversion through
// time.Time. A filter `c.signingDate >= $from AND c.signingDate <= $to` paid
// that twice per row for one key, and a projection reading three keys three
// times; on the Portal BASE catalogue those reads were 10.2 % of all CPU at 8
// workers and 30–48 % of Q083, Q026, Q009, Q062 and Q065.
//
// When the scalar-use analysis finds a property read of a variable
// ([nodeScalarUse.prefetchKeys]), the lazy node drawn from a pooled arena is
// backed by a [nodePropPrefetch] instead of the shared resolver. For two or
// more reads it reads every key the expression can read in one
// [lpg.ReadView.NodePropertyScalarsByID] call — one lock, one lookup, one bag
// header — and converts each value at most once per row. The call goes through
// internal/scalarseam with a memo the slot keeps from row to row, so the keys'
// interned ids are resolved once per read view and a wide bag's records are
// found at their memoised index positions (rmp #3342).
//
// For one read of one key it reads that key through the single-key form of the
// same memo (rmp #3346), and only when the expression asks for it: a read
// behind a short-circuited conjunct or an untaken CASE branch is not made, as
// the shared resolver would not make it.
//
// # Why the answers are the ones the lazy reads gave
//
// The batch is read through the same pinned view, at the same instant, as the
// lazy reads it replaces, and each of its values is the one
// [lpg.ReadView.NodePropertyScalarByID] returns for that key (the lpg tests pin
// the batch against the single reads). A scalar is converted to the runtime
// value [lpgPropToExpr] makes of the same stored value; a kind the scalar form
// reports by kind only (a list, a non-Date temporal, a point, bytes) is read
// again through the shared resolver, exactly as before. A key the analysis did
// not record, an id other than the node's, and every label test go to the
// shared resolver unchanged.
//
// # Concurrency
//
// A nodePropPrefetch lives in a slot of a [pooledRowCtx] arena and shares its
// ownership: one goroutine, for one row. It is mutable (filled per row, its
// conversions memoised) and must never be reached from another goroutine or
// after the unit is released — the guarantee the arena gives every borrowed
// lazy node.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalprop"
)

// lazyNodeSlot is one slot of a [pooledRowCtx]'s lazy-node arena: the lazy node
// handed to the row and the batch that may back it.
type lazyNodeSlot struct {
	node expr.LazyNodeValue
	pre  nodePropPrefetch
}

// nodePropPrefetch is the per-row [expr.NodeResolver] of a lazy node whose
// properties were read in one batch; see the file comment. Not safe for
// concurrent use.
type nodePropPrefetch struct {
	g       *lpg.ReadView[string, float64]
	keys    []string // the use's prefetchKeys: shared and read-only
	vals    []lpg.PropertyScalar
	present []bool
	conv    []expr.Value // the converted value of vals[i], nil until asked for
	id      uint64
	// hint memoises, from row to row, the keys' interned ids and their
	// positions in a wide bag's offset index (rmp #3342). It is bound to the
	// read view and the key list it was built for; graph/lpg resets it when
	// either changes.
	hint scalarseam.Hint
	// The batch of one key (rmp #3346) is held inline rather than in vals,
	// present and conv, whose bookkeeping cost more per row than the read
	// itself on a narrow bag: one and onePresent hold the read once filled is
	// set, oneConv its conversion, nil until asked for. It is read on first
	// use; a wider batch is read by fill.
	one        lpg.PropertyScalar
	oneConv    expr.Value
	onePresent bool
	filled     bool
}

// fill reads keys of node id through g into the batch, reusing its buffers. The
// read is [lpg.ReadView.NodePropertyScalarsByID] through the slot's position
// memo (rmp #3342): on a row whose wide bag has the key set of the previous
// row, each key is found by one key comparison instead of a binary search.
func (p *nodePropPrefetch) fill(g *lpg.ReadView[string, float64], id uint64, keys []string) {
	n := len(keys)
	if n == 1 {
		p.g, p.id, p.keys = g, id, keys
		p.oneConv, p.filled = nil, false
		return
	}
	if cap(p.vals) < n {
		p.vals = make([]lpg.PropertyScalar, n)
		p.present = make([]bool, n)
		p.conv = make([]expr.Value, n)
	}
	p.g, p.id, p.keys = g, id, keys
	p.vals, p.present, p.conv = p.vals[:n], p.present[:n], p.conv[:n]
	clear(p.conv)
	scalarseam.NodeScalars(g, id, keys, &p.hint, p.vals, p.present)
}

// oneRead returns the read of a batch of one key, making it on its first use
// in the row through the single-key form of the position memo (rmp #3346).
func (p *nodePropPrefetch) oneRead() (lpg.PropertyScalar, bool) {
	if !p.filled {
		p.one, p.onePresent = scalarseam.NodeScalar[lpg.PropertyScalar](p.g, p.id, p.keys, &p.hint)
		p.filled = true
	}
	return p.one, p.onePresent
}

// index returns the position of key in the batch, or -1.
func (p *nodePropPrefetch) index(id uint64, key string) int {
	if id != p.id {
		return -1
	}
	for i, k := range p.keys {
		if k == key {
			return i
		}
	}
	return -1
}

// NodeProperty implements [expr.NodeResolver].
func (p *nodePropPrefetch) NodeProperty(id uint64, key string) (expr.Value, bool) {
	if len(p.keys) == 1 {
		return p.oneProperty(id, key)
	}
	i := p.index(id, key)
	if i < 0 {
		return lazyNodeResolver{g: p.g}.NodeProperty(id, key)
	}
	if !p.present[i] {
		return nil, false
	}
	if v := p.conv[i]; v != nil {
		return v, true
	}
	v, ok := scalarToExpr(p.vals[i])
	if !ok {
		return lazyNodeResolver{g: p.g}.NodeProperty(id, key)
	}
	p.conv[i] = v
	return v, true
}

// oneProperty is [nodePropPrefetch.NodeProperty] for a batch of one key.
func (p *nodePropPrefetch) oneProperty(id uint64, key string) (expr.Value, bool) {
	if id != p.id || key != p.keys[0] {
		return lazyNodeResolver{g: p.g}.NodeProperty(id, key)
	}
	sv, ok := p.oneRead()
	if !ok {
		return nil, false
	}
	if p.oneConv != nil {
		return p.oneConv, true
	}
	v, ok := scalarToExpr(sv)
	if !ok {
		return lazyNodeResolver{g: p.g}.NodeProperty(id, key)
	}
	p.oneConv = v
	return v, true
}

// NodeDateProperty implements the evaluator's unboxed Date read, as
// [lazyNodeResolver.NodeDateProperty] does, from the batch.
func (p *nodePropPrefetch) NodeDateProperty(id uint64, key string) (days int64, isDate, present bool) {
	if len(p.keys) == 1 {
		if id != p.id || key != p.keys[0] {
			return lazyNodeResolver{g: p.g}.NodeDateProperty(id, key)
		}
		sv, ok := p.oneRead()
		if !ok {
			return 0, false, false
		}
		days, isDate = scalarseam.DateDays(sv)
		return days, isDate, true
	}
	i := p.index(id, key)
	if i < 0 {
		return lazyNodeResolver{g: p.g}.NodeDateProperty(id, key)
	}
	if !p.present[i] {
		return 0, false, false
	}
	days, isDate = scalarseam.DateDays(p.vals[i])
	return days, isDate, true
}

// HasNodeLabel implements [expr.NodeResolver] through the shared resolver.
func (p *nodePropPrefetch) HasNodeLabel(id uint64, label string) bool {
	return lazyNodeResolver{g: p.g}.HasNodeLabel(id, label)
}

// scalarToExpr converts a scalar read to the runtime value [lpgPropToExpr]
// makes of the same stored value. ok is false for a kind the scalar form
// carries by kind only, which the caller reads boxed instead.
func scalarToExpr(sv lpg.PropertyScalar) (expr.Value, bool) {
	switch sv.Kind() {
	case lpg.PropString:
		s, _ := sv.String()
		return expr.StringValue(s), true
	case lpg.PropInt64:
		i, _ := sv.Int64()
		return expr.IntegerValue(i), true
	case lpg.PropFloat64:
		f, _ := sv.Float64()
		return expr.FloatValue(f), true
	case lpg.PropBool:
		b, _ := sv.Bool()
		return expr.BoolValue(b), true
	case lpg.PropTemporal:
		if days, ok := scalarseam.DateDays(sv); ok {
			return temporalprop.ToExpr(lpg.Temporal{Kind: lpg.TemporalDate, Days: days}), true
		}
	}
	return nil, false
}

// borrowPrefetched returns a lazy node from the unit's arena backed by a batch
// read of keys, the use's prefetchKeys; see [pooledRowCtx.borrowLazy] for the
// ownership of the slot.
func (p *pooledRowCtx) borrowPrefetched(id uint64, g *lpg.ReadView[string, float64], keys []string) *expr.LazyNodeValue {
	s := p.nextLazySlot()
	s.pre.fill(g, id, keys)
	s.node.Reset(id, &s.pre)
	return &s.node
}
