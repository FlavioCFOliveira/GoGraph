package cypher

// typed_filter_hint_3346_test.go — the single-key position memo (rmp #3346) on
// the cypher side: the typed chunk leaf's memo, and a lazy node whose
// expression reads one property.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// wideContracts builds n :Contract nodes of one key set of twelve keys (wide
// bags), with year and price varying, and returns their ids.
func wideContracts(t *testing.T, n int) (*lpg.Graph[string, float64], *Engine, []graph.NodeID) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	mustRun(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS j CREATE (:Contract {price: toFloat(j * 997 %% 2000), year: 2010 + j %% 4, "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})", n))
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	return g, eng, ids
}

// boxRead reads key 0 of group 0 of b's state for node id, one row, exactly as
// [typedPred.chunkPredicate] reads a leaf: through the state when it is free,
// directly when another goroutine holds it.
func boxRead(b *propRowReadsBox, view *lpg.ReadView[string, float64], key string, id graph.NodeID) (lpg.PropertyScalar, bool) {
	r := b.take()
	if r == nil {
		return view.NodePropertyScalarByID(id, key)
	}
	sv, ok := r.read(view, 0, 0, id)
	b.give(r)
	return sv, ok
}

// TestPropRowReadsBox_NoSearchAfterFirstRow is the counter test of the chunk
// leaf's memo (rmp #3346), now held by the per-row read state that replaced the
// per-leaf memo box (rmp #3351): one search on the first wide bag of a key set,
// none on the others, and every answer that of the unmemoised read.
func TestPropRowReadsBox_NoSearchAfterFirstRow(t *testing.T) {
	g, _, ids := wideContracts(t, 40)
	view := g.ReadAt(nil)
	for _, key := range []string{"price", "year", "missing-key", "f6"} {
		b := newPropRowReadsBox([]readGroupSpec{{keys: []string{key}}})
		for _, id := range ids {
			got, gotOK := boxRead(b, view, key, id)
			want, wantOK := view.NodePropertyScalarByID(id, key)
			if gotOK != wantOK || got != want {
				t.Fatalf("key %q node %d: memo (%+v, %v), direct (%+v, %v)", key, id, got, gotOK, want, wantOK)
			}
		}
		wantSearches := 1
		if key == "missing-key" {
			wantSearches = 0 // never interned: no bag is searched
		}
		if s := b.own.groups[0].hint.Searches; s != wantSearches {
			t.Fatalf("key %q: %d searches over %d rows, want %d", key, s, len(ids), wantSearches)
		}
	}
}

