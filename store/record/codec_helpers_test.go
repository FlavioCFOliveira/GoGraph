package record

import (
	"bytes"
	"context"
	"math"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// valEq compares two property values by kind and content: floats by bit
// pattern (NaN, −0), times by instant.
func valEq(a, b value.PropertyValue) bool {
	if a.Kind() != b.Kind() {
		return false
	}
	switch Kind(a.Kind()) {
	case KindString:
		x, _ := a.String()
		y, _ := b.String()
		return x == y
	case KindInt64:
		x, _ := a.Int64()
		y, _ := b.Int64()
		return x == y
	case KindFloat64:
		x, _ := a.Float64()
		y, _ := b.Float64()
		return math.Float64bits(x) == math.Float64bits(y)
	case KindBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		return x == y
	case KindTime:
		x, _ := a.Time()
		y, _ := b.Time()
		return x.UnixNano() == y.UnixNano()
	case KindBytes:
		x, _ := a.Bytes()
		y, _ := b.Bytes()
		return bytes.Equal(x, y)
	case KindTemporal:
		x, _ := a.Temporal()
		y, _ := b.Temporal()
		return x == y
	case KindPoint:
		x, _ := a.Point()
		y, _ := b.Point()
		return x.SRID == y.SRID && math.Float64bits(x.X) == math.Float64bits(y.X) &&
			math.Float64bits(x.Y) == math.Float64bits(y.Y) && math.Float64bits(x.Z) == math.Float64bits(y.Z)
	case KindList:
		x, _ := a.List()
		y, _ := b.List()
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if !valEq(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	return false
}

// memChains is an in-memory Spiller and ChainLoader: chain i lives at props
// page firstPage+i. It records the owner each chain is read with.
type memChains struct {
	chains map[uint64][]byte
	next   uint64
}

func newMemChains() *memChains { return &memChains{chains: map[uint64][]byte{}, next: 1000} }

func (m *memChains) SpillValue(_ context.Context, data []byte) (ChainRef, error) {
	p := m.next
	m.next++
	m.chains[p] = append([]byte(nil), data...)
	ptr, _ := MakePagePtr(p, 0)
	return ChainRef{Ptr: ptr, Total: uint64(len(data))}, nil
}

func (m *memChains) ReadChain(_ context.Context, ref ChainRef, _ uint64, dst []byte) ([]byte, error) {
	d, ok := m.chains[ref.Page()]
	if !ok || uint64(len(d)) != ref.Total {
		return dst, chainCorrupt(ref.Page(), "test chain missing")
	}
	return append(dst, d...), nil
}

// allocBytesPer returns the average heap bytes one call of f allocates.
func allocBytesPer(runs int, f func()) uint64 {
	f() // warm
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		f()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

// mustTemporal parses a temporal literal or fails the test.
func mustTemporal(t testing.TB, k value.TemporalKind, s string) value.Temporal {
	t.Helper()
	v, ok := value.ParseTemporal(k, s)
	if !ok {
		t.Fatalf("ParseTemporal(%d, %q) failed", k, s)
	}
	return v
}

// sampleValues returns one value per value.PropertyKind and their edge cases.
func sampleValues(t testing.TB) []value.PropertyValue {
	t.Helper()
	long := bytes.Repeat([]byte("x"), 3000)
	scalars := []value.PropertyValue{
		value.StringValue(""),
		value.StringValue("héllo"),
		value.StringValue(string(long)),
		value.Int64Value(0),
		value.Int64Value(-1),
		value.Int64Value(math.MaxInt64),
		value.Int64Value(math.MinInt64),
		value.Float64Value(1.5),
		value.Float64Value(math.Copysign(0, -1)),
		value.Float64Value(math.Inf(-1)),
		value.Float64Value(math.NaN()),
		value.BoolValue(true),
		value.BoolValue(false),
		value.TimeValue(time0(0)),
		value.TimeValue(time0(math.MinInt64)),
		value.TimeValue(time0(math.MaxInt64)),
		value.BytesValue(nil),
		value.BytesValue([]byte{0xFF, 0, 1}),
		value.BytesValue(long),
		value.TemporalValue(mustTemporal(t, value.TemporalDate, "2024-02-29")),
		value.TemporalValue(mustTemporal(t, value.TemporalLocalTime, "12:34:56.789")),
		value.TemporalValue(mustTemporal(t, value.TemporalTime, "12:34:56.789+02:00")),
		value.TemporalValue(mustTemporal(t, value.TemporalLocalDateTime, "2024-02-29T12:34:56.000000001")),
		value.TemporalValue(mustTemporal(t, value.TemporalDateTime, "2024-02-29T12:34:56-05:00")),
		value.TemporalValue(mustTemporal(t, value.TemporalDuration, "P1Y2M3DT4H5M6.5S")),
		value.PointValue(value.Point{SRID: 7203, X: 1, Y: -2}),
		value.PointValue(value.Point{SRID: 4979, X: 9.1, Y: 38.7, Z: 100}),
	}
	vals := append([]value.PropertyValue(nil), scalars...)
	vals = append(vals, value.ListValue(nil), value.ListValue(scalars))
	return vals
}
