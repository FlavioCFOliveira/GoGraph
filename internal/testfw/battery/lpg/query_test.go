package lpg_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// queryPool is the stored-value pool of the query graph: the boundary values
// of the documented comparison rules (exact INTEGER × FLOAT, NaN, ±Inf, two
// int64 values that round to the same float64), plus kinds that compare with
// nothing.
func queryPool() []lpg.PropertyValue {
	t0 := time.Unix(1_700_000_000, 0).UTC()
	return []lpg.PropertyValue{
		lpg.Int64Value(-3), lpg.Int64Value(-1), lpg.Int64Value(0), lpg.Int64Value(2), lpg.Int64Value(3),
		lpg.Int64Value(4611686018427387905), lpg.Int64Value(4611686018427387900), lpg.Int64Value(math.MaxInt64), lpg.Int64Value(math.MinInt64),
		lpg.Float64Value(-1.5), lpg.Float64Value(0), lpg.Float64Value(math.Copysign(0, -1)), lpg.Float64Value(2), lpg.Float64Value(2.5),
		lpg.Float64Value(math.NaN()), lpg.Float64Value(math.Inf(1)), lpg.Float64Value(math.Inf(-1)), lpg.Float64Value(1 << 62), lpg.Float64Value(9.223372036854775807e18),
		lpg.StringValue(""), lpg.StringValue("a"), lpg.StringValue("ab"), lpg.StringValue("b"), lpg.StringValue("\xff"),
		lpg.BoolValue(false), lpg.BoolValue(true),
		lpg.BytesValue([]byte{1}), lpg.BytesValue([]byte{1, 2}),
		lpg.TimeValue(t0), lpg.TimeValue(t0.Add(time.Second)),
		lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDate, Days: 0}), lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDate, Days: 19000}),
		lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalLocalTime, Nanos: 3_600_000_000_000}),
		lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDuration, Days: 1}),
		lpg.PointValue(lpg.Point{SRID: 7203, X: 1, Y: 2}),
		lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1)}),
	}
}

// isNum reports whether v is an INTEGER or a FLOAT.
func isNum(v lpg.PropertyValue) bool {
	return v.Kind() == lpg.PropInt64 || v.Kind() == lpg.PropFloat64
}

// numCmp compares two numbers exactly: an int64 is never widened to float64.
// ok is false when either is NaN.
func numCmp(a, b lpg.PropertyValue) (int, bool) {
	toBig := func(v lpg.PropertyValue) (*big.Float, bool) {
		if i, ok := v.Int64(); ok {
			return new(big.Float).SetInt64(i), true
		}
		f, _ := v.Float64()
		if math.IsNaN(f) {
			return nil, false
		}
		return new(big.Float).SetFloat64(f), true
	}
	x, okX := toBig(a)
	y, okY := toBig(b)
	if !okX || !okY {
		return 0, false
	}
	return x.Cmp(y), true
}

// modelEqual is WithProperty's documented equality: INTEGER and FLOAT one
// numeric kind compared exactly, NaN equal to nothing, STRING, BOOLEAN,
// BYTES, TIME and points equal within their own kind, temporals by instant, lists by
// element, every other pair unequal.
func modelEqual(stored, want lpg.PropertyValue) bool {
	if isNum(stored) && isNum(want) {
		c, ok := numCmp(stored, want)
		return ok && c == 0
	}
	if stored.Kind() != want.Kind() {
		return false
	}
	switch want.Kind() {
	case lpg.PropString:
		a, _ := stored.String()
		b, _ := want.String()
		return a == b
	case lpg.PropBool:
		a, _ := stored.Bool()
		b, _ := want.Bool()
		return a == b
	case lpg.PropBytes:
		a, _ := stored.Bytes()
		b, _ := want.Bytes()
		return bytes.Equal(a, b)
	case lpg.PropTime:
		a, _ := stored.Time()
		b, _ := want.Time()
		return a.Equal(b)
	case lpg.PropPoint:
		a, _ := stored.Point()
		b, _ := want.Point()
		return a == b
	case lpg.PropTemporal:
		a, _ := stored.Temporal()
		b, _ := want.Temporal()
		return instantOf(a) == instantOf(b)
	case lpg.PropList:
		a, _ := stored.List()
		b, _ := want.List()
		return slices.EqualFunc(a, b, modelEqual)
	}
	return false
}