// TestPropRowReadsBox_Concurrent checks under -race that the read state is lent
// to one goroutine at a time and that a caller that finds it taken reads
// correctly.
func TestPropRowReadsBox_Concurrent(t *testing.T) {
	g, _, ids := wideContracts(t, 16)
	view := g.ReadAt(nil)
	b := newPropRowReadsBox([]readGroupSpec{{keys: []string{"price"}}})
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for w := range 4 {
		wg.Go(func() {
			for r := range 400 {
				id := ids[(r*5+w)%len(ids)]
				got, gotOK := boxRead(b, view, "price", id)
				want, wantOK := view.NodePropertyScalarByID(id, "price")
				if gotOK != wantOK || got != want {
					select {
					case errs <- fmt.Sprintf("node %d: memo (%+v, %v), direct (%+v, %v)", id, got, gotOK, want, wantOK):
					default:
					}
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if b.idle.Load() != b.own {
		t.Fatal("the read state was not returned to its box")
	}
}

// TestQ027Shape_MatchesReference runs portal-base Q027 through the columnar
// filter and compares it with the same filter written so that no typed leaf
// applies, over prices of two kinds, missing prices and a missing year.
func TestQ027Shape_MatchesReference(t *testing.T) {
	t.Parallel()
	_, eng, _ := wideContracts(t, 300)
	mustRun(t, eng, "UNWIND range(1, 20) AS j CREATE (:Contract {price: j * 100, year: 2011, "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})")
	mustRun(t, eng, "UNWIND range(1, 20) AS j CREATE (:Contract {year: 2011, f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8})")
	mustRun(t, eng, "UNWIND range(1, 20) AS j CREATE (:Contract {price: toFloat(j * 50), f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8})")
	for _, year := range []int{2010, 2011, 2013} {
		for _, band := range [][2]float64{{0, 500}, {500, 1500}, {1500, 1e12}} {
			q := fmt.Sprintf("MATCH (c:Contract) WHERE c.price >= %v AND c.price < %v AND c.year = %d RETURN count(c) AS n, sum(c.price) AS s", band[0], band[1], year)
			ref := fmt.Sprintf("MATCH (c:Contract) WITH c, c.price AS p, c.year AS y WHERE p >= %v AND p < %v AND y = %d RETURN count(c) AS n, sum(c.price) AS s", band[0], band[1], year)
			got, want := runRows(t, eng, q), runRows(t, eng, ref)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %v, reference %v", q, got, want)
			}
		}
	}
}

// TestNodePropPrefetch_SingleKeyReadOnUse pins the single-key batch of a lazy
// node (rmp #3346): it reads nothing until the expression asks, then reads
// through the slot's memo — one search on the first wide bag and none after —
// and answers NodeProperty and NodeDateProperty exactly as the shared resolver
// does.
func TestNodePropPrefetch_SingleKeyReadOnUse(t *testing.T) {
	g, eng, ids := wideContracts(t, 30)
	mustRun(t, eng, "MATCH (c:Contract) WHERE c.f6 % 3 = 0 SET c.d = date('2012-01-01') + duration({days: c.f6})")
	view := g.ReadAt(nil)
	shared := lazyNodeResolver{g: view}
	for _, key := range []string{"price", "d", "missing-key"} {
		keys := []string{key}
		var p nodePropPrefetch
		for row, id := range ids {
			p.fill(view, uint64(id), keys)
			if p.filled {
				t.Fatal("a single-key batch was read before use")
			}
			if row%5 == 4 {
				continue // a row whose expression does not reach the read
			}
			got, gotOK := p.NodeProperty(uint64(id), key)
			want, wantOK := shared.NodeProperty(uint64(id), key)
			if gotOK != wantOK || (wantOK && !expr.Equivalent(got, want)) {
				t.Fatalf("key %q node %d: batch (%v, %v), shared (%v, %v)", key, id, got, gotOK, want, wantOK)
			}
			gd, gIs, gp := p.NodeDateProperty(uint64(id), key)
			wd, wIs, wp := shared.NodeDateProperty(uint64(id), key)
			if gd != wd || gIs != wIs || gp != wp {
				t.Fatalf("key %q node %d: batch date (%d, %v, %v), shared (%d, %v, %v)", key, id, gd, gIs, gp, wd, wIs, wp)
			}
		}
		// d was interned after the other keys, so it sorts last in every bag
		// that holds it and after every key of a bag that does not: one search
		// finds its position for both key sets. A key never interned is never
		// searched for.
		want := 1
		if key == "missing-key" {
			want = 0
		}
		if p.hint.Searches != want {
			t.Fatalf("key %q: %d searches over %d rows, want %d", key, p.hint.Searches, len(ids), want)
		}
	}
}

// TestNodePropPrefetch_SingleKeyMatchesSharedResolver is the property-based
// equivalence of the single-key batch with the shared resolver over narrow,
// wide and map-tier bags, a snapshot and the current view.
func TestNodePropPrefetch_SingleKeyMatchesSharedResolver(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := lpg.New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }()
		const universe = 24
		key := func(i int) string { return fmt.Sprintf("k%02d", i) }
		nNodes := rapid.IntRange(1, 6).Draw(rt, "nodes")
		ids := make([]graph.NodeID, nNodes)
		for ni := range nNodes {
			name := fmt.Sprintf("n%d", ni)
			if err := g.AddNode(name); err != nil {
				rt.Fatal(err)
			}
			width := rapid.SampledFrom([]int{0, 4, 12, universe}).Draw(rt, name+"/width")
			skip := rapid.IntRange(-1, universe-1).Draw(rt, name+"/skip")
			for i := range width {
				if i != skip {
					if err := g.SetNodeProperty(name, key(i), prefetchValue(rt, name+key(i))); err != nil {
						rt.Fatal(err)
					}
				}
			}
			ids[ni], _ = g.AdjList().Mapper().Lookup(name)
		}
		snap := g.BeginRead()
		defer g.EndRead(snap)
		if err := g.SetNodeProperty("n0", key(3), lpg.Int64Value(-7)); err != nil {
			rt.Fatal(err)
		}
		keys := []string{rapid.SampledFrom(append([]string{"never-set"}, key(3), key(5), key(11), key(23))).Draw(rt, "key")}
		var p nodePropPrefetch
		for _, view := range []*lpg.ReadView[string, float64]{g.ReadAt(snap), g.ReadAt(nil)} {
			shared := lazyNodeResolver{g: view}
			for row := range rapid.IntRange(1, 20).Draw(rt, "rows") {
				id := uint64(ids[rapid.IntRange(0, nNodes-1).Draw(rt, fmt.Sprintf("row%d/node", row))])
				p.fill(view, id, keys)
				got, gotOK := p.NodeProperty(id, keys[0])
				want, wantOK := shared.NodeProperty(id, keys[0])
				if gotOK != wantOK || (wantOK && (fmt.Sprintf("%T", got) != fmt.Sprintf("%T", want) || !expr.Equivalent(got, want))) {
					rt.Fatalf("row %d NodeProperty(%d, %q): batch (%v, %v), shared (%v, %v)", row, id, keys[0], got, gotOK, want, wantOK)
				}
			}
		}
	})
}

