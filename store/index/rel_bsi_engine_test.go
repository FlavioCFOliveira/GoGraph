package index_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Relationship indexes and BSI over the paged engine (task 3502, proving
// tasks 3439 and 3440): the paged RelCursor and the BSI operations served by
// range scans return what the current engine's graph/index/relprop and
// graph/index/bsi return on the same data, their documented supersets
// (float64 projection, inclusive bounds, non-integers in BSI ranges)
// filtered out.

const (
	kindRelHash  = 3 // cypher.IndexKind relationship hash
	kindRelBTree = 4 // cypher.IndexKind relationship btree
	kindBSI      = 6 // cypher.IndexKind BSI
)

// relModel is one relationship as the model holds it.
type relModel struct {
	start, end uint64
	typ        string
	val        value.PropertyValue // zero Kind: no property w
}

// genRelValue draws the property value of a relationship: the kinds relprop
// projects (numbers, strings) plus a boolean it does not index.
func genRelValue(t *rapid.T, label string) value.PropertyValue {
	switch rapid.IntRange(0, 6).Draw(t, label+"k") {
	case 0, 1:
		return value.Int64Value(rapid.SampledFrom(genInts).Draw(t, label+"i"))
	case 2, 3:
		return value.Float64Value(rapid.SampledFrom(genFlts).Draw(t, label+"f"))
	case 4, 5:
		return value.StringValue(rapid.SampledFrom(genStrs).Draw(t, label+"s"))
	}
	return value.BoolValue(true)
}

// relRef builds the current engine's relationship indexes over the model:
// a btree property index of (typ, w) and the LOOKUP index, fed through their
// resolver exactly as the engine's fan-out feeds them. Handles are id+1
// (0 is "no handle").
func relRef(rels map[uint64]relModel, typ string) (prop, lookup *relprop.Index) {
	resolve := func(s, e graph.NodeID, _ string, fn func(relprop.Instance)) {
		for id, r := range rels {
			if graph.NodeID(r.start) != s || graph.NodeID(r.end) != e {
				continue
			}
			in := relprop.Instance{Handle: id + 1, Types: []string{r.typ}}
			if r.val.Kind() != 0 {
				in.Value, in.HasValue = r.val, true
			}
			fn(in)
		}
	}
	project := func(v any) (string, float64, bool, bool) {
		pv, ok := v.(value.PropertyValue)
		if !ok {
			return "", 0, false, false
		}
		if s, ok := pv.String(); ok && pv.Kind() == value.PropString {
			return s, 0, true, true
		}
		if f, ok := projectNumeric(pv); ok {
			return "", f, false, true
		}
		return "", 0, false, false
	}
	prop = relprop.New(relprop.KindBTree, relprop.Binding{Type: typ, Property: "w", Project: project, Resolve: resolve, TypeID: 1, PropertyID: 2})
	lookup = relprop.New(relprop.KindLookup, relprop.Binding{Resolve: resolve})
	seen := map[[2]uint64]bool{}
	for _, r := range rels {
		pair := [2]uint64{r.start, r.end}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		prop.Reconcile(graph.NodeID(r.start), graph.NodeID(r.end), resolve)
		lookup.Reconcile(graph.NodeID(r.start), graph.NodeID(r.end), resolve)
	}
	return prop, lookup
}

// relHits collects a RelCursor's hits sorted by id and closes it.
func relHits(c *index.RelCursor) ([]index.RelHit, error) {
	defer c.Close()
	var out []index.RelHit
	for c.Next() {
		out = append(out, c.Hit())
	}
	slices.SortFunc(out, func(a, b index.RelHit) int { return int(a.ID) - int(b.ID) })
	return out, c.Err()
}

// oldHits converts relprop hits to the paged form (handle id+1 → id), keeping
// those whose model value satisfies keep (nil keeps all), sorted.
func oldHits(hs []relprop.Hit, rels map[uint64]relModel, tok uint32, keep func(value.PropertyValue) bool) []index.RelHit {
	var out []index.RelHit
	seen := map[uint64]bool{}
	for _, h := range hs {
		id := h.Handle - 1
		r := rels[id]
		if seen[id] || (keep != nil && !keep(r.val)) {
			continue
		}
		seen[id] = true
		out = append(out, index.RelHit{ID: id, Start: uint64(h.Start), End: uint64(h.End), Type: tok})
	}
	slices.SortFunc(out, func(a, b index.RelHit) int { return int(a.ID) - int(b.ID) })
	return out
}

// TestRelIndexParity is the rapid parity test of the relationship indexes:
// random relationships of two types (parallel edges and loops included) with
// a property w are written, some changed or deleted, then a relationship
// btree index on (type, w) is built. Equality and range seeks through
// RelCursor return the relprop answer filtered to exact openCypher matches
// (endpoints included), and LOOKUP returns relprop's SeekType answer.
func TestRelIndexParity(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	var iter atomic.Int64
	rapid.Check(t, func(rt *rapid.T) {
		n := iter.Add(1)
		typ, other := fmt.Sprintf("T%d", n), fmt.Sprintf("U%d", n)
		nodes := make([]uint64, 5)
		update(ctx, rt, g, func(tx *paged.Tx[int, float64]) error {
			for i := range nodes {
				var err error
				if nodes[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
					return err
				}
			}
			return nil
		})
		rels := map[uint64]relModel{}
		var ids []uint64
		count := rapid.IntRange(1, 20).Draw(rt, "rels")
		drawn := make([]relModel, count) // drawn outside the transaction: fn may re-run
		for i := range drawn {
			drawn[i] = relModel{
				start: rapid.SampledFrom(nodes).Draw(rt, fmt.Sprintf("s%d", i)),
				end:   rapid.SampledFrom(nodes).Draw(rt, fmt.Sprintf("e%d", i)),
				typ:   rapid.SampledFrom([]string{typ, typ, other}).Draw(rt, fmt.Sprintf("t%d", i)),
			}
			if rapid.IntRange(0, 4).Draw(rt, fmt.Sprintf("has%d", i)) > 0 {
				drawn[i].val = genRelValue(rt, fmt.Sprintf("v%d", i))
			}
		}
		update(ctx, rt, g, func(tx *paged.Tx[int, float64]) error {
			clear(rels)
			ids = ids[:0]
			for _, r := range drawn {
				var props []paged.Property
				if r.val.Kind() != 0 {
					props = []paged.Property{{Key: "w", Value: r.val}}
				}
				id, err := tx.CreateRel(ctx, r.start, r.end, r.typ, 0, props)
				if err != nil {
					return err
				}
				rels[id] = r
				ids = append(ids, id)
			}
			return nil
		})
		for c := range rapid.IntRange(0, 4).Draw(rt, "changes") {
			id := rapid.SampledFrom(ids).Draw(rt, fmt.Sprintf("c%d", c))
			r, live := rels[id]
			if !live {
				continue
			}
			op := rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("op%d", c))
			v := genRelValue(rt, fmt.Sprintf("cv%d", c))
			update(ctx, rt, g, func(tx *paged.Tx[int, float64]) error {
				switch op {
				case 0:
					return tx.SetRelProperty(ctx, id, "w", v)
				case 1:
					_, err := tx.RemoveRelProperty(ctx, id, "w")
					return err
				}
				return tx.DeleteRel(ctx, id)
			})
			switch op {
			case 0:
				r.val = v
				rels[id] = r
			case 1:
				r.val = value.PropertyValue{}
				rels[id] = r
			default:
				delete(rels, id)
			}
		}
		_, p := createIndex(ctx, rt, g, typ+"w", typ, "w", record.SchemaRelationships, kindRelBTree)
		tokID, ok, err := g.TokenIDs().RelType(ctx, typ)
		if err != nil || !ok {
			rt.Fatalf("rel type %s: %v %v", typ, ok, err)
		}
		tok := uint32(tokID) + 1
		s, done := newestSnapshot(ctx, rt, g)
		defer done()
		ref, lookupRef := relRef(rels, typ)

		var c index.RelCursor
		c.Lookup(ctx, g.Components().Indexes, tok, 0, math.MaxUint64, s)
		got, err := relHits(&c)
		if err != nil {
			rt.Fatalf("Lookup: %v", err)
		}
		if want := oldHits(lookupRef.SeekType(typ, nil), rels, tok, nil); !slices.Equal(got, want) {
			rt.Fatalf("Lookup = %v, relprop %v", got, want)
		}
		for q := range 5 {
			v := genRelValue(rt, fmt.Sprintf("probe%d", q))
			if err := c.SeekEqual(ctx, p, v, s); err != nil {
				rt.Fatalf("SeekEqual(%v): %v", v, err)
			}
			got, err := relHits(&c)
			if err != nil {
				rt.Fatalf("SeekEqual(%v): %v", v, err)
			}
			keep := func(x value.PropertyValue) bool { return x.Kind() != 0 && equalValues(x, v) }
			var old []relprop.Hit
			switch {
			case v.Kind() == value.PropString:
				sv, _ := v.String()
				old = ref.SeekString(sv, nil)
			case isNum(v):
				f, _ := projectNumeric(v)
				old = ref.SeekNumber(f, nil)
			default:
				old = nil // relprop does not index booleans
			}
			want := oldHits(old, rels, tok, keep)
			if v.Kind() == value.PropBool {
				want = nil
				for id, r := range rels {
					if r.typ == typ && keep(r.val) {
						want = append(want, index.RelHit{ID: id, Start: r.start, End: r.end, Type: tok})
					}
				}
				slices.SortFunc(want, func(a, b index.RelHit) int { return int(a.ID) - int(b.ID) })
			}
			if !slices.Equal(got, want) {
				rt.Fatalf("SeekEqual(%v) = %v, reference %v", v, got, want)
			}
		}
		for q := range 5 {
			lo, hi := genNumOrStrBounds(rt, q)
			if err := c.SeekRange(ctx, p, lo, hi, s); err != nil {
				rt.Fatalf("SeekRange: %v", err)
			}
			got, err := relHits(&c)
			if err != nil {
				rt.Fatalf("SeekRange: %v", err)
			}
			keep := func(x value.PropertyValue) bool { return x.Kind() != 0 && inRange(x, lo, hi) }
			var old []relprop.Hit
			if isNumBounds(lo, hi) {
				l, h := math.Inf(-1), math.Inf(1)
				if lo != nil {
					l, _ = projectNumeric(lo.Value)
				}
				if hi != nil {
					h, _ = projectNumeric(hi.Value)
				}
				old = ref.SeekNumberRange(l, h, nil)
			} else {
				var l, h string
				if lo != nil {
					l, _ = lo.Value.String()
				}
				if hi != nil {
					h, _ = hi.Value.String()
				}
				old = ref.SeekStringRange(l, h, hi == nil, nil)
			}
			if want := oldHits(old, rels, tok, keep); !slices.Equal(got, want) {
				rt.Fatalf("SeekRange(%v, %v) = %v, relprop (filtered) %v", lo, hi, got, want)
			}
			n, exact, err := p.CountRange(ctx, lo, hi, s, math.MaxUint64)
			if err != nil || !exact || n != uint64(len(got)) {
				rt.Fatalf("CountRange = %d, %v, %v; want %d", n, exact, err, len(got))
			}
		}
	})
}

