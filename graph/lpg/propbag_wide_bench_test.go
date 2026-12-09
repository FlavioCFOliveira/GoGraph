package lpg

import (
	"fmt"
	"testing"
	"time"
)

// propbag_wide_bench_test.go — the lookup and build cost of one node property
// bag across the shapes rmp #3302 changed: the narrow scalar node the byte
// stream was designed for, the 8-record boundary, wide nodes, and nodes holding
// dates and lists (the Portal BASE contract shape: up to 27 properties, dates
// and string lists).

type benchProp struct {
	k PropertyKeyID
	v PropertyValue
}

// benchBagShape returns n properties under keys spread over 1..250, cycling
// string, int, float, and — when dates or lists are set — a date every fourth
// record and a two-string list every ninth.
func benchBagShape(n int, dates, lists bool) []benchProp {
	out := make([]benchProp, 0, n)
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	for i := range n {
		k := PropertyKeyID(i*37%250 + 1)
		var v PropertyValue
		switch {
		case lists && i%9 == 8:
			v = ListValue([]PropertyValue{StringValue("45233000-9"), StringValue("71000000-8")})
		case dates && i%4 == 3:
			v = DateValue(day.AddDate(0, 0, i))
		case i%3 == 0:
			v = StringValue(fmt.Sprintf("value-%04d", i))
		case i%3 == 1:
			v = Int64Value(int64(i) * 1000)
		default:
			v = Float64Value(float64(i) * 1.5)
		}
		out = append(out, benchProp{k, v})
	}
	return out
}

var benchBagShapes = []struct {
	name         string
	n            int
	dates, lists bool
}{
	{"narrow3", 3, false, false},
	{"scalar8", 8, false, false},
	{"scalar9", 9, false, false},
	{"scalar16", 16, false, false},
	{"mixed27", 27, true, true},
	{"dates4", 4, true, false},
}

var benchBagSink PropertyValue

// BenchmarkPropBagGet measures one key lookup (hit, cycling over every stored
// key, and miss) on a bag built through set.
func BenchmarkPropBagGet(b *testing.B) {
	for _, sh := range benchBagShapes {
		props := benchBagShape(sh.n, sh.dates, sh.lists)
		var bag propBag
		for _, p := range props {
			bag.set(p.k, p.v)
		}
		b.Run(sh.name+"/hit", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				v, ok := bag.get(props[i%len(props)].k)
				if !ok {
					b.Fatal("absent")
				}
				benchBagSink = v
			}
		})
		b.Run(sh.name+"/miss", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, ok := bag.get(1000); ok {
					b.Fatal("present")
				}
			}
		})
	}
}

// BenchmarkPropBagBuild measures building one bag property by property, the
// way SetNodeProperty fills a node.
func BenchmarkPropBagBuild(b *testing.B) {
	for _, sh := range benchBagShapes {
		props := benchBagShape(sh.n, sh.dates, sh.lists)
		b.Run(sh.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var bag propBag
				for _, p := range props {
					bag.set(p.k, p.v)
				}
				if bag.empty() {
					b.Fatal("empty")
				}
			}
		})
	}
}

var benchScalarSink PropertyScalar

// BenchmarkPropBagGetScalar measures one box-free lookup hit, cycling over every
// stored key, on a bag built through set (rmp #3307: wide and Date values read
// with zero allocations).
func BenchmarkPropBagGetScalar(b *testing.B) {
	for _, sh := range benchBagShapes {
		props := benchBagShape(sh.n, sh.dates, sh.lists)
		var bag propBag
		for _, p := range props {
			bag.set(p.k, p.v)
		}
		b.Run(sh.name+"/hit", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				v, ok := bag.getScalar(props[i%len(props)].k)
				if !ok {
					b.Fatal("absent")
				}
				benchScalarSink = v
			}
		})
	}
}
