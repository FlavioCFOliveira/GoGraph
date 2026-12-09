package lpg

// propbag_wide_test.go — the stream encoding of temporals and lists and the
// sorted offset index of wide bags (rmp #3302).
//
// Layer: short.
//
// Before rmp #3302 a node with more than eight properties, or with any Date or
// list value, fell back to a Go map of boxed values. These tests pin that such
// bags now stay in the stream, that every value round-trips exactly, that the
// layout switches between the bare stream and the indexed one at bagLinearMax
// in both directions, and that MVCC pre-images and aborts restore wide, dated
// and listed bags exactly.

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPropBagWide_TemporalAndListRoundTrip stores each temporal and list value
// in a bag of its own and checks it stays in the stream, round-trips exactly,
// and is reported by kind alone through getScalar, as scalarOf reports it.
func TestPropBagWide_TemporalAndListRoundTrip(t *testing.T) {
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		val  PropertyValue
	}{
		{"date", DateValue(day)},
		{"date epoch", DateValue(time.Unix(0, 0).UTC())},
		{"date before epoch", DateValue(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC))},
		{"date far future", TemporalValue(Temporal{Kind: TemporalDate, Days: math.MaxInt64})},
		{"date min", TemporalValue(Temporal{Kind: TemporalDate, Days: math.MinInt64})},
		{"local time", TemporalValue(Temporal{Kind: TemporalLocalTime, Nanos: nanosPerDay - 1})},
		{"time", TemporalValue(Temporal{Kind: TemporalTime, Nanos: 5, Offset: -maxOffsetSeconds})},
		{"local datetime", TemporalValue(Temporal{Kind: TemporalLocalDateTime, Seconds: -1, Nanos: 999_999_999})},
		{"datetime offset", TemporalValue(Temporal{Kind: TemporalDateTime, Seconds: 1_700_000_000, Offset: 3600})},
		{"datetime zone", TemporalValue(Temporal{Kind: TemporalDateTime, Seconds: 1, Nanos: 2, Offset: 0, Zone: "Europe/Lisbon"})},
		{"datetime max zone", TemporalValue(Temporal{Kind: TemporalDateTime, Zone: strings.Repeat("z", maxZoneLen)})},
		{"duration", TemporalValue(Temporal{Kind: TemporalDuration, Months: -14, Days: 3, Seconds: math.MinInt64, Nanos: 1})},
		{"empty list", ListValue([]PropertyValue{})},
		{"nil list", ListValue(nil)},
		{"string list", ListValue([]PropertyValue{StringValue("45233000-9"), StringValue("71000000-8")})},
		{"mixed list", ListValue([]PropertyValue{
			Int64Value(math.MinInt64), Float64Value(math.Copysign(0, -1)), BoolValue(false),
			StringValue(""), DateValue(day), StringValue(strings.Repeat("x", 300)),
		})},
		{"nested list", ListValue([]PropertyValue{
			ListValue([]PropertyValue{}), ListValue([]PropertyValue{ListValue([]PropertyValue{Int64Value(7)})}),
		})},
		{"long list", ListValue(func() []PropertyValue {
			out := make([]PropertyValue, 1000)
			for i := range out {
				out[i] = StringValue(fmt.Sprintf("element-%d", i))
			}
			return out
		}())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []PropertyKeyID{0, 300, math.MaxUint32} {
				var b propBag
				b.set(k+1, Int64Value(1)) // the record under test is not at offset 0
				b.set(k, tc.val)
				if b.mapped() != nil {
					t.Fatalf("key %d: promoted to the map tier; the value should stream", k)
				}
				got, ok := b.get(k)
				if !ok || !sameValue(t, got, tc.val) {
					t.Fatalf("key %d: got %#v, %v; want %#v", k, got, ok, tc.val)
				}
				if sv, ok := b.getScalar(k); !ok || sv != scalarOf(tc.val) {
					t.Fatalf("key %d: getScalar = %#v, %v; want %#v", k, sv, ok, scalarOf(tc.val))
				}
				if _, isStr, ok := b.getString(k); !ok || isStr {
					t.Fatalf("key %d: getString = isString %v, ok %v; want false, true", k, isStr, ok)
				}
				if v, _ := b.get(k + 1); !sameValue(t, v, Int64Value(1)) {
					t.Fatalf("key %d: the neighbouring record reads %#v", k, v)
				}
			}
		})
	}
}