// modelCmp is WithRange's documented comparability: STRING byte-wise,
// numbers exactly, temporals of one ordered kind by CompareTemporal; ok is
// false for every other pair and for a NaN operand.
func modelCmp(a, b lpg.PropertyValue) (int, bool) {
	switch {
	case isNum(a) && isNum(b):
		return numCmp(a, b)
	case a.Kind() == lpg.PropString && b.Kind() == lpg.PropString:
		x, _ := a.String()
		y, _ := b.String()
		return strings.Compare(x, y), true
	case a.Kind() == lpg.PropTemporal && b.Kind() == lpg.PropTemporal:
		x, _ := a.Temporal()
		y, _ := b.Temporal()
		return lpg.CompareTemporal(x, y)
	}
	return 0, false
}

// qnode is a node of the query model.
type qnode struct {
	labels map[string]bool
	props  map[string]lpg.PropertyValue
}

// qpred is one drawn predicate and its model evaluation.
type qpred struct {
	desc  string
	pred  query.Predicate[string, float64]
	match func(n *qnode) bool
}

// drawPred draws a WithLabel, WithProperty or WithRange predicate.
func drawPred(r *rand.Rand, pool []lpg.PropertyValue) qpred {
	key := testfw.Pick(r, []string{"p", "q"})
	switch r.IntN(3) {
	case 0:
		l := testfw.Pick(r, []string{"A", "B", "C", "Z"})
		return qpred{"label " + l, query.WithLabel[string, float64](l), func(n *qnode) bool { return n.labels[l] }}
	case 1:
		v := testfw.Pick(r, pool)
		return qpred{fmt.Sprintf("%s = %s", key, render(v)), query.WithProperty[string, float64](key, v), func(n *qnode) bool {
			sv, ok := n.props[key]
			return ok && modelEqual(sv, v)
		}}
	default:
		// WithRange refuses a bound without an order.
		bounds := slices.DeleteFunc(slices.Clone(pool), func(v lpg.PropertyValue) bool {
			_, self := modelCmp(v, v)
			f, isFloat := v.Float64()
			return !self && !(isFloat && math.IsNaN(f))
		})
		lo, hi := testfw.Pick(r, bounds), testfw.Pick(r, bounds)
		return qpred{fmt.Sprintf("%s in [%s, %s]", key, render(lo), render(hi)), query.WithRange[string, float64](key, lo, hi), func(n *qnode) bool {
			sv, ok := n.props[key]
			if !ok {
				return false
			}
			c1, ok1 := modelCmp(sv, lo)
			c2, ok2 := modelCmp(sv, hi)
			return ok1 && ok2 && c1 >= 0 && c2 <= 0
		}}
	}
}

// foreignPred is a Predicate not built by the query package.
type foreignPred struct{}

func (foreignPred) Match(*lpg.Graph[string, float64], graph.NodeID) bool { return true }

