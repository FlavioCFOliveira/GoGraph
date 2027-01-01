package value

import (
	"math"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// PropertyKind tags a [PropertyValue] with its underlying Go type.
type PropertyKind uint8

// The supported property kinds. They are stable across releases — new
// kinds extend this enum; existing values must not be reordered or
// reused.
const (
	PropString PropertyKind = iota + 1
	PropInt64
	PropFloat64
	PropBool
	PropTime
	PropBytes
	PropList // ordered list of PropertyValue elements; v is []PropertyValue
	// PropTemporal is an openCypher temporal (Date, LocalTime, Time,
	// LocalDateTime, DateTime or Duration); v is a [Temporal]. Added by
	// rmp #3186: before it, temporals were tagged PropStrings.
	PropTemporal
	// PropPoint is a spatial point; v is a [Point]. Added by rmp #2048.
	PropPoint
)

// PropertyValue is a tagged union of typed property values. It is
// laid out as a single (kind, any) pair, totalling 24 bytes on a
// 64-bit platform regardless of the inhabited variant. The zero
// value is invalid; values are constructed via the typed
// constructors ([StringValue], [Int64Value], etc.).
//
// A PropertyValue is immutable after construction and is copied by value, so
// it is safe for concurrent reads by multiple goroutines without external
// locking. The one caveat is the slice-bearing variants: [PropertyValue.Bytes]
// and [PropertyValue.List] return slices that alias the value's backing store,
// so callers must not mutate the returned slice (doing so would mutate the
// otherwise-immutable value and break the concurrency guarantee).
type PropertyValue struct {
	v    any
	kind PropertyKind
}

// Kind returns the underlying type tag.
func (p PropertyValue) Kind() PropertyKind { return p.kind }

// String returns the string value and true when v carries a string,
// the zero value and false otherwise.
func (p PropertyValue) String() (string, bool) {
	if p.kind != PropString {
		return "", false
	}
	s, _ := p.v.(string)
	return s, true
}

// Int64 returns the int64 value and true when v carries an int64.
func (p PropertyValue) Int64() (int64, bool) {
	if p.kind != PropInt64 {
		return 0, false
	}
	i, _ := p.v.(int64)
	return i, true
}

// Float64 returns the float64 value and true when v carries a float64.
func (p PropertyValue) Float64() (float64, bool) {
	if p.kind != PropFloat64 {
		return 0, false
	}
	f, _ := p.v.(float64)
	return f, true
}

// Bool returns the bool value and true when v carries a bool.
func (p PropertyValue) Bool() (val, ok bool) {
	if p.kind != PropBool {
		return false, false
	}
	b, _ := p.v.(bool)
	return b, true
}

// Time returns the time.Time value and true when v carries one.
func (p PropertyValue) Time() (time.Time, bool) {
	if p.kind != PropTime {
		return time.Time{}, false
	}
	t, _ := p.v.(time.Time)
	return t, true
}

// Bytes returns the []byte value and true when v carries one. The
// returned slice aliases the value held by v.
func (p PropertyValue) Bytes() ([]byte, bool) {
	if p.kind != PropBytes {
		return nil, false
	}
	b, _ := p.v.([]byte)
	return b, true
}

// List returns the []PropertyValue elements and true when v carries a
// PropList. The returned slice aliases the value held by v; callers
// must not modify it.
func (p PropertyValue) List() ([]PropertyValue, bool) {
	if p.kind != PropList {
		return nil, false
	}
	elems, _ := p.v.([]PropertyValue)
	return elems, true
}

// PropertyScalar is an unboxed read of one stored property value, returned by
// the graph's scalar property readers. It
// carries the four scalar kinds — PropString, PropInt64, PropFloat64 and
// PropBool — without boxing them into an interface, so producing and reading it
// allocates nothing. For every other kind it carries the kind only as far as
// its exported accessors go: every typed accessor reports false, and the caller
// reads the boxed value instead. A Date also carries its day
// count, which the module's own readers take through an internal seam
// (internal/scalarseam) without a second read (rmp #3307).
//
// A PropertyScalar is immutable and copied by value, so it is safe for
// concurrent reads. A string it carries aliases the stored property buffer,
// which is never written again.
type PropertyScalar struct {
	str  string
	num  uint64 // int64 bits, float64 bits, 1/0 for a bool, or a Date's epoch days
	kind PropertyKind
	// temporal is TemporalDate when kind is PropTemporal and num holds a Date's
	// day count; zero otherwise (a temporal of another kind is kind-only).
	temporal TemporalKind
}

// scalarDateDays returns the day count of a Date carried by p. It is the
// implementation behind internal/scalarseam.DateDays.
func scalarDateDays(p PropertyScalar) (days int64, ok bool) {
	if p.kind != PropTemporal || p.temporal != TemporalDate {
		return 0, false
	}
	return int64(p.num), true
}

// makeScalar builds the PropertyScalar of a stored value of kind k from its
// unboxed parts, exactly as [ScalarOf] builds it from the boxed value: num is
// an int64's or a float64's bits, 1 or 0 for a bool, or a Date's day count
// when k is PropTemporal; str is a string. Any other kind yields the kind
// alone. It is the implementation behind internal/scalarseam.MakeScalar.
func makeScalar(k PropertyKind, num uint64, str string) PropertyScalar {
	switch k {
	case PropString:
		return PropertyScalar{kind: PropString, str: str}
	case PropInt64, PropFloat64, PropBool:
		return PropertyScalar{kind: k, num: num}
	case PropTemporal:
		return PropertyScalar{kind: PropTemporal, num: num, temporal: TemporalDate}
	}
	return PropertyScalar{kind: k}
}

// init registers the Date read and the constructor of a PropertyScalar with
// internal/scalarseam.
func init() {
	scalarseam.RegisterDateDays(scalarDateDays)
	scalarseam.RegisterMakeScalar(makeScalar)
}

// Kind returns the underlying type tag.
func (p PropertyScalar) Kind() PropertyKind { return p.kind }

// String returns the string value and true when p carries a string.
func (p PropertyScalar) String() (string, bool) {
	if p.kind != PropString {
		return "", false
	}
	return p.str, true
}

// Int64 returns the int64 value and true when p carries an int64.
func (p PropertyScalar) Int64() (int64, bool) {
	if p.kind != PropInt64 {
		return 0, false
	}
	return int64(p.num), true
}

// Float64 returns the float64 value and true when p carries a float64.
func (p PropertyScalar) Float64() (float64, bool) {
	if p.kind != PropFloat64 {
		return 0, false
	}
	return math.Float64frombits(p.num), true
}

// Bool returns the bool value and true when p carries a bool.
func (p PropertyScalar) Bool() (val, ok bool) {
	if p.kind != PropBool {
		return false, false
	}
	return p.num != 0, true
}

// ScalarOf returns the unboxed form of v: what a scalar property read
// returns for a stored v. It allocates nothing. A storage backend's readers
// (the Cypher paged read seam, D575) use it to hand the unboxed evaluators the
// value they read from the store.
func ScalarOf(v PropertyValue) PropertyScalar { return scalarOf(v) }

// scalarOf converts a boxed value into its unboxed form; reading the interface
// allocates nothing. A non-scalar kind yields the kind alone.
func scalarOf(v PropertyValue) PropertyScalar {
	switch v.kind {
	case PropString:
		s, _ := v.v.(string)
		return PropertyScalar{kind: PropString, str: s}
	case PropInt64:
		i, _ := v.v.(int64)
		return PropertyScalar{kind: PropInt64, num: uint64(i)}
	case PropFloat64:
		f, _ := v.v.(float64)
		return PropertyScalar{kind: PropFloat64, num: math.Float64bits(f)}
	case PropBool:
		b, _ := v.v.(bool)
		var n uint64
		if b {
			n = 1
		}
		return PropertyScalar{kind: PropBool, num: n}
	case PropTemporal:
		if t, ok := v.v.(Temporal); ok && t.Kind == TemporalDate {
			return PropertyScalar{kind: PropTemporal, num: uint64(t.Days), temporal: TemporalDate}
		}
	}
	return PropertyScalar{kind: v.kind}
}

// String constructors.

// StringValue builds a PropString.
func StringValue(s string) PropertyValue { return PropertyValue{kind: PropString, v: s} }

// Int64Value builds a PropInt64.
func Int64Value(i int64) PropertyValue { return PropertyValue{kind: PropInt64, v: i} }

// Float64Value builds a PropFloat64.
func Float64Value(f float64) PropertyValue { return PropertyValue{kind: PropFloat64, v: f} }

// BoolValue builds a PropBool.
func BoolValue(b bool) PropertyValue { return PropertyValue{kind: PropBool, v: b} }

// TimeValue builds a PropTime. A store keeps the instant, in nanoseconds since
// 1970 (years 1678 to 2262; another time is refused), and returns it in UTC: the
// zone of t is not kept. Cypher reads a PropTime as null. A date-time with its
// zone, visible to Cypher, is a [TemporalValue] of kind [TemporalDateTime].
func TimeValue(t time.Time) PropertyValue { return PropertyValue{kind: PropTime, v: t} }

// DateValue builds a Cypher-visible Date property from t's calendar date — its
// year, month and day in t's location; any time-of-day and time zone are
// ignored. It is a [PropTemporal] of kind [TemporalDate], the same value a date
// written through Cypher produces; the columnar edge tier stores it in its
// compact int32 epoch-day column (~4 bytes/value). (Contrast [TimeValue]/
// PropTime, which is not Cypher-visible and reads back as Null.)
func DateValue(t time.Time) PropertyValue {
	y, m, d := t.Date()
	return TemporalValue(Temporal{Kind: TemporalDate, Days: daysFromCivil(int64(y), int(m), d)})
}

// BytesValue builds a PropBytes wrapping b (no copy). Cypher has no value for it
// and reads it as null.
func BytesValue(b []byte) PropertyValue { return PropertyValue{kind: PropBytes, v: b} }

// ListValue builds a PropList from elems. The slice is stored directly
// (no copy); callers must not modify elems after calling ListValue.
func ListValue(elems []PropertyValue) PropertyValue {
	return PropertyValue{kind: PropList, v: elems}
}

// PropertyKeyID is the compact identifier of an interned property
// name.
type PropertyKeyID uint32

// propertyKeyNames is an immutable id→name table published by
