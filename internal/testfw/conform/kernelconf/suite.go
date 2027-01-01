package kernelconf

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Store is the store type the suite reads: string user keys, int64 weights.
type Store = storetest.Store[string, int64]

// Factory returns a fresh, empty store for one contract test, opened by
// storetest.Open on the subtest's t and Env with opts appended to the
// implementation's own options (the snapshots row passes
// storetest.WithModel). The suite closes it.
type Factory func(t *testing.T, env *testfw.Env, opts ...storetest.Option) *Store

// Workload sizes: the base step counts of the workload's two phases (scaled by
// testfw.AtLeast) and the number of pinned snapshots. They are the smallest
// that still give every cursor kind inline and multi-type adjacency, deleted
// entities and several versions to check.
const (
	setupSteps   = 12
	pinnedSteps  = 24
	pinnedChunks = 4
	maxOps       = 8
	// maxValueBytes bounds the payload of one property value.
	maxValueBytes = 24
	timeout       = 2 * time.Minute
)

// Run runs the kernel cursor conformance suite against the stores factory
// returns, one subtest per contract test:
//
//   - snapshots: a workload whose committed chunks are each pinned as a read
//     snapshot; after the last commit every snapshot is checked against its
//     model version (the package documentation lists the checks);
//   - misuse: the cursor state machine (store/kernel/invariants.go) under the
//     gograph_invariants tag, the documented answers without it;
//   - exhausted-next: Next after the end of every cursor kind keeps returning
//     false.
//
// Run must be called on the test goroutine.
func Run(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("snapshots", func(t *testing.T) {
		env := testfw.Begin(t)
		s := factory(t, env, storetest.WithModel())
		t.Cleanup(func() { closeStore(t, s) }) // after the row's snapshots end
		runSnapshots(t, env, s)
	})
	t.Run("misuse", func(t *testing.T) {
		env := testfw.Begin(t)
		s := factory(t, env)
		t.Cleanup(func() { closeStore(t, s) }) // after the row's snapshots end
		runMisuse(t, s)
	})
	t.Run("exhausted-next", func(t *testing.T) {
		env := testfw.Begin(t)
		s := factory(t, env)
		t.Cleanup(func() { closeStore(t, s) }) // after the row's snapshots end
		runExhausted(t, s)
	})
}

// closeStore closes s, as storetest requires of every test.
func closeStore(t *testing.T, s *Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Errorf("kernelconf: close store: %v", err)
	}
}

// pinned is one read snapshot and the model version it must render.
type pinned struct {
	ps      *paged.Snapshot
	snap    mvcc.Snapshot
	version uint64
}

// runSnapshots is the snapshots row.
func runSnapshots(t *testing.T, env *testfw.Env, s *Store) {
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	r := env.Rand()
	g := s.Graph()
	d := storetest.Driver(s)
	spec := randgen.WorkloadSpec{MaxOps: maxOps, RollbackProb: 0.1, Labels: 3, RelTypes: 3, PropKeys: 3, Keys: 64, MaxValueBytes: maxValueBytes}

	// Both phases are cut from one workload: randgen decides which operations
	// must fail from the steps before them, starting from an empty graph, so a
	// second workload would mislabel operations on nodes the first one left.
	setup := testfw.AtLeast(r, setupSteps)
	spec.Txs = setup + testfw.AtLeast(r, pinnedSteps)
	w := randgen.Workload(r, spec)
	addSeekable(r, w)

	// Phase 1: data, then the property indexes, before any snapshot is pinned
	// (a schema change waits for every older snapshot).
	if err := d.Run(ctx, w[:setup]); err != nil {
		t.Fatalf("kernelconf: setup workload: %v", err)
	}
	m := s.Model()
	for i, ddl := range indexDDL(m, d.Acked()) {
		if err := d.Apply(ctx, &randgen.Tx{DDL: &randgen.DDL{Index: &ddl}}); err != nil {
			t.Fatalf("kernelconf: index %d: %v", i, err)
		}
	}

	// Phase 2: no schema change; a snapshot pinned after each chunk.
	w = w[setup:]
	var pins []pinned
	t.Cleanup(func() {
		for _, p := range pins {
			g.EndRead(p.ps)
		}
	})
	pin := func() {
		ps := g.BeginRead()
		rv, ok := g.PagedView(ps).(*paged.ReadView[string, int64])
		if !ok {
			g.EndRead(ps)
			t.Fatalf("kernelconf: PagedView is %T", g.PagedView(ps))
		}
		pins = append(pins, pinned{ps: ps, snap: rv.Snapshot(), version: d.Acked()})
	}
	pin()
	for c := range pinnedChunks {
		lo, hi := c*len(w)/pinnedChunks, (c+1)*len(w)/pinnedChunks
		if err := d.Run(ctx, w[lo:hi]); err != nil {
			t.Fatalf("kernelconf: workload chunk %d: %v", c, err)
		}
		pin()
	}
	env.AddNote("kernelconf.snapshots=" + strconv.Itoa(len(pins)))
	for i, p := range pins {
		view, ok := m.At(p.version)
		if !ok {
			t.Fatalf("kernelconf: model has no version %d", p.version)
		}
		if !model.AssertEqual(ctx, t, m, p.version, g, p.ps) {
			t.Fatalf("kernelconf: snapshot %d (model version %d of %d) differs from the model (model.AssertEqual)", i, p.version, d.Acked())
		}
		c := newChecker(ctx, t, r, g, p.snap, view)
		c.nodeScans()
		c.relScans()
		c.traversals()
		c.labelScans()
		c.counts()
		c.seeks()
		if t.Failed() {
			t.Fatalf("kernelconf: snapshot %d (model version %d, newest %d) failed", i, p.version, d.Acked())
		}
	}
}

