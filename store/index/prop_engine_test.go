package index_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	oldbtree "github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	oldhash "github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Property indexes over the paged engine (task 3502, proving task 3438 and
// the maintenance and build of task 3444): the semantics the current engine's
// graph/index/hash and graph/index/btree suites prove — equality and range
// seeks, numeric ordering across kinds, NaN, −0 — re-targeted to the B+tree
// index, with the current structures as the differential reference.

const (
	kindHash  = 1 // cypher.IndexKind hash (§12.3 subKind 1)
	kindBTree = 2 // cypher.IndexKind btree (§12.3 subKind 2)
)

// Values the generators draw from: the boundaries of the int/float numeric
// order (2^53, 2^63, −0, ±Inf, NaN), strings with embedded NUL (the escaped
// terminator of §12.6), and two oversize strings (D21) with one 300-byte
// prefix, so their 256-byte key prefixes are equal.
var (
	genInts = []int64{-3, -2, -1, 0, 1, 2, 3, 1 << 53, 1<<53 + 1, -(1 << 53) - 1, math.MaxInt64, math.MinInt64}
	genFlts = []float64{math.Copysign(0, -1), 0, 1, 1.5, -2, 2, 2.5, -0.5, math.NaN(), math.Inf(1), math.Inf(-1),
		1 << 53, 1<<53 + 2, 9223372036854775808.0, -9223372036854775808.0, 3}
	genStrs = []string{"", "a", "ab", "b", "a\x00", "a\x00b", "\x00", "é", "zz"}
	bigA    = strings.Repeat("P", 300) + strings.Repeat("a", 4800)
	bigB    = strings.Repeat("P", 300) + strings.Repeat("b", 4800)
	bigC    = strings.Repeat("P", 300) + strings.Repeat("a", 4799) + "b"
)

// genValue draws one property value.
func genValue(t *rapid.T, label string) value.PropertyValue {
	switch rapid.IntRange(0, 9).Draw(t, label+"kind") {
	case 0, 1:
		return value.Int64Value(rapid.SampledFrom(genInts).Draw(t, label+"int"))
	case 2, 3:
		return value.Float64Value(rapid.SampledFrom(genFlts).Draw(t, label+"float"))
	case 4, 5:
		return value.StringValue(rapid.SampledFrom(genStrs).Draw(t, label+"str"))
	case 6:
		return value.StringValue(rapid.SampledFrom([]string{bigA, bigB, bigC}).Draw(t, label+"big"))
	case 7:
		return value.BoolValue(rapid.Bool().Draw(t, label+"bool"))
	case 8:
		return value.ListValue([]value.PropertyValue{value.StringValue(rapid.SampledFrom(genStrs).Draw(t, label+"elem"))})
	default:
		return value.BytesValue([]byte(rapid.SampledFrom(genStrs).Draw(t, label+"bytes")))
	}
}

// genBound draws an optional range bound.
func genBound(t *rapid.T, label string) *index.Bound {
	if rapid.IntRange(0, 3).Draw(t, label+"nil") == 0 {
		return nil
	}
	return &index.Bound{Value: genValue(t, label), Exclusive: rapid.Bool().Draw(t, label+"excl")}
}

// oldRef is the current engine's index structures over the same data: the
// string hash index and string btree of cypher/index_binding.go
// (projectStringPropValue) and the unified numeric btree companion
// (projectNumericPropValue: integers as float64, NaN excluded).
type oldRef struct {
	strEq    *oldhash.Index[string]
	strRange *oldbtree.Index[string]
	num      *oldbtree.Index[float64]
}

func newOldRef(vals map[uint64]value.PropertyValue) *oldRef {
	r := &oldRef{strEq: oldhash.New[string](), strRange: oldbtree.New[string](), num: oldbtree.New[float64]()}
	for id, v := range vals {
		if s, ok := v.String(); ok && v.Kind() == value.PropString {
			r.strEq.Insert(s, graph.NodeID(id))
			r.strRange.Insert(s, graph.NodeID(id))
		}
		if f, ok := projectNumeric(v); ok {
			r.num.Insert(f, graph.NodeID(id))
		}
	}
	return r
}

// projectNumeric is the current engine's numeric projection.
func projectNumeric(v value.PropertyValue) (float64, bool) {
	if i, ok := v.Int64(); ok {
		return float64(i), true
	}
	f, ok := v.Float64()
	if !ok || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

// candidatesEq returns the current engine's equality answer for v: the ids
// its index returns (a superset for numbers beyond 2^53) — ok false for a
// kind it does not index.
func (r *oldRef) candidatesEq(v value.PropertyValue) ([]uint64, bool) {
	if s, ok := v.String(); ok && v.Kind() == value.PropString {
		return r.strEq.LookupAppend(s, nil), true
	}
	if f, ok := projectNumeric(v); ok {
		return r.num.LookupAppend(f, nil), true
	}
	return nil, false
}

// candidatesRange returns the current engine's inclusive range superset for
// [lo, hi] of one group; ok false for a group it does not index.
func (r *oldRef) candidatesRange(lo, hi *index.Bound) ([]uint64, bool) {
	numeric := func(b *index.Bound) bool { return b == nil || isNum(b.Value) }
	str := func(b *index.Bound) bool { return b == nil || b.Value.Kind() == value.PropString }
	switch {
	case (lo != nil || hi != nil) && numeric(lo) && numeric(hi):
		l, h := math.Inf(-1), math.Inf(1)
		if lo != nil {
			l, _ = projectNumeric(lo.Value)
		}
		if hi != nil {
			h, _ = projectNumeric(hi.Value)
		}
		return r.num.Range(l, h).ToArray(), true
	case (lo != nil || hi != nil) && str(lo) && str(hi):
		var l string
		if lo != nil {
			l, _ = lo.Value.String()
		}
		if hi == nil {
			return r.strRange.RangeFrom(l).ToArray(), true
		}
		h, _ := hi.Value.String()
		return r.strRange.Range(l, h).ToArray(), true
	}
	return nil, false
}

// filterIDs keeps the ids whose value satisfies keep, sorted and deduplicated.
func filterIDs(ids []uint64, vals map[uint64]value.PropertyValue, keep func(value.PropertyValue) bool) []uint64 {
	var out []uint64
	for _, id := range ids {
		if v, ok := vals[id]; ok && keep(v) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// TestPropIndexDifferential is the rapid differential test of the property
// index: random values are written under a fresh label (maintenance path,
// index created first) and mirrored into a second property indexed after
// the data exists (build path); some are then overwritten, removed, or
// their node deleted or unlabelled. Every equality and range seek of both
// indexes returns exactly the ids of an independent openCypher oracle, and
// those ids are the current engine's answer on the same data with its
// documented supersets (float64 projection, inclusive bounds) filtered out.
// Kinds the index does not order return ErrUnsupportedSeek.
func TestPropIndexDifferential(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	var iter atomic.Int64
	rapid.Check(t, func(rt *rapid.T) {
		label := fmt.Sprintf("D%d", iter.Add(1))
		_, pMaint := createIndex(ctx, rt, g, label+"p", label, "p", record.SchemaNodes, kindBTree)
		n := rapid.IntRange(1, 24).Draw(rt, "n")
		vals := make(map[uint64]value.PropertyValue, n)
		var ids []uint64
		drawn := make([]value.PropertyValue, n) // drawn outside the transaction: fn may re-run
		for i := range drawn {
			drawn[i] = genValue(rt, fmt.Sprintf("v%d", i))
		}
		update(ctx, rt, g, func(tx *paged.Tx[int, float64]) error {
			ids = ids[:0]
			clear(vals)
			for _, v := range drawn {
				id, err := tx.CreateNode(ctx, []string{label}, []paged.Property{{Key: "p", Value: v}, {Key: "q", Value: v}})
				if err != nil {
					return err
				}
				ids = append(ids, id)
				vals[id] = v
			}
			return nil
		})
		// Changes after the inserts: overwrite, remove, unlabel, delete.
		changes := rapid.IntRange(0, 6).Draw(rt, "changes")
		for c := range changes {
			id := rapid.SampledFrom(ids).Draw(rt, fmt.Sprintf("c%did", c))
			if _, live := vals[id]; !live {
				continue
			}
			op := rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("c%dop", c))
			v := genValue(rt, fmt.Sprintf("c%dv", c))
			update(ctx, rt, g, func(tx *paged.Tx[int, float64]) error {
				switch op {
				case 0:
					if err := tx.SetNodeProperty(ctx, id, "p", v); err != nil {
						return err
					}
					return tx.SetNodeProperty(ctx, id, "q", v)
				case 1:
					if _, err := tx.RemoveNodeProperty(ctx, id, "p"); err != nil {
						return err
					}
					_, err := tx.RemoveNodeProperty(ctx, id, "q")
					return err
				case 2:
					_, err := tx.RemoveLabel(ctx, id, label)
					return err
				}
				return tx.DeleteNode(ctx, id)
			})
			if op == 0 {
				vals[id] = v
			} else {
				delete(vals, id)
			}
		}
		_, pBuilt := createIndex(ctx, rt, g, label+"q", label, "q", record.SchemaNodes, kindHash)
		s, done := newestSnapshot(ctx, rt, g)
		defer done()
		ref := newOldRef(vals)
		for _, p := range []*index.PropIndex{pMaint, pBuilt} {
			if !p.UsableAt(s.StartTS) || p.Populating() {
				rt.Fatalf("index %d not usable at %d after CREATE", p.Def().TreeID, s.StartTS)
			}
			for q := range 6 {
				probe := genValue(rt, fmt.Sprintf("probe%d", q))
				checkEqual(ctx, rt, p, probe, s, vals, ref)
			}
			for q := range 6 {
				lo, hi := genBound(rt, fmt.Sprintf("lo%d", q)), genBound(rt, fmt.Sprintf("hi%d", q))
				checkRange(ctx, rt, p, lo, hi, s, vals, ref)
			}
		}
	})
}

// checkEqual compares one equality seek with the oracle and the reference.
func checkEqual(ctx context.Context, t *rapid.T, p *index.PropIndex, v value.PropertyValue, s mvcc.Snapshot, vals map[uint64]value.PropertyValue, ref *oldRef) {
	t.Helper()
	got, err := seekEq(ctx, p, v, s)
	if v.Kind() == value.PropList {
		elems, _ := v.List()
		if slices.ContainsFunc(elems, func(e value.PropertyValue) bool {
			return e.Kind() == value.PropInt64 || e.Kind() == value.PropFloat64
		}) {
			if !isUnsupported(err) {
				t.Fatalf("SeekEqual(%v): err %v, want ErrUnsupportedSeek", v, err)
			}
			return
		}
	}
	if err != nil {
		t.Fatalf("SeekEqual(%v): %v", v, err)
	}
	keep := func(x value.PropertyValue) bool { return equalValues(x, v) }
	if want := modelIDs(vals, keep); !slices.Equal(got, want) {
		t.Fatalf("SeekEqual(%v) = %v, oracle %v", v, got, want)
	}
	if cand, ok := ref.candidatesEq(v); ok {
		if want := filterIDs(cand, vals, keep); !slices.Equal(got, want) {
			t.Fatalf("SeekEqual(%v) = %v, current engine (filtered) %v", v, got, want)
		}
	}
}

// checkRange compares one range seek with the oracle and the reference.
func checkRange(ctx context.Context, t *rapid.T, p *index.PropIndex, lo, hi *index.Bound, s mvcc.Snapshot, vals map[uint64]value.PropertyValue, ref *oldRef) {
	t.Helper()
	got, err := seekRange(ctx, p, lo, hi, s)
	unordered := func(b *index.Bound) bool {
		if b == nil {
			return false
		}
		k := b.Value.Kind()
		return k == value.PropBytes || k == value.PropList
	}
	if unordered(lo) || unordered(hi) {
		if !isUnsupported(err) {
			t.Fatalf("SeekRange(%v, %v): err %v, want ErrUnsupportedSeek", lo, hi, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("SeekRange(%v, %v): %v", lo, hi, err)
	}
	keep := func(x value.PropertyValue) bool { return inRange(x, lo, hi) }
	if lo == nil && hi == nil {
		keep = func(value.PropertyValue) bool { return true } // every holder, NaN included
	}
	if want := modelIDs(vals, keep); !slices.Equal(got, want) {
		t.Fatalf("SeekRange(%v, %v) = %v, oracle %v", lo, hi, got, want)
	}
	bound, whole, err := p.CountRangeBound(ctx, lo, hi, s, math.MaxUint64)
	if err != nil || !whole || bound < uint64(len(got)) {
		t.Fatalf("CountRangeBound(%v, %v) = %d, %v, %v; the range holds %d", lo, hi, bound, whole, err, len(got))
	}
	if bound > 0 {
		// Purge may take an old entry away between the two counts.
		n, whole, err := p.CountRangeBound(ctx, lo, hi, s, bound-1)
		if err != nil || !whole && n != bound || whole && (n >= bound || n < uint64(len(got))) {
			t.Fatalf("CountRangeBound(%v, %v) with budget %d = %d, %v, %v", lo, hi, bound-1, n, whole, err)
		}
	}
	if cand, ok := ref.candidatesRange(lo, hi); ok {
		if want := filterIDs(cand, vals, keep); !slices.Equal(got, want) {
			t.Fatalf("SeekRange(%v, %v) = %v, current engine (filtered) %v", lo, hi, got, want)
		}
	}
}

// TestPropIndexEqualitySemantics pins the openCypher equality cases the
// current engine's equality_kinds, nan_key and float_ordering suites prove,
// as named rows: 1 = 1.0, −0 = 0, NaN equals nothing, 2^53+1 ≠ 2^53 (no
// float64 superset), and the two entries of one value class pair.
func TestPropIndexEqualitySemantics(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "eq", "E", "v", record.SchemaNodes, kindHash)
	values := []value.PropertyValue{
		value.Int64Value(1), value.Float64Value(1), value.Float64Value(math.Copysign(0, -1)), value.Int64Value(0),
		value.Float64Value(math.NaN()), value.Int64Value(1<<53 + 1), value.Float64Value(1 << 53), value.StringValue("1"),
	}
	ids := make([]uint64, len(values))
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		for i, v := range values {
			id, err := tx.CreateNode(ctx, []string{"E"}, []paged.Property{{Key: "v", Value: v}})
			if err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	})
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	tests := []struct {
		name  string
		probe value.PropertyValue
		want  []int // indexes into values
	}{
		{"int 1 finds 1 and 1.0", value.Int64Value(1), []int{0, 1}},
		{"float 1.0 finds 1 and 1.0", value.Float64Value(1), []int{0, 1}},
		{"negative zero equals zero", value.Float64Value(math.Copysign(0, -1)), []int{2, 3}},
		{"int zero equals negative zero", value.Int64Value(0), []int{2, 3}},
		{"NaN equals nothing", value.Float64Value(math.NaN()), nil},
		{"2^53+1 is exact", value.Int64Value(1<<53 + 1), []int{5}},
		{"2^53 float excludes 2^53+1", value.Float64Value(1 << 53), []int{6}},
		{"string 1 is not the number 1", value.StringValue("1"), []int{7}},
		{"absent value", value.Int64Value(42), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := seekEq(ctx, p, tc.probe, s)
			if err != nil {
				t.Fatal(err)
			}
			var want []uint64
			for _, i := range tc.want {
				want = append(want, ids[i])
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}

// TestPropIndexRangeBounds pins exact open and closed bounds across the
// numeric kinds (the current engine's page_boundary_inclusivity,
// degenerate_ranges and nan_total_order suites): NaN never in a range,
// ±Inf ends, an integer bound against float values and back, mixed-group
// bounds empty, and inverted bounds empty.
func TestPropIndexRangeBounds(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "rng", "R", "v", record.SchemaNodes, kindBTree)
	values := []value.PropertyValue{
		value.Int64Value(1), value.Float64Value(1.5), value.Int64Value(2), value.Float64Value(2),
		value.Float64Value(math.NaN()), value.Float64Value(math.Inf(1)), value.Float64Value(math.Inf(-1)),
		value.Int64Value(math.MaxInt64), value.StringValue("b"), value.StringValue("bb"),
	}
	ids := make([]uint64, len(values))
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		for i, v := range values {
			id, err := tx.CreateNode(ctx, []string{"R"}, []paged.Property{{Key: "v", Value: v}})
			if err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	})
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	in := func(v value.PropertyValue) *index.Bound { return &index.Bound{Value: v} }
	ex := func(v value.PropertyValue) *index.Bound { return &index.Bound{Value: v, Exclusive: true} }
	tests := []struct {
		name   string
		lo, hi *index.Bound
		want   []int
	}{
		{"closed int bounds", in(value.Int64Value(1)), in(value.Int64Value(2)), []int{0, 1, 2, 3}},
		{"open int bounds", ex(value.Int64Value(1)), ex(value.Int64Value(2)), []int{1}},
		{"float bound against ints", ex(value.Float64Value(1)), in(value.Float64Value(2)), []int{1, 2, 3}},
		{"fractional bounds", in(value.Float64Value(1.2)), in(value.Float64Value(1.9)), []int{1}},
		{"unbounded above excludes NaN", in(value.Int64Value(2)), nil, []int{2, 3, 5, 7}},
		{"unbounded below", nil, ex(value.Int64Value(1)), []int{6}},
		{"to +Inf inclusive", in(value.Float64Value(math.Inf(1))), nil, []int{5}},
		{"above +Inf is empty", ex(value.Float64Value(math.Inf(1))), nil, nil},
		{"NaN bound admits nothing", in(value.Float64Value(math.NaN())), nil, nil},
		{"MaxInt64 exclusive lower", ex(value.Int64Value(math.MaxInt64)), nil, []int{5}},
		{"inverted bounds", in(value.Int64Value(3)), in(value.Int64Value(1)), nil},
		{"equal bounds one open", in(value.Int64Value(2)), ex(value.Int64Value(2)), nil},
		{"mixed groups admit nothing", in(value.Int64Value(1)), in(value.StringValue("z")), nil},
		{"string prefix bounds", in(value.StringValue("b")), ex(value.StringValue("bb")), []int{8}},
		{"string unbounded above", ex(value.StringValue("b")), nil, []int{9}},
		{"every holder", nil, nil, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := seekRange(ctx, p, tc.lo, tc.hi, s)
			if err != nil {
				t.Fatal(err)
			}
			var want []uint64
			for _, i := range tc.want {
				want = append(want, ids[i])
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
	unsupported := []struct {
		name string
		do   func() error
	}{
		{"range over bytes", func() error { _, err := seekRange(ctx, p, in(value.BytesValue([]byte("a"))), nil, s); return err }},
		{"range over a list", func() error {
			_, err := seekRange(ctx, p, nil, in(value.ListValue([]value.PropertyValue{value.StringValue("a")})), s)
			return err
		}},
		{"range over a duration", func() error {
			_, err := seekRange(ctx, p, in(value.TemporalValue(value.Temporal{Kind: value.TemporalDuration})), nil, s)
			return err
		}},
		{"equality on a list of numbers", func() error {
			_, err := seekEq(ctx, p, value.ListValue([]value.PropertyValue{value.Int64Value(1)}), s)
			return err
		}},
	}
	for _, tc := range unsupported {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.do(); !isUnsupported(err) {
				t.Fatalf("err = %v, want ErrUnsupportedSeek", err)
			}
		})
	}
}

// TestPropIndexOversizeKeys proves D21: values whose encoding exceeds
// MaxInlineValueBytes are written (never refused), stored in the oversize
// form, found by equality, returned by an overlapping range seek after the
// recheck, and two oversize values with one 256-byte prefix are told apart.
func TestPropIndexOversizeKeys(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "big", "B", "v", record.SchemaNodes, kindBTree)
	// The threshold exactly: an encoding of MaxInlineValueBytes stays inline,
	// one byte more takes the oversize form. A string encodes as class byte,
	// body and the 2-byte terminator.
	edgeInline := strings.Repeat("x", index.MaxInlineValueBytes-3)
	edgeOver := strings.Repeat("x", index.MaxInlineValueBytes-2)
	values := []string{bigA, bigB, bigC, edgeInline, edgeOver, "short"}
	ids := make([]uint64, len(values))
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		for i, v := range values {
			id, err := tx.CreateNode(ctx, []string{"B"}, []paged.Property{{Key: "v", Value: value.StringValue(v)}})
			if err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	})
	for i, v := range values {
		_, flags, err := index.AppendEntryKey(nil, value.StringValue(v), ids[i])
		if err != nil {
			t.Fatal(err)
		}
		wantOver := len(v)+3 > index.MaxInlineValueBytes
		if got := flags != 0; got != wantOver {
			t.Fatalf("value %d (%d bytes): oversize flag %v, want %v", i, len(v), got, wantOver)
		}
		if !rawEntry(ctx, t, g, p, value.StringValue(v), ids[i]) {
			t.Fatalf("value %d: no raw entry", i)
		}
	}
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	for i, v := range values {
		got, err := seekEq(ctx, p, value.StringValue(v), s)
		if err != nil || !slices.Equal(got, []uint64{ids[i]}) {
			t.Fatalf("SeekEqual(value %d) = %v, %v; want [%d]", i, got, err, ids[i])
		}
	}
	in := func(v string) *index.Bound { return &index.Bound{Value: value.StringValue(v)} }
	ex := func(v string) *index.Bound { return &index.Bound{Value: value.StringValue(v), Exclusive: true} }
	tests := []struct {
		name   string
		lo, hi *index.Bound
		want   []int
	}{
		{"overlapping prefix range", in(strings.Repeat("P", 300)), in(strings.Repeat("P", 300) + "c"), []int{0, 1, 2}},
		{"between two oversize values", ex(bigA), ex(bigB), []int{2}},
		{"closed on oversize ends", in(bigA), in(bigC), []int{0, 2}},
		{"oversize lower bound", ex(bigC), nil, []int{1, 3, 4, 5}},
		{"oversize upper bound", nil, ex(bigA), nil},
		{"threshold pair", in(edgeInline), in(edgeOver), []int{3, 4}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := seekRange(ctx, p, tc.lo, tc.hi, s)
			if err != nil {
				t.Fatal(err)
			}
			var want []uint64
			for _, i := range tc.want {
				want = append(want, ids[i])
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}