// TestPropBagWide_EmptyListDecodesNonNil pins that an empty list reads back as
// an empty, non-nil list whatever slice it was stored from.
func TestPropBagWide_EmptyListDecodesNonNil(t *testing.T) {
	var b propBag
	b.set(1, ListValue(nil))
	v, _ := b.get(1)
	if elems, ok := v.List(); !ok || elems == nil || len(elems) != 0 {
		t.Fatalf("an empty list read back as %#v, %v; want a non-nil empty list", elems, ok)
	}
}

// TestPropBagWide_DateIsCompact pins the size of a Date record: metadata, key,
// and the zig-zag epoch day in the narrowest width — 4 bytes for a date of the
// 2010s, against the 12 of the general temporal encoding.
func TestPropBagWide_DateIsCompact(t *testing.T) {
	var b propBag
	b.set(1, DateValue(time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC))) // day 15842, zig-zag 31684
	if got, want := len(b.bytes()), 1+1+2; got != want {
		t.Fatalf("a 2013 date encodes to %d bytes, want %d", got, want)
	}
}

// TestPropBagWide_IndexOverheadIsExact pins the size of the offset index: one
// header byte, the count in the narrowest width, and one offset per record in
// the narrowest width that holds the record stream's length.
func TestPropBagWide_IndexOverheadIsExact(t *testing.T) {
	var b propBag
	for i := range bagLinearMax {
		b.set(PropertyKeyID(i), Int64Value(int64(i)))
	}
	if got, want := len(b.bytes()), bagLinearMax*3; got != want {
		t.Fatalf("%d one-byte ints encode to %d bytes, want %d (no index)", bagLinearMax, got, want)
	}
	b.set(bagLinearMax, Int64Value(1))
	n := bagLinearMax + 1
	if got, want := len(b.bytes()), 1+1+n*1+n*3; got != want {
		t.Fatalf("%d one-byte ints encode to %d bytes, want %d (header, count, %d one-byte offsets, records)",
			n, got, want, n)
	}
	// A record stream longer than 255 bytes needs two-byte offsets.
	b.set(100, StringValue(strings.Repeat("s", 300)))
	n++
	recs := (n-1)*3 + 1 + 1 + 2 + 300
	if got, want := len(b.bytes()), 1+1+n*2+recs; got != want {
		t.Fatalf("encoded to %d bytes, want %d (two-byte offsets)", got, want)
	}
}

// wideValue returns the value the width test stores under the i-th key in
// round r: every stream-encodable shape, rotated by the round so an overwrite
// changes the kind and the record length.
func wideValue(i, r int) PropertyValue {
	switch (i + r) % 6 {
	case 0:
		return StringValue(fmt.Sprintf("v%d-%d", i, r))
	case 1:
		return Int64Value(int64(i*1000 - r))
	case 2:
		return Float64Value(float64(i) + float64(r)/8)
	case 3:
		return DateValue(time.Date(2012+r, 1, 1+i%28, 0, 0, 0, 0, time.UTC))
	case 4:
		return ListValue([]PropertyValue{StringValue(fmt.Sprintf("cpv-%d", i)), Int64Value(int64(r))})
	default:
		return BoolValue((i+r)%2 == 0)
	}
}