// genNumOrStrBounds draws a numeric or a string range with at least one end.
func genNumOrStrBounds(t *rapid.T, q int) (lo, hi *index.Bound) {
	str := rapid.Bool().Draw(t, fmt.Sprintf("str%d", q))
	bound := func(name string) *index.Bound {
		var v value.PropertyValue
		if str {
			v = value.StringValue(rapid.SampledFrom(genStrs).Draw(t, name))
		} else if rapid.Bool().Draw(t, name+"int") {
			v = value.Int64Value(rapid.SampledFrom(genInts).Draw(t, name))
		} else {
			f := rapid.SampledFrom(genFlts).Draw(t, name)
			if math.IsNaN(f) {
				f = 0.5
			}
			v = value.Float64Value(f)
		}
		return &index.Bound{Value: v, Exclusive: rapid.Bool().Draw(t, name+"x")}
	}
	switch rapid.IntRange(0, 2).Draw(t, fmt.Sprintf("ends%d", q)) {
	case 0:
		return bound(fmt.Sprintf("lo%d", q)), nil
	case 1:
		return nil, bound(fmt.Sprintf("hi%d", q))
	}
	return bound(fmt.Sprintf("lo%d", q)), bound(fmt.Sprintf("hi%d", q))
}

// isNumBounds reports whether the set ends of a range are numeric.
func isNumBounds(lo, hi *index.Bound) bool {
	b := lo
	if b == nil {
		b = hi
	}
	return isNum(b.Value)
}