// addSeekable replaces half of the property values of w by strings and numbers,
// the only values a range seek returns: drawn over every kind they are too few
// for each seed to give both classes of seek something at their bounds. The
// expected errors of w stay right, because without a UNIQUE constraint none
// depends on a value.
func addSeekable(r *rand.Rand, w []randgen.Tx) {
	kinds := []value.PropertyKind{value.PropString, value.PropInt64, value.PropFloat64}
	redraw := func(key string, v *value.PropertyValue) {
		if key != randgen.UniqueKey && r.IntN(2) == 0 {
			*v = randgen.PropertyValue(r, kinds, maxValueBytes)
		}
	}
	for i := range w {
		for j := range w[i].Ops {
			op := &w[i].Ops[j]
			if op.Kind == randgen.OpSetNodeProperty || op.Kind == randgen.OpSetRelProperty {
				redraw(op.PropKey, &op.Value)
			}
			for k := range op.Props {
				redraw(op.Props[k].Key, &op.Props[k].Value)
			}
		}
	}
}

// indexDDL returns the property indexes whose range seeks the snapshots row
// checks: for the nodes of model version v, and for its relationships, one on
// the (label or type, key) pair with the most strings and one on the pair with
// the most numbers, or a single one when the pairs are the same. A range seek
// compares only strings or numbers, so an index chosen without looking at the
// kinds of its values can leave a class of seeks with nothing to find.
func indexDDL(m *model.Graph[string, int64], v uint64) []paged.IndexSpec {
	view, _ := m.At(v)
	type pair struct{ tok, key string }
	type counts map[pair]int
	count := func(strs, nums counts, tok string, props map[string]value.PropertyValue) {
		for k, val := range props {
			if _, ok := val.String(); ok {
				strs[pair{tok, k}]++
			}
			if _, ok := numKey(val); ok {
				nums[pair{tok, k}]++
			}
		}
	}
	nodeStrs, nodeNums, relStrs, relNums := counts{}, counts{}, counts{}, counts{}
	for _, id := range view.NodeIDs() {
		n, _ := view.Node(id)
		for _, l := range n.Labels {
			count(nodeStrs, nodeNums, l, n.Props)
		}
	}
	for _, id := range view.RelIDs() {
		rel, _ := view.Rel(id)
		count(relStrs, relNums, rel.Type, rel.Props)
	}
	best := func(c counts) (pair, bool) {
		var out pair
		n := 0
		for p, k := range c {
			if k > n || (k == n && (p.tok < out.tok || (p.tok == out.tok && p.key < out.key))) {
				out, n = p, k
			}
		}
		return out, n > 0
	}
	var out []paged.IndexSpec
	add := func(strs, nums counts, spec paged.IndexSpec) {
		name := spec.Name
		s, okS := best(strs)
		if okS {
			spec.Name, spec.Token, spec.PropKey = name+"_str", s.tok, s.key
			out = append(out, spec)
		}
		if n, ok := best(nums); ok && (!okS || n != s) {
			spec.Name, spec.Token, spec.PropKey = name+"_num", n.tok, n.key
			out = append(out, spec)
		}
	}
	add(nodeStrs, nodeNums, paged.IndexSpec{Name: "kc_node", Entity: record.SchemaNodes, Kind: 2})
	add(relStrs, relNums, paged.IndexSpec{Name: "kc_rel", Entity: record.SchemaRelationships, Kind: 4})
	return out
}