// checkBag asserts that b holds exactly model, in the stream tier, with the
// layout its width calls for, and that absent keys read as absent.
func checkBag(t *testing.T, b *propBag, model map[PropertyKeyID]PropertyValue) {
	t.Helper()
	if b.mapped() != nil {
		t.Fatalf("%d records: promoted to the map tier", len(model))
	}
	if got, want := bagIndexed(b.bytes()), len(model) > bagLinearMax; got != want {
		t.Fatalf("%d records: indexed = %v, want %v", len(model), got, want)
	}
	if b.len() != len(model) || b.empty() != (len(model) == 0) {
		t.Fatalf("len = %d, empty = %v; model has %d", b.len(), b.empty(), len(model))
	}
	for k, want := range model {
		got, ok := b.get(k)
		if !ok || !sameValue(t, got, want) {
			t.Fatalf("%d records: key %d = %#v, %v; want %#v", len(model), k, got, ok, want)
		}
	}
	// Keys are multiples of 3, so these miss below, between and above.
	for _, k := range []PropertyKeyID{1, 4, 3*bagStreamMax + 1, math.MaxUint32} {
		if _, ok := b.get(k); ok {
			t.Fatalf("%d records: absent key %d reads as present", len(model), k)
		}
	}
	seen := map[PropertyKeyID]int{}
	b.forEach(func(k PropertyKeyID, v PropertyValue) {
		seen[k]++
		if !sameValue(t, v, model[k]) {
			t.Fatalf("forEach: key %d = %#v, want %#v", k, v, model[k])
		}
	})
	b.forEachKey(func(k PropertyKeyID) { seen[k]++ })
	for k := range model {
		if seen[k] != 2 {
			t.Fatalf("key %d visited %d times by forEach and forEachKey, want once each", k, seen[k])
		}
	}
	if len(seen) != len(model) {
		t.Fatalf("iteration visited %d keys, model has %d", len(seen), len(model))
	}
}

// TestPropBagWide_EveryWidth grows a bag key by key to bagStreamMax records,
// overwrites every record with a value of another kind, and deletes them all
// in a shuffled order, checking the whole bag after every step. It runs with
// keys inserted in descending order (every insert lands at index position 0,
// and the record stream is never key-sorted, so the index alone carries the
// order), in ascending order (every insert lands at the end of the index), and
// in a shuffled order (inserts land in the middle).
func TestPropBagWide_EveryWidth(t *testing.T) {
	for _, order := range []string{"descending", "ascending", "shuffled"} {
		t.Run(order, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(3302, 1)) //nolint:gosec // G404: a seeded, reproducible test order, not a secret
			keys := make([]PropertyKeyID, bagStreamMax)
			for i := range keys {
				keys[i] = PropertyKeyID(3 * (i + 1))
			}
			switch order {
			case "descending":
				slices.Reverse(keys)
			case "shuffled":
				rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
			}
			var b propBag
			model := map[PropertyKeyID]PropertyValue{}
			for i, k := range keys {
				v := wideValue(i, 0)
				b.set(k, v)
				model[k] = v
				checkBag(t, &b, model)
			}
			for i, k := range keys {
				v := wideValue(i, 1)
				b.set(k, v)
				model[k] = v
			}
			checkBag(t, &b, model)
			rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
			for _, k := range keys {
				nowEmpty := b.del(k)
				delete(model, k)
				if nowEmpty != (len(model) == 0) {
					t.Fatalf("del reported nowEmpty = %v with %d records left", nowEmpty, len(model))
				}
				checkBag(t, &b, model)
			}
			if b.bytes() != nil {
				t.Fatalf("an emptied bag kept a %d-byte buffer", len(b.bytes()))
			}
		})
	}
}

