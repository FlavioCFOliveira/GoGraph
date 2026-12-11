package lpg

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// bag_compact_3307_test.go — the 16-byte labelBag and propBag of rmp #3307.

// labelBagSorted returns b's labels in ascending order.
func labelBagSorted(b *labelBag) []LabelID {
	var out []LabelID
	b.forEach(func(l LabelID) { out = append(out, l) })
	slices.Sort(out)
	return out
}

// TestLabelBag_CopiesAreIsolated_3307 pins the copy-on-write contract of the
// out-of-line small state: a bag copied out of a shard map (a reader's view, or
// an MVCC pre-image) must not change when the other copy is mutated, through
// every transition the small state has.
func TestLabelBag_CopiesAreIsolated_3307(t *testing.T) {
	if got := unsafe.Sizeof(labelBag{}); got != 16 {
		t.Fatalf("sizeof(labelBag) = %d, want 16", got)
	}
	for n := 1; n <= smallLabelMax+2; n++ {
		var orig labelBag
		for i := range n {
			orig.add(LabelID(i + 1))
		}
		want := labelBagSorted(&orig)

		for _, op := range []string{"add", "del-first", "del-last", "add-dup"} {
			cp := orig
			if orig.mapTier() != nil {
				cp = orig.clone()
			}
			switch op {
			case "add":
				cp.add(LabelID(1000))
			case "del-first":
				cp.del(1)
			case "del-last":
				cp.del(LabelID(n))
			case "add-dup":
				cp.add(1)
			}
			if got := labelBagSorted(&orig); !slices.Equal(got, want) {
				t.Fatalf("n=%d %s on a copy changed the original: %v, want %v", n, op, got, want)
			}
		}
	}
}

// TestLabelBag_StatesMatchModel_3307 drives the bag through adds and deletes
// against a set model and checks every observable answer and the state
// invariants after each step.
func TestLabelBag_StatesMatchModel_3307(t *testing.T) {
	var b labelBag
	model := map[LabelID]bool{}
	ops := make([]struct {
		add bool
		l   LabelID
	}, 0, 24)
	for i := range 12 {
		ops = append(ops, struct {
			add bool
			l   LabelID
		}{true, LabelID(i%10 + 1)})
	}
	for i := range 12 {
		ops = append(ops, struct {
			add bool
			l   LabelID
		}{false, LabelID(i + 1)})
	}
	for step, op := range ops {
		if op.add {
			b.add(op.l)
			model[op.l] = true
		} else {
			empty := b.del(op.l)
			delete(model, op.l)
			if wasMap := b.mapTier() != nil; !wasMap && empty != (len(model) == 0) {
				t.Fatalf("step %d: del reported empty=%v with %d left", step, empty, len(model))
			}
		}
		if b.len() != len(model) {
			t.Fatalf("step %d: len = %d, want %d", step, b.len(), len(model))
		}
		for l := LabelID(0); l <= 12; l++ {
			if b.has(l) != model[l] {
				t.Fatalf("step %d: has(%d) = %v", step, l, b.has(l))
			}
		}
		if b.mapTier() == nil {
			switch {
			case len(model) <= 1 && b.ext != nil:
				t.Fatalf("step %d: %d labels kept the out-of-line state", step, len(model))
			case len(model) >= 2 && b.ext == nil:
				t.Fatalf("step %d: %d labels held inline", step, len(model))
			}
		}
	}
}