// TestStorePatternModel populates a storetest store with nodes carrying random
// labels and properties from queryPool and random relationships — with a
// property index on (:A, p) half the time — and checks random StorePattern
// chains of Vertex and Out against the model: Collect and Cardinality equal
// the model's answer, NodeIDs ascend; every drawn predicate's Match agrees
// with the model on every node; a foreign predicate latches
// ErrUnsupportedPredicate; a step after Close latches ErrPatternClosed.
func TestStorePatternModel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := ctxFor(t)
	s := storetest.Open[string, float64](t, env)
	defer func() {
		if err := s.Close(ctx); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	g, pg := s.Opened().Graph(), s.Graph()
	pool := queryPool()
	nodes := map[string]*qnode{}
	out := map[string][]string{}
	n := testfw.AtLeast(r, 60)
	if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
		wv := g.Writer(tx)
		for i := range n {
			k := fmt.Sprintf("n%03d", i)
			qn := &qnode{labels: map[string]bool{}, props: map[string]lpg.PropertyValue{}}
			nodes[k] = qn
			if err := wv.AddNode(k); err != nil {
				return err
			}
			for _, l := range []string{"A", "B", "C"} {
				if r.IntN(2) == 0 {
					qn.labels[l] = true
					if err := wv.SetNodeLabel(k, l); err != nil {
						return err
					}
				}
			}
			for _, p := range []string{"p", "q"} {
				if r.IntN(4) > 0 {
					v := testfw.Pick(r, pool)
					qn.props[p] = v
					if err := wv.SetNodeProperty(k, p, v); err != nil {
						return err
					}
				}
			}
		}
		for range 2 * n {
			src, dst := fmt.Sprintf("n%03d", r.IntN(n)), fmt.Sprintf("n%03d", r.IntN(n))
			out[src] = append(out[src], dst)
			if err := wv.AddEdgeLabeledWithProperty(src, dst, 1, "R", "w", lpg.Int64Value(1)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("populate: %v", err)
	}
	if r.IntN(2) == 0 {
		if _, err := pg.CreateIndex(ctx, paged.IndexSpec{Name: "ap", Token: "A", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
			t.Fatalf("CreateIndex (:A, p): %v", err)
		}
		env.AddNote("index on (:A, p)")
	}
	ids := map[graph.NodeID]string{}
	v, err := g.View(ctx)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	for id, k := range v.Nodes(ctx) {
		ids[id] = k
	}
	if err := v.Err(); err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	v.Close()
	eng := query.NewStore(pg)
	// open is the pattern in use: a failing check closes it before the store
	// closes (deferred calls run last-in first-out), so its snapshot does not
	// hold the store's Close.
	var open *query.StorePattern[string, float64]
	defer func() {
		if open != nil {
			open.Close()
		}
	}()
	for q := range testfw.AtLeast(r, 150) {
		set := map[string]bool{}
		for k := range nodes {
			set[k] = true
		}
		p, err := eng.Match(ctx)
		if err != nil {
			t.Fatalf("query %d: Match: %v", q, err)
		}
		open = p
		var desc []string
		for step := range 1 + r.IntN(3) {
			if step > 0 {
				p.Out(ctx)
				desc = append(desc, "out")
				next := map[string]bool{}
				for k := range set {
					for _, d := range out[k] {
						next[d] = true
					}
				}
				set = next
			}
			np := r.IntN(3)
			preds := make([]query.Predicate[string, float64], 0, np)
			stepDesc := make([]string, 0, np)
			for range np {
				qp := drawPred(r, pool)
				preds = append(preds, qp.pred)
				stepDesc = append(stepDesc, qp.desc)
				for k := range set {
					if !qp.match(nodes[k]) {
						delete(set, k)
					}
				}
				for id, k := range ids {
					if q >= 20 {
						break // Match is checked on every node for the first 20 queries
					}
					if got := qp.pred.Match(g, id); got != qp.match(nodes[k]) {
						t.Fatalf("query %d: %s.Match(%s) = %v, model %v (props {%s}, labels %v)", q, qp.desc, k, got, !got, renderProps(nodes[k].props), nodes[k].labels)
					}
				}
			}
			p.Vertex(ctx, preds...)
			desc = append(desc, "vertex("+strings.Join(stepDesc, " AND ")+")")
		}
		got, err := p.Collect(ctx)
		if err != nil {
			t.Fatalf("query %d %v: Collect: %v", q, desc, err)
		}
		slices.Sort(got)
		want := slices.Sorted(maps.Keys(set))
		if !slices.Equal(got, want) {
			t.Fatalf("query %d %v:\ngot   %v\nmodel %v", q, desc, got, want)
		}
		if c, err := p.Cardinality(); err != nil || c != uint64(len(want)) {
			t.Fatalf("query %d %v: Cardinality %d (%v), model %d", q, desc, c, err, len(want))
		}
		prev, first := uint64(0), true
		for id := range p.NodeIDs() {
			if !first && id <= prev {
				t.Fatalf("query %d: NodeIDs yields %d after %d", q, id, prev)
			}
			prev, first = id, false
		}
		p.Close()
	}
	p, err := eng.Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	open = p
	p.Vertex(ctx, query.WithLabel[string, float64]("A"), foreignPred{})
	if _, err := p.Collect(ctx); !errors.Is(err, query.ErrUnsupportedPredicate) {
		t.Fatalf("a foreign predicate: Collect error %v, want ErrUnsupportedPredicate", err)
	}
	p.Close()
	p, err = eng.Match(ctx)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	p.Close()
	p.Vertex(ctx)
	if err := p.Err(); !errors.Is(err, query.ErrPatternClosed) {
		t.Fatalf("Vertex after Close: Err %v, want ErrPatternClosed", err)
	}
}