// TestPropBagWide_PortalShape pins the shape that motivated rmp #3302: a
// 27-property contract node with dates and lists stays in the stream and
// costs a small fraction of the map tier it used to reach.
func TestPropBagWide_PortalShape(t *testing.T) {
	var b propBag
	for _, p := range benchBagShape(27, true, true) {
		b.set(p.k, p.v)
	}
	if b.mapped() != nil || !bagIndexed(b.bytes()) {
		t.Fatalf("a 27-property node: map tier = %v, indexed = %v; want the indexed stream", b.mapped() != nil, bagIndexed(b.bytes()))
	}
	// 27 records of at most 14 bytes plus a 29-byte index; the map tier held
	// 27 boxed values in a Go map, well above 1 KiB.
	if len(b.bytes()) > 27*14+29 {
		t.Fatalf("a 27-property node encodes to %d bytes", len(b.bytes()))
	}
}

// propsEqual reports whether bag holds exactly want, by key id.
func propsEqual(t *testing.T, bag propBag, want map[PropertyKeyID]PropertyValue) bool {
	t.Helper()
	got := collectBag(&bag)
	if len(got) != len(want) {
		return false
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || !sameValue(t, g, w) {
			return false
		}
	}
	return true
}

// TestPropBagWide_MVCCPreImageAndAbort writes a wide node holding dates and
// lists, then changes it in a transaction — overwriting a date and a list,
// adding a property and deleting one — and checks that an older reader sees
// the exact committed bag (the pre-images replayed onto a clone of the indexed
// stream), that the writer sees its own changes, and that an abort restores
// the committed bag exactly, still in the stream tier.
func TestPropBagWide_MVCCPreImageAndAbort(t *testing.T) {
	g, ids := propGraph(t, "a")
	id := ids["a"]
	committed := map[PropertyKeyID]PropertyValue{}
	for i := range 12 {
		name := fmt.Sprintf("p%02d", i)
		v := wideValue(i, 0)
		if err := g.SetNodeProperty("a", name, v); err != nil {
			t.Fatalf("SetNodeProperty(%s): %v", name, err)
		}
		committed[g.propKeys().intern(name)] = v
	}
	if bag := g.propBagPlain(id); bag.mapped() != nil || !bagIndexed(bag.bytes()) {
		t.Fatal("the committed 12-property node is not in the indexed stream")
	}
	before := g.readTS()
	if !propsEqual(t, g.propBagAsOf(id, before, 0), committed) {
		t.Fatal("the committed bag does not read back exactly")
	}

	tx := g.beginLabelTx()
	changed := map[PropertyKeyID]PropertyValue{}
	for k, v := range committed {
		changed[k] = v
	}
	writes := []struct {
		name string
		v    PropertyValue
	}{
		{"p03", DateValue(time.Date(2020, 2, 29, 0, 0, 0, 0, time.UTC))},  // a date over a date
		{"p04", ListValue([]PropertyValue{StringValue("replaced")})},      // a list over a list
		{"p05", DateValue(time.Date(1999, 12, 31, 0, 0, 0, 0, time.UTC))}, // a date over a bool
		{"p12", ListValue([]PropertyValue{DateValue(time.Unix(0, 0).UTC())})},
	}
	for _, w := range writes {
		if err := tx.setNodeProperty("a", w.name, w.v); err != nil {
			t.Fatalf("setNodeProperty(%s): %v", w.name, err)
		}
		changed[g.propKeys().intern(w.name)] = w.v
	}
	tx.delNodeProperty("a", "p00")
	delete(changed, g.propKeys().intern("p00"))

	if !propsEqual(t, g.propBagAsOf(id, before, 0), committed) {
		t.Fatal("an older reader does not see the exact committed bag while the transaction is open")
	}
	if !propsEqual(t, tx.propsOf(id), changed) {
		t.Fatal("the writing transaction does not see exactly its own changes")
	}

	tx.abort()
	if !propsEqual(t, g.propBagAsOf(id, g.readTS(), 0), committed) {
		t.Fatal("the abort did not restore the committed bag exactly")
	}
	if bag := g.propBagPlain(id); bag.mapped() != nil || !propsEqual(t, bag, committed) {
		t.Fatalf("after the abort the stored bag is in the map tier (%v) or differs", bag.mapped() != nil)
	}
}