// TestPooledRowCtx_ArenaGrowthSharesNoSlotMemo is the regression test of a
// defect the single-key batch exposed (rmp #3346): growing a unit's lazy arena
// copied every slot by value, so the copy and the old slot — still in use by
// the row — shared the memo's and the batch's buffers, and a single-key read
// made on the old slot after the growth rewrote the copy's memo. The next row
// then read another key's value. Three rows on one unit: the first sizes a
// slot's memo for key A, the second binds that slot to key B and grows the
// arena before reading it, the third binds the slot to key A again.
func TestPooledRowCtx_ArenaGrowthSharesNoSlotMemo(t *testing.T) {
	g, _, ids := wideContracts(t, 4)
	view := g.ReadAt(nil)
	keysA, keysB := []string{"f6"}, []string{"price"}
	u := &pooledRowCtx{}
	check := func(row string, lz *expr.LazyNodeValue, id graph.NodeID, key string) {
		t.Helper()
		got := lz.Property(key)
		want, wantOK := lazyNodeResolver{g: view}.NodeProperty(uint64(id), key)
		if !wantOK || !expr.Equivalent(got, want) {
			t.Fatalf("%s: %q of node %d = %v, want %v", row, key, id, got, want)
		}
	}
	// Row 1: one variable, read: its slot's memo now answers key A.
	u.used = 0
	check("row 1", u.borrowPrefetched(uint64(ids[0]), view, keysA), ids[0], "f6")
	// Row 2: the slot is bound to key B; a second variable grows the arena
	// before the first is read.
	u.used = 0
	first := u.borrowPrefetched(uint64(ids[1]), view, keysB)
	second := u.borrowPrefetched(uint64(ids[2]), view, keysA)
	check("row 2", first, ids[1], "price")
	check("row 2", second, ids[2], "f6")
	// Row 3: the slot is bound to key A again.
	u.used = 0
	check("row 3", u.borrowPrefetched(uint64(ids[3]), view, keysA), ids[3], "f6")
}