// checker holds one snapshot's comparison.
type checker struct {
	ctx  context.Context //nolint:containedctx // the context of one row, shared by its checks
	t    *testing.T
	r    *rand.Rand
	g    *paged.Graph[string, int64]
	k    *kernel.Kernel
	snap mvcc.Snapshot
	v    *model.View[string, int64]
}

func newChecker(ctx context.Context, t *testing.T, r *rand.Rand, g *paged.Graph[string, int64], snap mvcc.Snapshot, v *model.View[string, int64]) *checker {
	return &checker{ctx: ctx, t: t, r: r, g: g, k: g.Kernel(), snap: snap, v: v}
}

// token returns the token id of kind/name and whether it exists.
func (c *checker) token(kind record.TokenKind, name string) (uint32, bool) {
	id, ok, err := c.g.Tokens().Lookup(c.ctx, kind, name)
	if err != nil {
		c.t.Fatalf("kernelconf: token %q: %v", name, err)
	}
	return id, ok
}

// idRange draws a sub-range [from, to) of [0, hw], to = 0 meaning unbounded.
// Half of the bounds lie on one of ids, the ids the scan can return, or just
// after it: ids are sparse, so a uniform bound rarely has one beside it and
// an engine that is off by one at a bound would answer correctly.
func (c *checker) idRange(ids []uint64, hw uint64) (from, to uint64) {
	bound := func() uint64 {
		if len(ids) > 0 && c.r.IntN(2) == 0 {
			return testfw.Pick(c.r, ids) + c.r.Uint64N(2)
		}
		return c.r.Uint64N(hw + 1)
	}
	from = bound()
	if c.r.IntN(3) == 0 {
		return from, 0
	}
	to = bound()
	return min(from, to), max(from, to)
}

// inRange reports whether id lies in [from, to), to = 0 unbounded.
func inRange(id, from, to uint64) bool { return id >= from && (to == 0 || id < to) }

// idCursor is the part of a cursor that iterates entity ids.
type idCursor interface {
	Next() bool
	ID() uint64
	Err() error
}

// rangeScans checks n scans of cur, started by init over drawn id sub-ranges:
// each must return, in ascending order, the ids of the range among ids, the
// ascending ids the model gives for an unbounded scan.
func (c *checker) rangeScans(n int, what string, cur idCursor, ids []uint64, hw uint64, init func(from, to uint64)) {
	for range n {
		from, to := c.idRange(ids, hw)
		var want []uint64
		for _, id := range ids {
			if inRange(id, from, to) {
				want = append(want, id)
			}
		}
		init(from, to)
		var got []uint64
		for cur.Next() {
			got = append(got, cur.ID())
		}
		if err := cur.Err(); err != nil {
			c.t.Fatalf("kernelconf: %s [%d, %d): %v", what, from, to, err)
		}
		if !slices.Equal(got, want) {
			c.t.Errorf("kernelconf: %s [%d, %d) = %v, want %v (model ids in range, ascending)", what, from, to, got, want)
		}
	}
}

// nodeScans checks NodeCursor scans of drawn id sub-ranges and Single of an
// absent id.
func (c *checker) nodeScans() {
	nc := c.k.NodeCursor()
	defer nc.Close()
	hw := c.k.NodeIDHighWater()
	c.rangeScans(4, "NodeCursor.Scan", nc, c.v.NodeIDs(), hw, func(from, to uint64) {
		nc.Scan(c.ctx, c.snap, from, to)
	})
	for _, id := range []uint64{0, hw, hw + 1, c.r.Uint64N(hw + 2)} {
		_, live := c.v.Node(id)
		found, err := nc.Single(c.ctx, c.snap, id)
		if err != nil {
			c.t.Fatalf("kernelconf: NodeCursor.Single(%d): %v", id, err)
		}
		if found != live {
			c.t.Errorf("kernelconf: NodeCursor.Single(%d) = %t, want %t", id, found, live)
		}
		if found && nc.ID() != id {
			c.t.Errorf("kernelconf: NodeCursor.Single(%d) positioned on %d", id, nc.ID())
		}
	}
}

