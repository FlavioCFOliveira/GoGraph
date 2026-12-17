// Package scalarseam lets the module's own readers take a Date's day count out
// of an unboxed graph/lpg property read (lpg.PropertyScalar), and read several
// properties of a node through a memo of their wide-bag positions, without
// either read being part of the module's public API (rmp #3307, #3342).
//
// # Why this package exists
//
// lpg.PropertyScalar is the box-free read of one node property: producing and
// reading it allocates nothing. Its exported accessors cover the four scalar
// kinds only; for a Date the public contract is "kind only, read the value
// with the boxed read". The value is nevertheless carried — the day count costs
// no allocation to decode — so the module's hot readers (the Cypher chunk
// fillers) can use it instead of reading the property a second time, boxed.
// Exposing it as an exported method would widen the public API; this package,
// importable only from inside the module, carries it instead. The same
// reasoning motivates internal/lpgrestore and internal/edgepropseam.
//
// # The memoised multi-key read (rmp #3342)
//
// [NodeScalars] reads several properties of one node at a read view's instant,
// like lpg.ReadView.NodePropertyScalarsByID, through a caller-owned [Hint] that
// the caller passes again on every row. The hint memoises, per key, the
// interned key id and the position the key last held in a wide bag's sorted
// offset index. Wide bags with the same key set index their records in the
// same order, so on the next row graph/lpg reads the memoised position first
// and re-verifies it with one key comparison, falling back to the binary
// search only when the bag's key set differs. The bag format carries no layout
// identity; the memo is a hint, never trusted without that check.
//
// [NodeScalar] is the single-key form of the same read through the same memo
// (rmp #3346), for the readers that ask for one key per row: a typed filter
// comparison, and a lazy node whose expression reads one property.
//
// # The scalar constructor (rmp #3596)
//
// [MakeScalar] builds an lpg.PropertyScalar from unboxed parts, so a store
// reader that decodes a stored value in place (the Cypher paged read seam)
// returns the scalar without first building the boxed lpg.PropertyValue,
// which heap-allocates every int64 outside 0..255, every float64, string and
// temporal. The constructor is not public API for the same reason as the Date
// read.
//
// # Mechanism
//
// graph/lpg registers its implementation once, from an init function. This
// package cannot import graph/lpg (graph/lpg imports it), so the registration
// is held as an any and [DateDays] recovers the typed function with one type
// assertion per call, which does not allocate; the scalar is passed by value,
// so the call does not allocate either.
//
// # Concurrency
//
// The registration is written once during package initialisation, before any
// goroutine of the program can call [DateDays], [MakeScalar], [NodeScalars] or
// [NodeScalar], and is read-only afterwards. [DateDays] and [MakeScalar] are
// safe for concurrent use.
// [NodeScalars] and [NodeScalar] are safe for concurrent use with distinct
// [Hint] values; a Hint must not be shared by concurrent calls.
package scalarseam

// dateDays is graph/lpg's func(lpg.PropertyScalar) (int64, bool).
var dateDays any

// RegisterDateDays records graph/lpg's Date read. It must be called once, from
// graph/lpg's initialisation; a second call is a programming error and panics.
func RegisterDateDays(f any) {
	if dateDays != nil {
		panic("scalarseam: RegisterDateDays called twice")
	}
	dateDays = f
}

// DateDays returns the day count since 1970-01-01 of the Date carried by s, an
// lpg.PropertyScalar, and true; it returns false when s carries anything else.
// It allocates nothing.
//
// It panics when graph/lpg has not registered a read for S, which can only be
// a programming error: any caller holding an lpg.PropertyScalar has linked
// graph/lpg, whose initialisation registers it.
func DateDays[S any](s S) (days int64, ok bool) {
	f, isF := dateDays.(func(S) (int64, bool))
	if !isF {
		panic("scalarseam: no Date read registered for this scalar type")
	}
	return f(s)
}

// Hint is the caller-owned memo of a repeated [NodeScalars] read of one key
// list (rmp #3342). The zero value is ready to use. Its fields are written by
// graph/lpg only; a caller owns the value and passes it back unchanged.
//
// A Hint is bounded by its key list: one [HintSlot] per key. graph/lpg resets
// it whenever a call names a different read view or a different key list, so
// it never carries an answer from one view into another. It is not safe for
// concurrent use.
type Hint struct {
	// View is the read view the memo was built for, compared by identity.
	View any
	// Keys is the key list the slots answer, compared by identity: the same
	// backing array and the same length.
	Keys []string
	// Slots holds one entry per key of Keys.
	Slots []HintSlot
	// Searches counts the binary searches of a wide bag's offset index the
	// memoised reads ran: one per key on the first row of a key set, none on a
	// later row whose bag has the same key set.
	Searches int
	// Resolves counts the node bag resolutions the memoised reads ran: one per
	// call that took the node's property-shard read lock and looked its bag up
	// (rmp #3351). A single-key call for a key not yet interned resolves no bag.
	Resolves int
}

