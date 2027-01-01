package query_test

// range_numeric_order_test.go — black-box regression cover for [query.WithRange]
// under openCypher's single numeric order (task #2600).
//
// Before #2600 the predicate required the stored value and BOTH bounds to share
// a PropertyValue kind. That made the scan arm disagree with the index-served
// arm, with the Cypher engine, and with the specification: openCypher orders
// INTEGER and FLOAT in one numeric order — the only off-diagonal entry of the
// comparability matrix in the normative CIP "Comparability and Orderability",
// pinned by the TCK in expressions/comparison/Comparison2.feature ("Comparing
// across types yields null, except numbers") and Comparison1.feature
// ("1 = 1.0" is true).
//
// Every case below is asserted over the CROSS PRODUCT of
//
//   - four index shapes: none, the engine-shaped float64 numeric companion, an
//     int64-keyed btree (no longer consulted since #2600), and a string-keyed
//     btree; and
//   - two query shapes: Vertex(label, pred) — where a covering index may serve
//     the predicate — and Vertex(label).Vertex(pred), where labelsInPreds is
//     empty so no index can be used and the per-node comparison always runs.
//
// All eight arms must return the SAME set, and that set is stated explicitly
// rather than derived from one of the arms, so the test cannot pass by two
// broken arms agreeing.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	rnLabel = "Sensor"
	rnProp  = "v"
)

// The large-integer values the openCypher TCK uses to forbid a float64
// promotion: rnBigAbove and rnBigBelow are distinct integers that both round to
// rnPow62, so an implementation that widens the integer conflates all three.
const (
	rnPow62    int64 = 4611686018427387904 // 2^62, exactly representable
	rnBigAbove int64 = 4611686018427387905 // 2^62 + 1
	rnBigBelow int64 = 4611686018427387900 // 2^62 - 4
)

// buildMixedValueGraph builds a :Sensor directory whose `v` property carries a
// deliberately mixed set of values: integers and floats that must compare in one
// numeric order, the three large integers that share a float64 key, a NaN, a
// string, a bool, and a node with no `v` at all.
func buildMixedValueGraph(tb testing.TB) (*lpg.Graph[string, int64], *csr.CSR[int64]) {
	tb.Helper()
	g := lpgtest.StringInt64(tb)
	values := []struct {
		key string
		v   lpg.PropertyValue
	}{
		{"i5", lpg.Int64Value(5)},
		{"i6", lpg.Int64Value(6)},
		{"f5", lpg.Float64Value(5)},
		{"f55", lpg.Float64Value(5.5)},
		{"pow62", lpg.Int64Value(rnPow62)},
		{"bigAbove", lpg.Int64Value(rnBigAbove)},
		{"bigBelow", lpg.Int64Value(rnBigBelow)},
		{"nan", lpg.Float64Value(math.NaN())},
		{"str5", lpg.StringValue("5")},
		{"yes", lpg.BoolValue(true)},
	}
	for _, e := range values {
		if err := g.SetNodeLabel(e.key, rnLabel); err != nil {
			tb.Fatalf("SetNodeLabel %s: %v", e.key, err)
		}
		if err := g.SetNodeProperty(e.key, rnProp, e.v); err != nil {
			tb.Fatalf("SetNodeProperty %s: %v", e.key, err)
		}
	}
	// A labelled node with NO `v`: every bound test over an absent property must
	// be false, on both the seek and the scan arm.
	if err := g.SetNodeLabel("bare", rnLabel); err != nil {
		tb.Fatalf("SetNodeLabel bare: %v", err)
	}
	return g, lpgtest.CSR(tb, g)
}

// rnIndexShapes are the index configurations every case is run against: no index
// (the per-node comparison alone) and a paged property index on (rnLabel, rnProp),
// which [query.StorePattern] seeks to narrow the working set before the
// same per-node comparison. Both must give the identical answer. The retired
// in-memory engine's hash and btree shapes (exact versus superset seeks) have
// no paged counterpart: one ordered tree serves every kind (D10a).
var rnIndexShapes = []struct {
	name   string
	attach func(testing.TB, *lpg.Graph[string, int64])
}{
	{name: "no-index", attach: nil},
	{name: "paged-property-index", attach: func(tb testing.TB, g *lpg.Graph[string, int64]) {
		attachPagedIndex(tb, g, rnLabel, rnProp)
	}},
}