// relScans checks RelCursor scans of drawn id sub-ranges.
func (c *checker) relScans() {
	rc := c.k.RelCursor()
	defer rc.Close()
	ids := c.v.RelIDs()
	c.rangeScans(4, "RelCursor.Scan", rc, ids, endOf(ids), func(from, to uint64) {
		rc.Scan(c.ctx, c.snap, from, to)
	})
}

// endOf returns the first id after the ascending ids.
func endOf(ids []uint64) uint64 {
	if len(ids) == 0 {
		return 0
	}
	return ids[len(ids)-1] + 1
}

// labelScans checks LabelScanCursor scans of every model label and type, and of
// sets of labels, over drawn id sub-ranges.
func (c *checker) labelScans() {
	lc := c.k.LabelScanCursor()
	defer lc.Close()
	labels, types := map[string][]uint64{}, map[string][]uint64{}
	for _, id := range c.v.NodeIDs() {
		n, _ := c.v.Node(id)
		for _, l := range n.Labels {
			labels[l] = append(labels[l], id)
		}
	}
	for _, id := range c.v.RelIDs() {
		rel, _ := c.v.Rel(id)
		types[rel.Type] = append(types[rel.Type], id)
	}
	hw := c.k.NodeIDHighWater()
	var toks []uint32
	carriers := map[uint32][]uint64{}
	for _, l := range sortedKeys(labels) {
		tok, ok := c.token(record.TokenLabel, l)
		if !ok {
			c.t.Errorf("kernelconf: label %q of the model has no token", l)
			continue
		}
		toks = append(toks, tok)
		carriers[tok] = labels[l]
		c.rangeScans(2, "LabelScanCursor label "+strconv.Quote(l), lc, labels[l], hw, func(from, to uint64) {
			lc.InitLabel(c.ctx, c.snap, tok, from, to)
		})
	}
	for _, typ := range sortedKeys(types) {
		tok, ok := c.token(record.TokenRelType, typ)
		if !ok {
			c.t.Errorf("kernelconf: type %q of the model has no token", typ)
			continue
		}
		c.rangeScans(2, "LabelScanCursor type "+strconv.Quote(typ), lc, types[typ], endOf(types[typ]), func(from, to uint64) {
			lc.InitRelType(c.ctx, c.snap, tok, from, to)
		})
	}
	c.labelSetScans(lc, toks, carriers)
}

// unknownToken is a token id no store of the suite allocates.
const unknownToken = math.MaxUint32 - 7

// labelSetScans checks LabelScanCursor.InitLabels, which returns the nodes that
// carry every label of a set, over drawn id sub-ranges: for each non-empty
// subset of toks, the labels of the model (at most the 3 of the workload), in
// random order; for a subset that names one label twice; and for the empty set,
// an unknown label and a known label with an unknown one, which no node
// matches. carriers holds the ascending ids of the nodes of each label.
func (c *checker) labelSetScans(lc *kernel.LabelScanCursor, toks []uint32, carriers map[uint32][]uint64) {
	sets := [][]uint32{{}, {unknownToken}}
	for mask := 1; mask < 1<<len(toks); mask++ {
		var set []uint32
		for i, tok := range toks {
			if mask>>i&1 == 1 {
				set = append(set, tok)
			}
		}
		testfw.Shuffle(c.r, set)
		sets = append(sets, set)
	}
	if len(toks) > 0 {
		set := testfw.Pick(c.r, sets[2:])
		sets = append(sets, append(slices.Clone(set), set[0]), []uint32{testfw.Pick(c.r, toks), unknownToken})
	}
	hw := c.k.NodeIDHighWater()
	for _, set := range sets {
		var want []uint64
		if len(set) > 0 {
			for _, id := range carriers[set[0]] {
				if !slices.ContainsFunc(set, func(tok uint32) bool { return !slices.Contains(carriers[tok], id) }) {
					want = append(want, id)
				}
			}
		}
		c.rangeScans(2, fmt.Sprintf("LabelScanCursor labels %v", set), lc, want, hw, func(from, to uint64) {
			arg := slices.Clone(set)
			lc.InitLabels(c.ctx, c.snap, arg, from, to)
			for i := range arg { // InitLabels copies its labels
				arg[i] = unknownToken
			}
		})
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