// TestPropBag_TierHeader_3307 checks that the tier carried in the header word
// always agrees with the buffer it describes, at every width from empty to the
// map tier and back down, and that the stream stays exact-size.
func TestPropBag_TierHeader_3307(t *testing.T) {
	if got := unsafe.Sizeof(propBag{}); got != 16 {
		t.Fatalf("sizeof(propBag) = %d, want 16", got)
	}
	check := func(b *propBag, where string) {
		t.Helper()
		tier := b.hdr >> bagTierShift
		if m := b.mapped(); m != nil {
			if tier != bagTierMap || b.bytes() != nil {
				t.Fatalf("%s: map tier with header tier %d", where, tier)
			}
			return
		}
		buf := b.bytes()
		if len(buf) != cap(buf) {
			t.Fatalf("%s: buffer len %d cap %d", where, len(buf), cap(buf))
		}
		wantTier := uint64(bagTierNarrow)
		if bagIndexed(buf) {
			wantTier = bagTierWide
		}
		if tier != wantTier {
			t.Fatalf("%s: header tier %d, indexed %v", where, tier, bagIndexed(buf))
		}
		walked := 0
		for recs, off := bagRecords(buf), 0; off < len(recs); walked++ {
			_, off = bagKeyAt(recs, off)
		}
		if b.count() != walked || b.len() != walked {
			t.Fatalf("%s: header count %d, len %d, records %d", where, b.count(), b.len(), walked)
		}
		if len(buf) == 0 && (b.hdr != 0 || b.p != nil) {
			t.Fatalf("%s: empty stream with hdr %#x", where, b.hdr)
		}
	}
	var b propBag
	check(&b, "zero")
	for i := range bagStreamMax + 1 {
		b.set(PropertyKeyID(i+1), StringValue(fmt.Sprintf("v%d", i)))
		check(&b, fmt.Sprintf("after set %d", i+1))
		if v, ok := b.get(PropertyKeyID(i + 1)); !ok || v != StringValue(fmt.Sprintf("v%d", i)) {
			t.Fatalf("get %d = %v, %v", i+1, v, ok)
		}
	}
	if b.mapped() == nil {
		t.Fatalf("%d records did not promote", bagStreamMax+1)
	}

	var w propBag
	for i := range 20 {
		w.set(PropertyKeyID(i+1), Int64Value(int64(i)))
	}
	for i := range 20 {
		empty := w.del(PropertyKeyID(i + 1))
		check(&w, fmt.Sprintf("after del %d", i+1))
		if empty != (i == 19) || w.empty() != (i == 19) {
			t.Fatalf("del %d: empty = %v, bag empty = %v", i+1, empty, w.empty())
		}
		if _, ok := w.get(PropertyKeyID(i + 1)); ok {
			t.Fatalf("deleted key %d still present", i+1)
		}
		if i < 19 {
			if v, ok := w.get(20); !ok || v != Int64Value(19) {
				t.Fatalf("after del %d: survivor = %v, %v", i+1, v, ok)
			}
		}
	}

	// A clone of either tier is independent of its source.
	c := clonePropBag(b)
	c.set(1, BoolValue(true))
	if v, _ := b.get(1); v != StringValue("v0") {
		t.Fatalf("mutating a map-tier clone changed the source: %v", v)
	}
	var s propBag
	s.set(1, StringValue("a"))
	sc := clonePropBag(s)
	sc.set(1, StringValue("b"))
	if v, _ := s.get(1); v != StringValue("a") {
		t.Fatalf("mutating a stream clone changed the source: %v", v)
	}
	check(&sc, "stream clone")
}

// TestBagValueAtAgreesWithDecodeAt pins bagValueAt, the value-only decode a
// lookup hit uses, to bagDecodeAt for every streamed record kind and key width.
func TestBagValueAtAgreesWithDecodeAt(t *testing.T) {
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	values := []PropertyValue{
		BoolValue(true), BoolValue(false),
		Int64Value(0), Int64Value(-1), Int64Value(256), Int64Value(math.MaxInt64), Int64Value(math.MinInt64),
		Float64Value(1.5), Float64Value(math.Copysign(0, -1)), Float64Value(math.Inf(-1)),
		StringValue(""), StringValue("a"), StringValue(strings.Repeat("z", 70000)),
		DateValue(day), DateValue(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)),
		TemporalValue(Temporal{Kind: TemporalDuration, Months: 3, Days: -2, Seconds: 9, Nanos: 5}),
		ListValue([]PropertyValue{StringValue("x"), Int64Value(2), DateValue(day)}),
		ListValue([]PropertyValue{}),
	}
	for _, v := range values {
		for _, k := range []PropertyKeyID{0, 255, 256, 65536, math.MaxUint32 - 2} {
			buf := bagAppend(bagAppend(nil, k+1, Int64Value(7)), k, v)
			_, off := bagKeyAt(buf, 0)
			want := bagDecodeAt(buf, off).val
			got := bagValueAt(buf, off)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("key %d, %v: bagValueAt = %#v, bagDecodeAt = %#v", k, v, got, want)
			}
		}
	}
	// NaN is never DeepEqual to itself; compare its bits.
	buf := bagAppend(nil, 3, Float64Value(math.NaN()))
	g, _ := bagValueAt(buf, 0).Float64()
	w, _ := bagDecodeAt(buf, 0).val.Float64()
	if math.Float64bits(g) != math.Float64bits(w) {
		t.Fatalf("NaN bits %x, want %x", math.Float64bits(g), math.Float64bits(w))
	}
}