// TestRelIndexHashKindAndEndpoints proves that a relationship hash index (the
// planner's equality-only kind) is the same ordered tree, that hits carry
// the endpoints of the version the reader sees, and that a relationship
// deleted after a snapshot is still returned at that snapshot.
func TestRelIndexHashKindAndEndpoints(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "rh", "R", "w", record.SchemaRelationships, kindRelHash)
	var a, b, r1, r2 uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		if a, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		if b, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		if r1, err = tx.CreateRel(ctx, a, b, "R", 0, []paged.Property{{Key: "w", Value: iv(1)}}); err != nil {
			return err
		}
		r2, err = tx.CreateRel(ctx, b, b, "R", 0, []paged.Property{{Key: "w", Value: value.Float64Value(1)}})
		return err
	})
	old, closeOld := newestSnapshot(ctx, t, g)
	defer closeOld()
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { return tx.DeleteRel(ctx, r1) })
	cur, closeCur := newestSnapshot(ctx, t, g)
	defer closeCur()
	tok := p.Def().Token
	tests := []struct {
		name string
		s    mvcc.Snapshot
		want []index.RelHit
	}{
		{"before the delete", old, []index.RelHit{{ID: r1, Start: a, End: b, Type: tok}, {ID: r2, Start: b, End: b, Type: tok}}},
		{"after the delete", cur, []index.RelHit{{ID: r2, Start: b, End: b, Type: tok}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var c index.RelCursor
			if err := c.SeekEqual(ctx, p, iv(1), tc.s); err != nil {
				t.Fatal(err)
			}
			got, err := relHits(&c)
			if err != nil {
				t.Fatal(err)
			}
			slices.SortFunc(tc.want, func(x, y index.RelHit) int { return int(x.ID) - int(y.ID) })
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	var c index.RelCursor
	nodeIdx := index.PropIndex{} // a zero (node-less) index is not a relationship index
	if err := c.SeekEqual(ctx, &nodeIdx, iv(1), cur); err == nil {
		t.Fatal("RelCursor accepted an index that is not a relationship index")
	}
}

// TestBSIParity is the rapid parity test of BSI served by range scans (task
// 3440 DECISION 4711): over random node values under one label, every BSI
// operation of the current graph/index/bsi has its paged counterpart with the
// same answer — Range (a superset there) as SeekRange after the residual,
// RangeCount as CountRange, HasOthers as HasNonInt, Range+Sum/MinMax/Count as
// IntAggregate, and Count as an unbounded CountRange.
func TestBSIParity(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	var iter atomic.Int64
	rapid.Check(t, func(rt *rapid.T) {
		label := fmt.Sprintf("S%d", iter.Add(1))
		_, p := createIndex(ctx, rt, g, label, label, "v", record.SchemaNodes, kindBSI)
		vals := map[uint64]value.PropertyValue{}
		var outside []uint64 // nodes with the property but not the label
		type drawnNode struct {
			v        value.PropertyValue
			labelled bool
		}
		drawn := make([]drawnNode, rapid.IntRange(0, 24).Draw(rt, "n")) // outside the transaction: fn may re-run
		for i := range drawn {
			drawn[i].v = genRelValue(rt, fmt.Sprintf("v%d", i))
			if rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("int%d", i)) > 0 {
				drawn[i].v = value.Int64Value(rapid.Int64Range(-40, 40).Draw(rt, fmt.Sprintf("small%d", i)))
			}
			drawn[i].labelled = rapid.IntRange(0, 5).Draw(rt, fmt.Sprintf("lab%d", i)) > 0
		}
		update(ctx, rt, g, func(tx *paged.Tx[int, float64]) error {
			clear(vals)
			outside = outside[:0]
			for _, d := range drawn {
				v, labelled := d.v, d.labelled
				labels := []string{label}
				if !labelled {
					labels = nil
				}
				id, err := tx.CreateNode(ctx, labels, []paged.Property{{Key: "v", Value: v}})
				if err != nil {
					return err
				}
				if labelled {
					vals[id] = v
				} else {
					outside = append(outside, id)
				}
			}
			return nil
		})
		s, done := newestSnapshot(ctx, rt, g)
		defer done()
		ref, err := bsi.New(bsi.Binding{Label: label, Property: "v", LabelID: 1, PropertyID: 2,
			Project: func(any) bsi.State { return bsi.State{} }, Eligible: func(graph.NodeID) bool { return true },
			Current: func(graph.NodeID) bsi.State { return bsi.State{} }})
		if err != nil {
			rt.Fatal(err)
		}
		cand := roaring64.New()
		refIDs := make([]graph.NodeID, 0, len(vals))
		states := make([]bsi.State, 0, len(vals))
		for id, v := range vals {
			cand.Add(id)
			refIDs = append(refIDs, graph.NodeID(id))
			if i, ok := v.Int64(); ok {
				states = append(states, bsi.State{Kind: bsi.Int, V: i})
			} else {
				states = append(states, bsi.State{Kind: bsi.Other})
			}
		}
		ref.Load(refIDs, states)
		view := ref.View()

		hasOthers, err := p.HasNonInt(ctx, s)
		if err != nil || hasOthers != view.HasOthers(cand) {
			rt.Fatalf("HasNonInt = %v, %v; bsi HasOthers %v", hasOthers, err, view.HasOthers(cand))
		}
		all, exact, err := p.CountRange(ctx, nil, nil, s, math.MaxUint64)
		if err != nil || !exact || all != view.Count(cand) {
			rt.Fatalf("CountRange(all) = %d, %v, %v; bsi Count %d", all, exact, err, view.Count(cand))
		}
		lo := rapid.Int64Range(-50, 50).Draw(rt, "lo")
		hi := rapid.Int64Range(-50, 50).Draw(rt, "hi")
		agg, err := p.IntAggregate(ctx, lo, hi, s)
		if err != nil {
			rt.Fatal(err)
		}
		inRangeBM := view.Range(cand, lo, hi)
		sums := view.Sum(inRangeBM)
		if agg.Sums.Count != sums.Count || agg.Sums.Pos != index.U128(sums.Pos) || agg.Sums.Neg != index.U128(sums.Neg) {
			rt.Fatalf("IntAggregate(%d, %d) sums %+v, bsi %+v", lo, hi, agg.Sums, sums)
		}
		if mn, mx, ok := view.MinMax(inRangeBM); ok != (agg.Sums.Count > 0) || (ok && (mn != agg.Min || mx != agg.Max)) {
			rt.Fatalf("IntAggregate min/max %d/%d (count %d), bsi %d/%d %v", agg.Min, agg.Max, agg.Sums.Count, mn, mx, ok)
		}
		if view.Count(inRangeBM) != agg.Sums.Count {
			rt.Fatalf("IntAggregate count %d, bsi %d", agg.Sums.Count, view.Count(inRangeBM))
		}
		// Range seek: bsi's superset plus the residual equals the paged seek.
		loB := &index.Bound{Value: value.Float64Value(float64(lo) - 0.5)}
		hiB := &index.Bound{Value: value.Int64Value(hi)}
		got, err := seekRange(ctx, p, loB, hiB, s)
		if err != nil {
			rt.Fatal(err)
		}
		want := filterIDs(ref.Range(float64(lo)-0.5, float64(hi)).ToArray(), vals, func(v value.PropertyValue) bool { return inRange(v, loB, hiB) })
		if !slices.Equal(got, want) {
			rt.Fatalf("SeekRange(%v, %v) = %v, bsi (filtered) %v", loB, hiB, got, want)
		}
		budget := uint64(rapid.IntRange(0, 6).Draw(rt, "budget"))
		n, exact, err := p.CountRange(ctx, loB, hiB, s, budget)
		switch {
		case err != nil:
			rt.Fatal(err)
		case uint64(len(want)) <= budget && (!exact || n != uint64(len(want))):
			rt.Fatalf("CountRange budget %d = %d, %v; want exact %d", budget, n, exact, len(want))
		case uint64(len(want)) > budget && (exact || n != budget+1):
			rt.Fatalf("CountRange budget %d = %d, %v; want %d, false", budget, n, exact, budget+1)
		}
	})
}