// HintSlot is the memo of one key of a [Hint].
type HintSlot struct {
	// PID is the key's interned id; meaningful only when Known is set.
	PID uint32
	// Known reports whether the key was interned when it was last resolved. A
	// key not yet interned is resolved again on the next call.
	Known bool
	// Pos is the index position at which the key was last found, or would be
	// inserted, in a wide bag; -1 when none is memoised.
	Pos int32
}

// Reset empties h and prepares one unresolved slot per key of keys, for view.
// It reuses the slot buffer when it is large enough.
func (h *Hint) Reset(view any, keys []string) {
	h.View, h.Keys = view, keys
	if cap(h.Slots) < len(keys) {
		h.Slots = make([]HintSlot, len(keys))
	}
	h.Slots = h.Slots[:len(keys)]
	for i := range h.Slots {
		h.Slots[i] = HintSlot{Pos: -1}
	}
}

// Matches reports whether h was built for view and for this very key list.
func (h *Hint) Matches(view any, keys []string) bool {
	return h.View == view && len(h.Keys) == len(keys) && len(h.Slots) == len(keys) &&
		(len(keys) == 0 || &h.Keys[0] == &keys[0])
}

// nodeScalars is graph/lpg's func(view any, id uint64, keys []string, h *Hint,
// out []lpg.PropertyScalar, present []bool).
var nodeScalars any

// RegisterNodeScalars records graph/lpg's memoised multi-key read. It must be
// called once, from graph/lpg's initialisation; a second call is a
// programming error and panics.
func RegisterNodeScalars(f any) {
	if nodeScalars != nil {
		panic("scalarseam: RegisterNodeScalars called twice")
	}
	nodeScalars = f
}

// NodeScalars reads keys of node id at the instant of view, an lpg.ReadView,
// into out and present, exactly as lpg.ReadView.NodePropertyScalarsByID does,
// using and updating the memo h. out and present must be at least as long as
// keys. It allocates nothing once h has grown to the key list.
//
// It panics when graph/lpg has not registered a read for S, which can only be
// a programming error.
func NodeScalars[S any](view any, id uint64, keys []string, h *Hint, out []S, present []bool) {
	f, isF := nodeScalars.(func(any, uint64, []string, *Hint, []S, []bool))
	if !isF {
		panic("scalarseam: no multi-key read registered for this scalar type")
	}
	f(view, id, keys, h, out, present)
}

// nodeScalar is graph/lpg's func(view any, id uint64, keys []string, h *Hint)
// (lpg.PropertyScalar, bool).
var nodeScalar any

// RegisterNodeScalar records graph/lpg's memoised single-key read. It must be
// called once, from graph/lpg's initialisation; a second call is a programming
// error and panics.
func RegisterNodeScalar(f any) {
	if nodeScalar != nil {
		panic("scalarseam: RegisterNodeScalar called twice")
	}
	nodeScalar = f
}

// NodeScalar reads keys[0] of node id at the instant of view, an lpg.ReadView,
// exactly as lpg.ReadView.NodePropertyScalarByID does, using and updating the
// memo h (rmp #3346). keys must hold exactly one key, and the caller passes the
// same slice on every call: its identity is what binds h to the key, as it is
// for [NodeScalars]. It allocates nothing once h has grown to the key.
//
// It panics when graph/lpg has not registered a read for S, which can only be
// a programming error.
func NodeScalar[S any](view any, id uint64, keys []string, h *Hint) (S, bool) {
	f, isF := nodeScalar.(func(any, uint64, []string, *Hint) (S, bool))
	if !isF {
		panic("scalarseam: no single-key read registered for this scalar type")
	}
	return f(view, id, keys, h)
}

// makeScalar is graph/lpg/value's func(kind value.PropertyKind, num uint64,
// str string) value.PropertyScalar.
var makeScalar any

// RegisterMakeScalar records graph/lpg/value's scalar constructor. It must be
// called once, from graph/lpg/value's initialisation; a second call is a
// programming error and panics.
func RegisterMakeScalar(f any) {
	if makeScalar != nil {
		panic("scalarseam: RegisterMakeScalar called twice")
	}
	makeScalar = f
}

// MakeScalar builds the lpg.PropertyScalar (S) that a scalar read of a stored
// value of kind K returns, from its unboxed parts: num carries an int64's or a
// float64's bits, 1 or 0 for a bool, or a Date's day count when kind is
// PropTemporal; str carries a string. Any other kind yields the kind alone. A
// store reader that decodes a value without building the boxed
// lpg.PropertyValue uses it, so the read allocates nothing (rmp #3596). It
// allocates nothing.
//
// It panics when graph/lpg/value has not registered a constructor for K and S,
// which can only be a programming error.
func MakeScalar[K, S any](kind K, num uint64, str string) S {
	f, isF := makeScalar.(func(K, uint64, string) S)
	if !isF {
		panic("scalarseam: no scalar constructor registered for these types")
	}
	return f(kind, num, str)
}
