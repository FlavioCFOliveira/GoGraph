// Package temporalbound holds the openCypher year-range rule of the property
// write boundaries (rmp #3767): the check that refuses a Date, LocalDateTime
// or DateTime whose year lies outside -999999999..+999999999, and the context
// marker under which a migration copies the values of an existing store
// unchanged.
//
// A value outside the range is a valid encoding ([value.Temporal.Valid]) and
// a store written before the boundary existed may hold one; it must stay
// readable. The boundaries — graph/lpg/paged Tx writes and store/bulk Build —
// refuse such a value from new input, and accept it only when the write
// carries a context from [KeepStored], which internal/migrate sets when it
// copies an existing store.
//
// The functions are safe for concurrent use.
package temporalbound

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// Check returns an error wrapping [value.ErrInvalidTemporal] when v is, or is
// a list holding at any depth, a temporal whose year lies outside the
// openCypher range ([value.Temporal.YearInRange]); key names the property in
// the message. Any other value returns nil without allocating.
func Check(key string, v value.PropertyValue) error {
	switch v.Kind() {
	case value.PropTemporal:
		if tv, _ := v.Temporal(); !tv.YearInRange() {
			return fmt.Errorf("%w: property %q: %+v: year outside -999999999..+999999999", value.ErrInvalidTemporal, key, tv)
		}
	case value.PropList:
		elems, _ := v.List()
		for _, e := range elems {
			if err := Check(key, e); err != nil {
				return err
			}
		}
	}
	return nil
}

// keepStoredKey is the context key of [KeepStored].
type keepStoredKey struct{}

// KeepStored returns a copy of ctx under which the write boundaries accept a
// temporal outside the openCypher year range, so that copying an existing
// store (internal/migrate) keeps every value it holds. No other caller may
// use it.
func KeepStored(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepStoredKey{}, true)
}

// Keeping reports whether ctx carries [KeepStored]. A boundary consults it
// only after [Check] refused a value, so the accepted path pays nothing.
func Keeping(ctx context.Context) bool {
	keep, _ := ctx.Value(keepStoredKey{}).(bool)
	return keep
}