// TestPropBagGetScalar_WideAndDateZeroAlloc is the F2 follow-up gate of rmp
// #3307: the box-free read carries every value of a wide (indexed) bag and every
// Date, in the stream and in the map tier, with zero allocations, and a Date's
// day count is the one the boxed read returns. Not parallel: AllocsPerRun.
func TestPropBagGetScalar_WideAndDateZeroAlloc(t *testing.T) {
	for _, sh := range benchBagShapes {
		props := benchBagShape(sh.n, sh.dates, sh.lists)
		for _, tier := range []string{"stream", "map"} {
			var b propBag
			for _, p := range props {
				b.set(p.k, p.v)
			}
			if tier == "map" {
				b.promote(0)
			}
			for _, p := range props {
				sv, ok := b.getScalar(p.k)
				if !ok || sv.Kind() != p.v.Kind() {
					t.Fatalf("%s/%s key %d: getScalar = %+v, %v", sh.name, tier, p.k, sv, ok)
				}
				days, isDate := scalarseam.DateDays(sv)
				if tv, isT := p.v.Temporal(); isT && tv.Kind == TemporalDate {
					if !isDate || days != tv.Days {
						t.Fatalf("%s/%s key %d: Date days = %d, %v; want %d", sh.name, tier, p.k, days, isDate, tv.Days)
					}
				} else if isDate {
					t.Fatalf("%s/%s key %d: a %v reported as a Date", sh.name, tier, p.k, p.v.Kind())
				}
				k := p.k
				if n := testing.AllocsPerRun(50, func() { _, _ = b.getScalar(k) }); n != 0 {
					t.Fatalf("%s/%s key %d (%v): getScalar allocates %v per read", sh.name, tier, k, p.v.Kind(), n)
				}
			}
		}
	}
}

// TestNodePropertyScalar_DateOnWideNodeZeroAlloc checks the public box-free read
// end to end on a wide node, current version and through a version chain.
func TestNodePropertyScalar_DateOnWideNodeZeroAlloc(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	if err := g.AddNode("n"); err != nil {
		t.Fatal(err)
	}
	for j := range 12 {
		if err := g.SetNodeProperty("n", fmt.Sprintf("p%02d", j), Int64Value(int64(j)*1000)); err != nil {
			t.Fatal(err)
		}
	}
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	if err := g.SetNodeProperty("n", "d", DateValue(day)); err != nil {
		t.Fatal(err)
	}
	id, _ := g.adj.Mapper().Lookup("n")
	want, _ := DateValue(day).Temporal()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	if err := g.SetNodeProperty("n", "d", DateValue(day.AddDate(0, 0, 1))); err != nil {
		t.Fatal(err)
	}
	sv, ok := g.NodePropertyScalarByIDAsOf(id, "d", snap)
	if days, isDate := scalarseam.DateDays(sv); !ok || !isDate || days != want.Days {
		t.Fatalf("through the version chain: %+v, %v", sv, ok)
	}
	sv, ok = g.NodePropertyScalarByIDAsOf(id, "d", nil)
	if days, isDate := scalarseam.DateDays(sv); !ok || !isDate || days != want.Days+1 {
		t.Fatalf("current version: %+v, %v", sv, ok)
	}
	for _, key := range []string{"d", "p07"} {
		if n := testing.AllocsPerRun(50, func() { _, _ = g.NodePropertyScalarByIDAsOf(id, key, nil) }); n != 0 {
			t.Fatalf("NodePropertyScalarByIDAsOf(%q) allocates %v per read", key, n)
		}
	}
}
