package expr

// rowcontext.go — the variable bindings an expression is evaluated against
// (rmp #2876, rmp #2210).
//
// # Why it is not a map
//
// A RowContext used to be a map[string]Value rebuilt for every row: the
// executor wrote one hash entry per bound variable and the evaluator read each
// [ast.Variable] back by hash. Every one of those names is fixed for the whole
// execution of a plan, so the row now carries its values positionally — one
// slot per variable, in an order fixed at plan time — and the names live once,
// in a [RowLayout] shared by every row the plan produces. Filling a row is a
// slice store per variable; no map is written, cleared, or grown.
//
// # Why it is not ONLY slots
//
// Four classes of consumer address bindings by a name that no plan schema
// holds, so the type keeps an overflow map beside the slots:
//
//   - a list comprehension, quantifier or reduce binds its iteration variables
//     at evaluation time ([RowContext.With], [RowContext.With2]);
//   - the pattern evaluator binds the variables of a pattern it matches while it
//     walks the graph ([RowContext.Clone] then [RowContext.Set]);
//   - the subquery evaluator enumerates every bound name to lay out its seed row
//     ([RowContext.All]);
//   - SHOW projections and the degree and labelled-hop rewrites key by
//     projection-output or pattern names ([RowContextOf], [RowContext.Get]).
//
// A name is resolved against the overflow map first and the layout second, so
// a binding added at evaluation time shadows a plan-time slot of the same name
// exactly as the later map write used to overwrite the earlier one.
//
// # Concurrency
//
// A [RowLayout] is immutable after [NewRowLayout] and safe for concurrent use.
// A RowContext is a value whose reads are safe from several goroutines as long
// as no goroutine mutates it; [RowContext.Set] mutates and must not run
// concurrently with any other access to the same context.

import (
	"iter"
	"slices"
	"sync/atomic"
)

// linearLayoutMax is the width up to which [RowLayout.Index] scans the names
// in slot order. A comparison rejects a mismatched name on its length or first
// bytes, so a short scan is the cheapest lookup there is; past this width the
// layout keeps an open-addressed hash table of slot indexes instead. Neither
// form touches a Go map.
const linearLayoutMax = 16

// RowLayout is the plan-time name index of a [RowContext]: the name of every
// slot, in slot order. One layout is shared by every row a plan produces.
//
// # Concurrency
//
// Immutable after [NewRowLayout]; safe for concurrent use by any number of
// goroutines.
type RowLayout struct {
	names []string
	// table is an open-addressed, linearly probed hash table of slot+1
	// entries (0 marks an empty bucket), keyed by [layoutHash]. It is nil while
	// len(names) <= linearLayoutMax, where Index scans names directly.
	table []int32
	mask  uint32
	// probe, when non-nil, counts Index calls. It is set only by the tests that
	// prove a bound expression reads its variables without a name lookup
	// (rmp #3348, bind.go), before the layout is used, and is nil otherwise.
	probe *atomic.Int64
	// scalar, when non-nil, holds one flag per slot: true marks a slot the plan
	// binds to a scalar column, whose integer value is a number and never a
	// node id. nil when the layout's builder supplied no such knowledge; see
	// [NewScalarRowLayout] and [RowContext.SlotScalar].
	scalar []bool
}

// NewRowLayout returns the layout whose slot i is named names[i]. The names
// must be distinct. The layout takes ownership of the slice: the caller must not
// modify it afterwards. A plan builds one layout per execution, so the copy a
// defensive clone would make is an allocation on every query.
func NewRowLayout(names []string) *RowLayout {
	l := &RowLayout{names: names}
	if len(names) > linearLayoutMax {
		size := 1
		for size < 2*len(names) {
			size <<= 1
		}
		l.table = make([]int32, size)
		l.mask = uint32(size - 1)
		for i, n := range names {
			pos := layoutHash(n) & l.mask
			for l.table[pos] != 0 {
				pos = (pos + 1) & l.mask
			}
			l.table[pos] = int32(i + 1)
		}
	}
	return l
}

// NewScalarRowLayout is [NewRowLayout] for a builder that knows which slots
// hold scalar columns: scalar[i] marks slot i. len(scalar) must equal
// len(names). The layout takes ownership of both slices.
func NewScalarRowLayout(names []string, scalar []bool) *RowLayout {
	l := NewRowLayout(names)
	l.scalar = scalar
	return l
}