func TestWithRange_UnifiedNumericOrder(t *testing.T) {
	t.Parallel()

	// Precondition: the three large integers must really share one float64 key,
	// or the boundary cases below would not discriminate a promoting comparison.
	if float64(rnBigAbove) != float64(rnPow62) || float64(rnBigBelow) != float64(rnPow62) {
		t.Fatalf("premise broken: %d, %d and %d no longer share a float64 key",
			rnBigAbove, rnBigBelow, rnPow62)
	}

	nan := lpg.Float64Value(math.NaN())
	cases := []struct {
		name   string
		lo, hi lpg.PropertyValue
		want   []string
	}{
		// One numeric order: a float bound matches an integer value and back.
		{"float point over mixed numerics", lpg.Float64Value(5), lpg.Float64Value(5),
			[]string{"f5", "i5"}},
		{"int point over mixed numerics", lpg.Int64Value(5), lpg.Int64Value(5),
			[]string{"f5", "i5"}},
		{"float window over mixed numerics", lpg.Float64Value(5), lpg.Float64Value(6),
			[]string{"f5", "f55", "i5", "i6"}},

		// The two bound tests are INDEPENDENT, so the bounds need not share a
		// kind (CIP "Comparability and Orderability": each comparison stands on
		// its own).
		{"mixed bounds int lo / float hi", lpg.Int64Value(5), lpg.Float64Value(5.5),
			[]string{"f5", "f55", "i5"}},
		{"mixed bounds float lo / int hi", lpg.Float64Value(5.5), lpg.Int64Value(6),
			[]string{"f55", "i6"}},

		// EXACT above 2^53: the three large integers share a float64 key, so only
		// an exact comparison can separate them.
		{"float bound at 2^62", lpg.Float64Value(float64(rnPow62)), lpg.Float64Value(float64(rnPow62)),
			[]string{"pow62"}},
		{"int bound at 2^62+1", lpg.Int64Value(rnBigAbove), lpg.Int64Value(rnBigAbove),
			[]string{"bigAbove"}},
		{"int bound at 2^62-4", lpg.Int64Value(rnBigBelow), lpg.Int64Value(rnBigBelow),
			[]string{"bigBelow"}},
		{"int window spanning the three", lpg.Int64Value(rnBigBelow), lpg.Int64Value(rnBigAbove),
			[]string{"bigAbove", "bigBelow", "pow62"}},

		// NaN: every comparison against it is FALSE, never null, so nothing
		// matches — and the NaN-valued node matches no ordinary window either.
		{"NaN lower bound", nan, lpg.Float64Value(5), nil},
		{"NaN upper bound", lpg.Float64Value(5), nan, nil},
		{"NaN both bounds", nan, nan, nil},
		{"window that would contain NaN if it were ordered",
			lpg.Float64Value(math.Inf(-1)), lpg.Float64Value(math.Inf(1)),
			[]string{"bigAbove", "bigBelow", "f5", "f55", "i5", "i6", "pow62"}},

		// Strings order among themselves only: the string-valued node matches a
		// string window and no numeric one.
		{"string window", lpg.StringValue("1"), lpg.StringValue("9"), []string{"str5"}},

		// Cross-family bounds can never both hold, whatever the value.
		{"int lo / string hi", lpg.Int64Value(1), lpg.StringValue("9"), nil},
		{"string lo / float hi", lpg.StringValue("1"), lpg.Float64Value(9), nil},
	}

	nonEmpty := 0
	for _, tc := range cases {
		if len(tc.want) > 0 {
			nonEmpty++
		}
		for _, shape := range rnIndexShapes {
			t.Run(fmt.Sprintf("%s/%s", tc.name, shape.name), func(t *testing.T) {
				t.Parallel()
				g, c := buildMixedValueGraph(t)
				if shape.attach != nil {
					shape.attach(t, g)
				}
				eng := query.New(t, g, c)
				label := query.WithLabel[string, int64](rnLabel)
				pred := query.WithRange[string, int64](rnProp, tc.lo, tc.hi)

				// Arm 1: the predicate sits in the SAME Vertex call as the label,
				// so a covering index may serve it.
				seek := collectSorted(eng.Match().Vertex(label, pred))
				// Arm 2: a SECOND Vertex call that constrains no label, so no index
				// can serve it — the per-node comparison is the only path.
				scan := collectSorted(eng.Match().Vertex(label).Vertex(pred))

				want := append([]string(nil), tc.want...)
				sort.Strings(want)
				if !equalStrings(seek, want) {
					t.Fatalf("seek arm = %v, want %v", seek, want)
				}
				if !equalStrings(scan, want) {
					t.Fatalf("scan arm = %v, want %v", scan, want)
				}
			})
		}
	}
	if nonEmpty == 0 {
		t.Fatal("no case expects a non-empty answer; the whole table would be vacuous")
	}
}

