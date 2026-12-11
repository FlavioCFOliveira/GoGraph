package lpg

import (
	"math"
	"strings"
	"testing"
	"time"
)

// scalarAgrees reports whether the unboxed read sv/svOK carries exactly the
// value of the boxed read want/wantOK: same presence, same kind, and for the
// four scalar kinds the same value, compared bit-exactly for floats.
func scalarAgrees(sv PropertyScalar, svOK bool, want PropertyValue, wantOK bool) bool {
	if svOK != wantOK {
		return false
	}
	if !wantOK {
		return true
	}
	if sv.Kind() != want.Kind() {
		return false
	}
	switch want.Kind() {
	case PropString:
		a, aok := sv.String()
		b, _ := want.String()
		return aok && a == b
	case PropInt64:
		a, aok := sv.Int64()
		b, _ := want.Int64()
		return aok && a == b
	case PropFloat64:
		a, aok := sv.Float64()
		b, _ := want.Float64()
		return aok && math.Float64bits(a) == math.Float64bits(b)
	case PropBool:
		a, aok := sv.Bool()
		b, _ := want.Bool()
		return aok && a == b
	}
	// Non-scalar kinds: the unboxed read carries the kind only.
	_, s := sv.String()
	_, i := sv.Int64()
	_, f := sv.Float64()
	_, bl := sv.Bool()
	return !s && !i && !f && !bl
}

// TestBagScalarAtAgreesWithDecodeAt pins [propBag.getScalar] (and through it
// [bagScalarAt]) to [propBag.get] for every scalar kind and width boundary, on
// both tiers, at a key that is never at offset 0 (rmp #3149).
func TestBagScalarAtAgreesWithDecodeAt(t *testing.T) {
	values := []PropertyValue{
		BoolValue(true), BoolValue(false),
		Int64Value(0), Int64Value(-1), Int64Value(127), Int64Value(128), Int64Value(255), Int64Value(256),
		Int64Value(65535), Int64Value(65536), Int64Value(math.MaxInt64), Int64Value(math.MinInt64),
		Float64Value(1.5), Float64Value(math.Copysign(0, -1)), Float64Value(math.NaN()), Float64Value(math.Inf(-1)),
		StringValue(""), StringValue("a"), StringValue(strings.Repeat("x", 256)), StringValue(strings.Repeat("z", 70000)),
	}
	keys := []PropertyKeyID{0, 255, 256, 65536, math.MaxUint32 - 2}
	check := func(t *testing.T, b *propBag, k PropertyKeyID) {
		t.Helper()
		want, wantOK := b.get(k)
		sv, ok := b.getScalar(k)
		if !scalarAgrees(sv, ok, want, wantOK) {
			t.Fatalf("key %d: getScalar = (%v, %v), get = (%v, %v)", k, sv, ok, want, wantOK)
		}
	}
	for _, v := range values {
		for _, k := range keys {
			var b propBag
			b.set(k+1, Int64Value(7)) // the record under test is never at offset 0
			b.set(k, v)
			if b.bytes() == nil {
				t.Fatal("expected the stream tier")
			}
			check(t, &b, k)
			check(t, &b, k+2) // absent
			b.promote(0)
			if b.mapped() == nil {
				t.Fatal("expected the map tier")
			}
			check(t, &b, k)
			check(t, &b, k+2)
		}
	}
	// A non-scalar kind lives in the map tier and is reported by kind only.
	var b propBag
	b.set(1, TimeValue(time.Unix(1, 0)))
	check(t, &b, 1)
}

// TestPropBagGetScalarAllocatesNothing is the regression guard of rmp #3149: an
// int64 outside Go's static small-integer range, or any float64, boxed through
// Int64Value/Float64Value heap-allocates on every read. The unboxed read must
// not, on either tier.
func TestPropBagGetScalarAllocatesNothing(t *testing.T) {
	var b propBag
	b.set(1, Int64Value(1_000_000))
	b.set(2, Float64Value(2.5))
	b.set(3, StringValue("payload"))
	read := func() {
		_, _ = b.getScalar(1)
		_, _ = b.getScalar(2)
		_, _ = b.getScalar(3)
	}
	if n := testing.AllocsPerRun(100, read); n != 0 {
		t.Errorf("stream tier: getScalar allocated %.0f times per read, want 0", n)
	}
	b.promote(0)
	if n := testing.AllocsPerRun(100, read); n != 0 {
		t.Errorf("map tier: getScalar allocated %.0f times per read, want 0", n)
	}
}

// TestNodePropertyScalarByIDAsOfAgreesWithBagRebuild pins the single-key chain
// walk of [Graph.NodePropertyScalarByIDAsOf] to the whole-bag rebuild behind
// [Graph.NodePropertyByIDAsOf], at a snapshot taken before every kind of change,
// and checks that reading an older version allocates nothing.
func TestNodePropertyScalarByIDAsOfAgreesWithBagRebuild(t *testing.T) {
	g, ids := propGraph(t, "a")
	id := ids["a"]
	steps := []func() error{
		func() error { return g.SetNodeProperty("a", "p", Int64Value(100_000)) }, // absent to int
		func() error { return g.SetNodeProperty("a", "o", Int64Value(1)) },       // another key
		func() error { return g.SetNodeProperty("a", "p", Float64Value(-3.25)) }, // int to float
		func() error { return g.SetNodeProperty("a", "p", BoolValue(true)) },     // float to bool
		func() error { return g.SetNodeProperty("a", "p", StringValue("s")) },    // bool to string
		func() error { return g.SetNodeProperty("a", "p", TimeValue(time.Unix(9, 0))) },
		func() error { return g.DelNodeProperty("a", "p") },                     // to absent
		func() error { return g.SetNodeProperty("a", "p", Int64Value(-9_999)) }, // absent to int
	}
	snaps := make([]*Snapshot, 0, len(steps)+2)
	for _, step := range steps {
		snap := g.BeginRead()
		if snap == nil {
			t.Fatal("versioning is not armed")
		}
		snaps = append(snaps, snap)
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	snaps = append(snaps, g.BeginRead(), nil)
	defer func() {
		for _, s := range snaps {
			if s != nil {
				g.EndRead(s)
			}
		}
	}()
	for i, s := range snaps {
		want, wantOK := g.NodePropertyByIDAsOf(id, "p", s)
		sv, ok := g.NodePropertyScalarByIDAsOf(id, "p", s)
		if !scalarAgrees(sv, ok, want, wantOK) {
			t.Fatalf("snapshot %d: got (%v, %v), rebuild gives (%v, %v)", i, sv, ok, want, wantOK)
		}
	}
	if sv, ok := g.NodePropertyScalarByIDAsOf(id, "never-interned", nil); ok || sv.Kind() != 0 {
		t.Fatalf("unknown key: got (%v, %v), want absent", sv, ok)
	}
	old := snaps[1] // p = 100000 with later versions on the chain
	if n := testing.AllocsPerRun(100, func() { _, _ = g.NodePropertyScalarByIDAsOf(id, "p", old) }); n != 0 {
		t.Errorf("reading an older version allocated %.0f times, want 0", n)
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = g.NodePropertyScalarByIDAsOf(id, "p", nil) }); n != 0 {
		t.Errorf("reading the current version allocated %.0f times, want 0", n)
	}
}