// layoutHash is 32-bit FNV-1a. Variable names are short, so hashing them inline
// is cheaper than the runtime call a Go map lookup makes.
func layoutHash(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// Len returns the number of slots. A nil layout has none.
func (l *RowLayout) Len() int {
	if l == nil {
		return 0
	}
	return len(l.names)
}

// Name returns the name of slot i.
func (l *RowLayout) Name(i int) string { return l.names[i] }

// Index returns the slot of name, or -1 when the layout has no such slot. A nil
// layout has no slots.
func (l *RowLayout) Index(name string) int {
	if l == nil {
		return -1
	}
	if l.probe != nil {
		l.probe.Add(1)
	}
	return l.index(name)
}

// index is [RowLayout.Index] without the test probe.
func (l *RowLayout) index(name string) int {
	if l.table == nil {
		for i, n := range l.names {
			if n == name {
				return i
			}
		}
		return -1
	}
	for pos := layoutHash(name) & l.mask; ; pos = (pos + 1) & l.mask {
		e := l.table[pos]
		if e == 0 {
			return -1
		}
		if l.names[e-1] == name {
			return int(e - 1)
		}
	}
}

// RowContext is the set of variable bindings an expression is evaluated
// against: plan-time variables held positionally in slots named by a shared
// [RowLayout], plus an overflow map for names bound at evaluation time. See the
// file comment for why it has both.
//
// The zero value is an empty context. A nil slot is an unbound variable; an
// unbound variable evaluates to NULL.
//
// # Concurrency
//
// Not safe for concurrent mutation: [RowContext.Set] must not run concurrently
// with any other access to the same context. Concurrent reads of a context no
// goroutine mutates are safe.
type RowContext struct {
	layout *RowLayout
	slots  []Value
	extra  map[string]Value
	// shared reports that slots belongs to the context this one was derived
	// from by With or With2, so Set must not write it.
	shared bool
}

// NewRowContext returns the context whose slot i holds slots[i] under the name
// layout gives it. It takes ownership of slots, whose length must equal
// layout.Len(); a nil element is an unbound variable.
func NewRowContext(layout *RowLayout, slots []Value) RowContext {
	return RowContext{layout: layout, slots: slots}
}

// RowContextOf returns a context holding exactly m's bindings, addressed by
// name. It takes ownership of m. It is the form for bindings that no plan
// layout describes.
func RowContextOf(m map[string]Value) RowContext {
	return RowContext{extra: m}
}

// Get returns the value bound to name, and whether name is bound.
func (r RowContext) Get(name string) (Value, bool) {
	if r.extra != nil {
		if v, ok := r.extra[name]; ok {
			return v, true
		}
	}
	return r.slotValue(name)
}

// slotValue resolves name against the layout alone.
func (r RowContext) slotValue(name string) (Value, bool) {
	if i := r.layout.Index(name); i >= 0 && i < len(r.slots) {
		if v := r.slots[i]; v != nil {
			return v, true
		}
	}
	return nil, false
}

// SlotScalar reports what the plan knows about the kind of name's binding.
// known is true when name is bound to a slot, not shadowed by an overflow
// binding, of a layout built by [NewScalarRowLayout]; scalar then reports
// whether that slot holds a scalar column. known is false for every other name,
// whose kind only its value can tell.
func (r RowContext) SlotScalar(name string) (scalar, known bool) {
	if r.layout == nil || r.layout.scalar == nil {
		return false, false
	}
	if _, shadowed := r.extra[name]; shadowed {
		return false, false
	}
	i := r.layout.index(name)
	if i < 0 || i >= len(r.slots) || r.slots[i] == nil {
		return false, false
	}
	return r.layout.scalar[i], true
}

// Set binds name to v, replacing any earlier binding of name. A name the layout
// holds is written to its slot when the context owns its slots; any other name,
// and a nil v, which a slot cannot distinguish from an unbound variable, go to
// the overflow map.
func (r *RowContext) Set(name string, v Value) {
	if v != nil && !r.shared {
		if i := r.layout.Index(name); i >= 0 && i < len(r.slots) {
			r.slots[i] = v
			if r.extra != nil {
				delete(r.extra, name)
			}
			return
		}
	}
	if r.extra == nil {
		r.extra = make(map[string]Value, 1)
	}
	r.extra[name] = v
}

// Len returns the number of bound names.
func (r RowContext) Len() int {
	n := len(r.extra)
	for i, v := range r.slots {
		if v == nil {
			continue
		}
		if _, shadowed := r.extra[r.layout.names[i]]; shadowed {
			continue
		}
		n++
	}
	return n
}

// All yields every bound name with its value, each name once: the overflow
// bindings first, in no particular order, then the slots in layout order.
func (r RowContext) All() iter.Seq2[string, Value] {
	return func(yield func(string, Value) bool) {
		for k, v := range r.extra {
			if !yield(k, v) {
				return
			}
		}
		for i, v := range r.slots {
			if v == nil {
				continue
			}
			name := r.layout.names[i]
			if _, shadowed := r.extra[name]; shadowed {
				continue
			}
			if !yield(name, v) {
				return
			}
		}
	}
}

// Clone returns an independent copy of r that owns its slots and overflow map,
// so [RowContext.Set] on the copy never reaches r.
func (r RowContext) Clone() RowContext {
	return RowContext{layout: r.layout, slots: slices.Clone(r.slots), extra: cloneExtra(r.extra, 0)}
}

// With returns r extended by the binding name → v, which shadows any binding of
// name in r. r is not modified. The result shares r's slots and must not
// outlive a later mutation of r.
func (r RowContext) With(name string, v Value) RowContext {
	extra := cloneExtra(r.extra, 1)
	extra[name] = v
	return RowContext{layout: r.layout, slots: r.slots, extra: extra, shared: true}
}

// With2 is [RowContext.With] for two bindings, applied in order, so n2 wins
// when the two names are equal.
func (r RowContext) With2(n1 string, v1 Value, n2 string, v2 Value) RowContext {
	extra := cloneExtra(r.extra, 2)
	extra[n1] = v1
	extra[n2] = v2
	return RowContext{layout: r.layout, slots: r.slots, extra: extra, shared: true}
}

// cloneExtra returns a copy of m with room for add more entries. It always
// returns a non-nil map when add > 0, and nil for an empty m when add == 0.
func cloneExtra(m map[string]Value, add int) map[string]Value {
	if len(m) == 0 && add == 0 {
		return nil
	}
	out := make(map[string]Value, len(m)+add)
	for k, v := range m {
		out[k] = v
	}
	return out
}