// TestWithRange_RefusesBoundsWithoutAnOrder: a bound that no value compares with is an
// error, not an empty answer (rmp #4026).
func TestWithRange_RefusesBoundsWithoutAnOrder(t *testing.T) {
	testfw.Begin(t)
	g, _ := buildMixedValueGraph(t)
	one := lpg.Int64Value(1)
	for name, v := range map[string]lpg.PropertyValue{
		"bool":     lpg.BoolValue(true),
		"bytes":    lpg.BytesValue([]byte{9}),
		"list":     lpg.ListValue([]lpg.PropertyValue{one}),
		"time":     lpg.TimeValue(time.Unix(0, 0)),
		"duration": lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDuration, Days: 1}),
		"null":     {},
	} {
		for _, bounds := range [][2]lpg.PropertyValue{{v, v}, {one, v}, {v, one}} {
			if err := rangeErr(t, g, bounds[0], bounds[1]); !errors.Is(err, query.ErrUnorderedBound) {
				t.Errorf("%s: %v, want ErrUnorderedBound", name, err)
			}
		}
	}
}

// rangeErr returns the error of a pattern over g with the range [lo, hi].
func rangeErr(t *testing.T, g *lpg.Graph[string, int64], lo, hi lpg.PropertyValue) error {
	t.Helper()
	pg, ok := g.Backend().(*paged.Graph[string, int64])
	if !ok {
		t.Fatalf("backend %T is not the paged engine", g.Backend())
	}
	m, err := query.NewStore(pg).Match(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	m.Vertex(t.Context(), query.WithRange[string, int64](rnProp, lo, hi))
	err = m.Err()
	m.Close()
	return err
}

// TestWithRange_AbsentPropertyNeverMatches pins that the labelled node with no
// `v` property is excluded on every arm. It is separate from the table because
// the assertion is about a node that appears in NO expected answer above, which
// is easy to satisfy by accident: here it is the ONLY node in the graph.
func TestWithRange_AbsentPropertyNeverMatches(t *testing.T) {
	t.Parallel()

	g := lpgtest.StringInt64(t)
	if err := g.SetNodeLabel("bare", rnLabel); err != nil {
		t.Fatalf("SetNodeLabel: %v", err)
	}
	c := lpgtest.CSR(t, g)
	eng := query.New(t, g, c)
	label := query.WithLabel[string, int64](rnLabel)

	// The label alone must find it, or the negative result below is vacuous.
	if all := collectSorted(eng.Match().Vertex(label)); len(all) != 1 || all[0] != "bare" {
		t.Fatalf("the label seed found %v, want [bare]; the range assertion would be vacuous", all)
	}
	pred := query.WithRange[string, int64](rnProp, lpg.Int64Value(math.MinInt64), lpg.Int64Value(math.MaxInt64))
	if got := collectSorted(eng.Match().Vertex(label, pred)); len(got) != 0 {
		t.Fatalf("a node with no %q property matched the widest possible range: %v", rnProp, got)
	}
}

// attachPagedIndex creates an ONLINE paged property index on (label, prop)
// over g's store.
func attachPagedIndex(tb testing.TB, g *lpg.Graph[string, int64], label, prop string) {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[string, int64])
	if !ok {
		tb.Fatalf("backend %T is not the paged engine", g.Backend())
	}
	_, err := pg.CreateIndex(context.Background(), paged.IndexSpec{
		Name: label + "_" + prop, Token: label, PropKey: prop, Entity: record.SchemaNodes, Kind: 2,
	})
	if err != nil {
		tb.Fatalf("CreateIndex(%s, %s): %v", label, prop, err)
	}
}

// collectSorted returns p's keys, sorted.
func collectSorted(p *query.Pattern[string, int64]) []string {
	got := p.Collect()
	sort.Strings(got)
	return got
}

// equalStrings reports whether a and b hold the same strings in the same
// order.
func equalStrings(a, b []string) bool { return slices.Equal(a, b) }
