package indexconf

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Keys projects a raw property value (a value.PropertyValue carried in an
// index.Change or answered by an index.NodeState) to an index key. The suite
// derives its brute-force content through the same projection it hands the
// implementation, so the projection defines what is indexed and the index
// is checked against it.
type Keys[V any] struct {
	// Project returns the key of a raw value, ok false when the value is
	// absent or not indexed.
	Project func(v any) (V, bool)
	// Compare is the total order of the keys.
	Compare func(a, b V) int
	// Near returns a key adjacent to k that the model never produces by
	// itself, used to probe between and beside the indexed keys.
	Near func(k V) V
	// Name names the projection in subtest names and messages.
	Name string
	// Bounds are extreme keys probed by every check.
	Bounds []V
}

// StringKeys indexes string values; every other kind is not indexed.
func StringKeys() Keys[string] {
	return Keys[string]{
		Name: "string",
		Project: func(v any) (string, bool) {
			pv, ok := v.(value.PropertyValue)
			if !ok || pv.Kind() != value.PropString {
				return "", false
			}
			return pv.String()
		},
		Compare: cmp.Compare[string],
		Near:    func(k string) string { return k + "\x00" },
		Bounds:  []string{"", "\U0010FFFF\U0010FFFF"},
	}
}

// NumericKeys indexes integers and floats in one float64 order, as the
// engine's numeric index does; NaN is not indexed.
func NumericKeys() Keys[float64] {
	return Keys[float64]{
		Name: "numeric",
		Project: func(v any) (float64, bool) {
			pv, ok := v.(value.PropertyValue)
			if !ok {
				return 0, false
			}
			switch pv.Kind() {
			case value.PropInt64:
				i, _ := pv.Int64()
				return float64(i), true
			case value.PropFloat64:
				f, _ := pv.Float64()
				return f, !math.IsNaN(f)
			default:
				return 0, false
			}
		},
		Compare: cmp.Compare[float64],
		Near:    func(k float64) float64 { return math.Nextafter(k, math.Inf(1)) },
		Bounds:  []float64{math.Inf(-1), math.Inf(1), 0, math.MaxInt64},
	}
}

// keyContent is the content of a bound node index: node → key, for the live
// nodes carrying LabelA whose PropX projects to a key.
type keyContent[V any] map[graph.NodeID]V

func expectKeys[V any](keys Keys[V]) func(st *state) keyContent[V] {
	return func(st *state) keyContent[V] {
		c := keyContent[V]{}
		for id, n := range st.nodes {
			if !n.has(labelA) {
				continue
			}
			if pv, ok := n.props[propX]; ok {
				if k, ok := keys.Project(pv); ok {
					c[id] = k
				}
			}
		}
		return c
	}
}

// group is one distinct key and its sorted nodes.
type group[V any] struct {
	key V
	ids []uint64
}

// groups returns the distinct keys of c under keys.Compare, ascending, each
// with its sorted node ids.
func groups[V any](keys Keys[V], c keyContent[V]) []group[V] {
	ids := slices.Sorted(maps.Keys(c))
	slices.SortStableFunc(ids, func(a, b graph.NodeID) int { return keys.Compare(c[a], c[b]) })
	var gs []group[V]
	for _, id := range ids {
		if n := len(gs); n > 0 && keys.Compare(gs[n-1].key, c[id]) == 0 {
			gs[n-1].ids = append(gs[n-1].ids, uint64(id))
			continue
		}
		gs = append(gs, group[V]{key: c[id], ids: []uint64{uint64(id)}})
	}
	for i := range gs {
		slices.Sort(gs[i].ids)
	}
	return gs
}

// probes returns the keys a check reads: every indexed key, a neighbour of
// each, and the projection's bounds.
func probes[V any](keys Keys[V], gs []group[V]) []V {
	ps := slices.Clone(keys.Bounds)
	for _, g := range gs {
		ps = append(ps, g.key, keys.Near(g.key))
	}
	return ps
}

// find returns the group of k, or nil.
func find[V any](keys Keys[V], gs []group[V], k V) []uint64 {
	i, ok := slices.BinarySearchFunc(gs, k, func(g group[V], k V) int { return keys.Compare(g.key, k) })
	if !ok {
		return nil
	}
	return gs[i].ids
}

// equalIDs compares a bitmap with a sorted id list and describes the first
// difference.
func equalIDs(what string, got *roaring64.Bitmap, want []uint64) error {
	return equalSlice(what, got.ToArray(), want)
}

func equalSlice(what string, got, want []uint64) error {
	if slices.Equal(got, want) {
		return nil
	}
	return fmt.Errorf("%s = %v, want %v (missing %v, extra %v)", what, clip(got), clip(want), clip(minus(want, got)), clip(minus(got, want)))
}

// minus returns the elements of a not in b; both sorted.
func minus(a, b []uint64) []uint64 {
	var out []uint64
	for _, x := range a {
		if _, ok := slices.BinarySearch(b, x); !ok {
			out = append(out, x)
		}
	}
	return out
}

// clip bounds a slice in a message.
func clip(s []uint64) string {
	if len(s) > 12 {
		return fmt.Sprintf("%v…(%d ids)", s[:12], len(s))
	}
	return fmt.Sprint(s)
}

// HashIndex is the surface of a bound hash index (hash.Index) the suite
// reads and drives. A wrapper of *hash.Index satisfies it by embedding.
type HashIndex[V comparable] interface {
	index.StateApplier
	index.ResolvedApplier
	Insert(value V, node graph.NodeID)
	Lookup(value V) *roaring64.Bitmap
	LookupAppend(value V, dst []uint64) []uint64
	Cardinality(value V) uint64
	Contains(value V, node graph.NodeID) bool
	DistinctValues() uint64
}

// HashFactory builds a bound hash index from b, as hash.NewBound does.
type HashFactory[V comparable] func(b hash.Binding[V]) (HashIndex[V], error)

// RunHash runs the bound hash-index contract over keys: lookups, contains,
// cardinalities and the distinct count equal the brute-force content after
// every commit, plus the shared contract tests (build-log replay,
// duplicate registration, serializer when caps claims it, concurrent readers).
func RunHash[V comparable](t *testing.T, keys Keys[V], factory HashFactory[V], caps Caps) {
	t.Helper()
	runContracts(t, subject[HashIndex[V], keyContent[V]]{
		kind: "hash/" + keys.Name, fam: nodeOps, caps: caps,
		fresh: func(w *world) (HashIndex[V], error) {
			return factory(hash.Binding[V]{
				Label: nameA, Property: nameX, LabelID: labelA, PropertyID: propX,
				Project:      keys.Project,
				Eligible:     w.eligible,
				CurrentValue: currentKey(w, keys),
			})
		},
		expect: expectKeys(keys),
		check:  func(r *rand.Rand, idx HashIndex[V], want keyContent[V]) error { return checkHash(r, keys, idx, want) },
		load: func(idx HashIndex[V], st *state) error {
			for id, k := range expectKeys(keys)(st) {
				idx.Insert(k, id)
			}
			return nil
		},
		begin: func(m *index.Manager, w *world, _ HashIndex[V]) *index.BuildLog {
			return m.BeginBoundBuild(w.resolver, labelA, propX)
		},
	})
}

// currentKey is a binding's CurrentValue over the committed state.
func currentKey[V any](w *world, keys Keys[V]) func(graph.NodeID) (V, bool) {
	return func(id graph.NodeID) (V, bool) {
		cur, ok := w.current(id)
		if !ok {
			var zero V
			return zero, false
		}
		return keys.Project(cur)
	}
}

func checkHash[V comparable](r *rand.Rand, keys Keys[V], idx HashIndex[V], want keyContent[V]) error {
	gs := groups(keys, want)
	if got := idx.DistinctValues(); got != uint64(len(gs)) {
		return fmt.Errorf("DistinctValues = %d, want %d", got, len(gs))
	}
	for _, k := range probes(keys, gs) {
		ids := find(keys, gs, k)
		if err := equalIDs(fmt.Sprintf("Lookup(%v)", k), idx.Lookup(k), ids); err != nil {
			return err
		}
		if got := idx.LookupAppend(k, nil); !slices.Equal(sortedCopy(got), nonNil(ids)) {
			return equalSlice(fmt.Sprintf("LookupAppend(%v)", k), sortedCopy(got), ids)
		}
		if got := idx.Cardinality(k); got != uint64(len(ids)) {
			return fmt.Errorf("Cardinality(%v) = %d, want %d", k, got, len(ids))
		}
		for _, id := range ids {
			if !idx.Contains(k, graph.NodeID(id)) {
				return fmt.Errorf("Contains(%v, %d) = false, want true", k, id)
			}
		}
		other := graph.NodeID(r.Uint64N(1 << 22))
		if _, in := slices.BinarySearch(ids, uint64(other)); !in && idx.Contains(k, other) {
			return fmt.Errorf("Contains(%v, %d) = true, want false", k, other)
		}
	}
	return nil
}

func sortedCopy(s []uint64) []uint64 {
	c := slices.Clone(s)
	slices.Sort(c)
	return nonNil(c)
}

func nonNil(s []uint64) []uint64 {
	if s == nil {
		return []uint64{}
	}
	return s
}

// BTreeIndex is the surface of a bound B+ tree index (btree.Index) the suite
// reads and drives.
type BTreeIndex[V cmp.Ordered] interface {
	index.StateApplier
	index.ResolvedApplier
	BulkLoad(values []V, nodes []graph.NodeID) error
	BulkLoadSorted(values []V, nodes []graph.NodeID) error
	Lookup(value V) *roaring64.Bitmap
	Cardinality(value V) uint64
	DistinctValues() int
	Range(lo, hi V) *roaring64.Bitmap
	RangeFrom(lo V) *roaring64.Bitmap
	RangeCount(lo, hi V, budget uint64) (uint64, bool)
	RangeCountFrom(lo V, budget uint64) (uint64, bool)
	RangeFirst(lo, hi V) (V, graph.NodeID, bool)
}

// BTreeFactory builds a bound B+ tree index from b, as btree.NewBound does.
type BTreeFactory[V cmp.Ordered] func(b btree.Binding[V]) (BTreeIndex[V], error)

// RunBTree runs the bound B+ tree contract over keys: ordered lookups and
// inclusive ranges (bounded, open-ended, counted with a budget, first match)
// equal the sorted brute force after every commit; BulkLoad equals the
// content for shuffled input; BulkLoadSorted refuses unsorted input with
// btree.ErrNotSorted and both loads refuse mismatched lengths with
// btree.ErrMismatchedLengths, each leaving the index untouched; plus the
// shared contract tests.
func RunBTree[V cmp.Ordered](t *testing.T, keys Keys[V], factory BTreeFactory[V], caps Caps) {
	t.Helper()
	sub := subject[BTreeIndex[V], keyContent[V]]{
		kind: "btree/" + keys.Name, fam: nodeOps, caps: caps, stableBytes: true,
		fresh: func(w *world) (BTreeIndex[V], error) {
			return factory(btree.Binding[V]{
				Label: nameA, Property: nameX, LabelID: labelA, PropertyID: propX,
				Project:      keys.Project,
				Eligible:     w.eligible,
				CurrentValue: currentKey(w, keys),
			})
		},
		expect: expectKeys(keys),
		check:  func(r *rand.Rand, idx BTreeIndex[V], want keyContent[V]) error { return checkBTree(r, keys, idx, want) },
		load: func(idx BTreeIndex[V], st *state) error {
			vs, ns := pairs(expectKeys(keys)(st))
			return idx.BulkLoad(vs, ns)
		},
		begin: func(m *index.Manager, w *world, _ BTreeIndex[V]) *index.BuildLog {
			return m.BeginBoundBuild(w.resolver, labelA, propX)
		},
	}
	runContracts(t, sub)
	t.Run("bulk-load", func(t *testing.T) { testBulkLoad(t, testfw.Begin(t), keys, sub) })
}

// pairs returns c as parallel value and node slices in map order.
func pairs[V any](c keyContent[V]) ([]V, []graph.NodeID) {
	vs := make([]V, 0, len(c))
	ns := make([]graph.NodeID, 0, len(c))
	for id, k := range c {
		vs, ns = append(vs, k), append(ns, id)
	}
	return vs, ns
}

func checkBTree[V cmp.Ordered](r *rand.Rand, keys Keys[V], idx BTreeIndex[V], want keyContent[V]) error {
	gs := groups(keys, want)
	if got := idx.DistinctValues(); got != len(gs) {
		return fmt.Errorf("DistinctValues = %d, want %d", got, len(gs))
	}
	ps := probes(keys, gs)
	for _, k := range ps {
		ids := find(keys, gs, k)
		if err := equalIDs(fmt.Sprintf("Lookup(%v)", k), idx.Lookup(k), ids); err != nil {
			return err
		}
		if got := idx.Cardinality(k); got != uint64(len(ids)) {
			return fmt.Errorf("Cardinality(%v) = %d, want %d", k, got, len(ids))
		}
	}
	for range 2 * len(ps) {
		lo, hi := testfw.Pick(r, ps), testfw.Pick(r, ps)
		var in, from []uint64
		var first group[V]
		found := false
		for _, g := range gs {
			if keys.Compare(lo, g.key) > 0 {
				continue
			}
			from = append(from, g.ids...)
			if keys.Compare(g.key, hi) <= 0 {
				in = append(in, g.ids...)
				if !found {
					first, found = g, true
				}
			}
		}
		slices.Sort(in)
		slices.Sort(from)
		if err := equalIDs(fmt.Sprintf("Range(%v, %v)", lo, hi), idx.Range(lo, hi), in); err != nil {
			return err
		}
		if err := equalIDs(fmt.Sprintf("RangeFrom(%v)", lo), idx.RangeFrom(lo), from); err != nil {
			return err
		}
		budget := r.Uint64N(uint64(len(want)) + 2)
		if err := checkCount(fmt.Sprintf("RangeCount(%v, %v, %d)", lo, hi, budget), budget, uint64(len(in)))(idx.RangeCount(lo, hi, budget)); err != nil {
			return err
		}
		if err := checkCount(fmt.Sprintf("RangeCountFrom(%v, %d)", lo, budget), budget, uint64(len(from)))(idx.RangeCountFrom(lo, budget)); err != nil {
			return err
		}
		k, id, ok := idx.RangeFirst(lo, hi)
		switch {
		case ok != found:
			return fmt.Errorf("RangeFirst(%v, %v) ok = %v, want %v", lo, hi, ok, found)
		case found && (keys.Compare(k, first.key) != 0 || uint64(id) != first.ids[0]):
			return fmt.Errorf("RangeFirst(%v, %v) = (%v, %d), want (%v, %d)", lo, hi, k, id, first.key, first.ids[0])
		}
	}
	return nil
}

// checkCount checks a budgeted count: the exact count when it is at most
// budget, else (budget+1, false).
func checkCount(what string, budget, exact uint64) func(uint64, bool) error {
	return func(got uint64, ok bool) error {
		want, wantOK := exact, true
		if want > budget {
			want, wantOK = budget+1, false
		}
		if got != want || ok != wantOK {
			return fmt.Errorf("%s = (%d, %v), want (%d, %v)", what, got, ok, want, wantOK)
		}
		return nil
	}
}

// testBulkLoad checks BulkLoad and BulkLoadSorted against the content of a
// random committed state.
func testBulkLoad[V cmp.Ordered](t *testing.T, env *testfw.Env, keys Keys[V], sub subject[BTreeIndex[V], keyContent[V]]) {
	r := env.Rand()
	g := newGen(r, nodeOps, poolNodes)
	tx := make([]op, 0, len(g.ids))
	for _, id := range g.ids {
		tx = append(tx, op{kind: opCreateNode, id: id, labels: 1 << labelA, props: map[uint32]value.PropertyValue{propX: g.value(r)}})
	}
	g.plan.apply(tx)
	want := sub.expect(g.plan)
	if len(groups(keys, want)) < 2 {
		t.Fatalf("indexconf: %s: %d nodes over the value pool hold fewer than two distinct keys", sub.kind, len(g.ids))
	}
	idx := newIndex(t, sub, newWorld())
	vs, ns := pairs(want)
	if err := idx.BulkLoad(vs, ns); err != nil {
		t.Fatalf("indexconf: BulkLoad: %v", err)
	}
	if err := checkBTree(r, keys, idx, want); err != nil {
		t.Fatalf("indexconf: %s after BulkLoad of shuffled pairs: %v", sub.kind, err)
	}
	if err := wantErr("BulkLoad with mismatched lengths", idx.BulkLoad(vs, ns[1:]), btree.ErrMismatchedLengths); err != nil {
		t.Fatalf("indexconf: %s: %v", sub.kind, err)
	}
	gs := groups(keys, want)
	desc := make([]V, 0, len(want))
	descN := make([]graph.NodeID, 0, len(want))
	for i := len(gs) - 1; i >= 0; i-- {
		for _, id := range gs[i].ids {
			desc, descN = append(desc, gs[i].key), append(descN, graph.NodeID(id))
		}
	}
	if err := wantErr("BulkLoadSorted of descending values", idx.BulkLoadSorted(desc, descN), btree.ErrNotSorted); err != nil {
		t.Fatalf("indexconf: %s: %v", sub.kind, err)
	}
	if err := wantErr("BulkLoadSorted with mismatched lengths", idx.BulkLoadSorted(desc, descN[1:]), btree.ErrMismatchedLengths); err != nil {
		t.Fatalf("indexconf: %s: %v", sub.kind, err)
	}
	if err := checkBTree(r, keys, idx, want); err != nil {
		t.Fatalf("indexconf: %s: a refused bulk load changed the index: %v", sub.kind, err)
	}
	slices.Reverse(desc)
	slices.Reverse(descN)
	fresh := newIndex(t, sub, newWorld())
	if err := fresh.BulkLoadSorted(desc, descN); err != nil {
		t.Fatalf("indexconf: BulkLoadSorted of ascending values: %v", err)
	}
	if err := checkBTree(r, keys, fresh, want); err != nil {
		t.Fatalf("indexconf: %s after BulkLoadSorted: %v", sub.kind, err)
	}
}
