// Package scalarseam lets the module's own readers take a Date's day count out
// of an unboxed graph/lpg property read (lpg.PropertyScalar) without that read
// being part of the module's public API (rmp #3307).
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
// goroutine of the program can call [DateDays], and is read-only afterwards.
// [DateDays] is safe for concurrent use.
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
