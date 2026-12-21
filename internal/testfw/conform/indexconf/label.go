package indexconf

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// LabelIndex is the surface of a label index (label.Index) the suite reads
// and drives.
type LabelIndex interface {
	index.Subscriber
	Add(label uint32, node graph.NodeID)
	Remove(label uint32, node graph.NodeID)
	Has(label uint32, node graph.NodeID) bool
	Count(label uint32) uint64
	Scan(label uint32) []graph.NodeID
	BitmapShared(label uint32) *roaring64.Bitmap
	Intersect(labels ...uint32) *roaring64.Bitmap
	IntersectCardinality(labels ...uint32) (uint64, bool)
	Union(labels ...uint32) *roaring64.Bitmap
	Scope() label.Scope
}

// LabelFactory builds an empty label index observing scope, as
// label.NewNodeIndex and label.NewEdgeIndex do.
type LabelFactory func(scope label.Scope) LabelIndex

// labelContent is the brute-force content of a node-scoped label index:
// the sorted live nodes per label id.
type labelContent map[uint32][]uint64

func expectLabels(st *state) labelContent {
	c := labelContent{}
	for id, n := range st.nodes {
		for _, l := range allLabels() {
			if n.has(l) {
				c[l] = append(c[l], uint64(id))
			}
		}
	}
	for l := range c {
		slices.Sort(c[l])
	}
	return c
}

// RunLabel runs the label-index contract: membership, counts, scans, the
// shared bitmap, intersections (and their exact pairwise cardinality),
// unions after every commit, the scope filter of node- and edge-scoped
// indexes, plus the shared contract tests.
func RunLabel(t *testing.T, factory LabelFactory, caps Caps) {
	t.Helper()
	runContracts(t, subject[LabelIndex, labelContent]{
		kind: "label", fam: nodeOps, caps: caps, stableBytes: true,
		fresh:  func(*world) (LabelIndex, error) { return factory(label.ScopeNode), nil },
		expect: expectLabels,
		check:  checkLabels,
		load: func(idx LabelIndex, st *state) error {
			for l, ids := range expectLabels(st) {
				for _, id := range ids {
					idx.Add(l, graph.NodeID(id))
				}
			}
			return nil
		},
		begin: func(m *index.Manager, _ *world, _ LabelIndex) *index.BuildLog { return m.BeginBuild(nil) },
	})
	t.Run("scope", func(t *testing.T) { testLabelScope(t, testfw.Begin(t), factory) })
}

// unknownLabel is a label id the model never assigns.
const unknownLabel uint32 = 99

func checkLabels(r *rand.Rand, idx LabelIndex, want labelContent) error {
	all := append(allLabels(), unknownLabel)
	for _, l := range all {
		ids := want[l]
		if got := idx.Count(l); got != uint64(len(ids)) {
			return fmt.Errorf("Count(%d) = %d, want %d", l, got, len(ids))
		}
		scan := make([]uint64, 0, len(ids))
		for _, id := range idx.Scan(l) {
			scan = append(scan, uint64(id))
		}
		if err := equalSlice(fmt.Sprintf("Scan(%d)", l), scan, nonNil(ids)); err != nil {
			return err
		}
		if err := equalIDs(fmt.Sprintf("BitmapShared(%d)", l), idx.BitmapShared(l), ids); err != nil {
			return err
		}
		for _, id := range ids {
			if !idx.Has(l, graph.NodeID(id)) {
				return fmt.Errorf("Has(%d, %d) = false, want true", l, id)
			}
		}
		other := r.Uint64N(1 << 22)
		if _, in := slices.BinarySearch(ids, other); !in && idx.Has(l, graph.NodeID(other)) {
			return fmt.Errorf("Has(%d, %d) = true, want false", l, other)
		}
	}
	for range 4 {
		n := 2 + r.IntN(2)
		ls := make([]uint32, n)
		for i := range ls {
			ls[i] = testfw.Pick(r, all)
		}
		inter := slices.Clone(want[ls[0]])
		union := roaring64.New()
		for _, l := range ls {
			inter = intersect(inter, want[l])
			union.AddMany(want[l])
		}
		if err := equalIDs(fmt.Sprintf("Intersect(%v)", ls), idx.Intersect(ls...), inter); err != nil {
			return err
		}
		if err := equalIDs(fmt.Sprintf("Union(%v)", ls), idx.Union(ls...), union.ToArray()); err != nil {
			return err
		}
		pairCard := uint64(len(intersect(want[ls[0]], want[ls[1]])))
		if got, ok := idx.IntersectCardinality(ls...); !ok || got != pairCard {
			return fmt.Errorf("IntersectCardinality(%v) = (%d, %v), want (%d, true): the exact count over the first two labels", ls, got, ok, pairCard)
		}
	}
	if got, ok := idx.IntersectCardinality(labelA); ok {
		return fmt.Errorf("IntersectCardinality(one label) = (%d, true), want ok=false", got)
	}
	return nil
}

func intersect(a, b []uint64) []uint64 {
	var out []uint64
	for _, x := range a {
		if _, ok := slices.BinarySearch(b, x); ok {
			out = append(out, x)
		}
	}
	return out
}

// testLabelScope delivers node- and edge-label changes to a node-scoped and an
// edge-scoped index registered on one manager: each takes only its own kind,
// an edge label keyed by the change's start node.
func testLabelScope(t *testing.T, env *testfw.Env, factory LabelFactory) {
	r := env.Rand()
	m := index.NewManager()
	nodeIdx, edgeIdx := factory(label.ScopeNode), factory(label.ScopeEdge)
	if nodeIdx.Scope() != label.ScopeNode || edgeIdx.Scope() != label.ScopeEdge {
		t.Fatalf("indexconf: Scope() = %d and %d, want ScopeNode (%d) and ScopeEdge (%d)", nodeIdx.Scope(), edgeIdx.Scope(), label.ScopeNode, label.ScopeEdge)
	}
	for name, idx := range map[string]LabelIndex{"node": nodeIdx, "edge": edgeIdx} {
		if err := m.CreateIndex(name, idx); err != nil {
			t.Fatalf("indexconf: CreateIndex(%s): %v", name, err)
		}
	}
	nodes, edges := labelContent{}, labelContent{}
	toggle := func(c labelContent, l uint32, id uint64, add bool) {
		i, in := slices.BinarySearch(c[l], id)
		switch {
		case add && !in:
			c[l] = slices.Insert(c[l], i, id)
		case !add && in:
			c[l] = slices.Delete(c[l], i, i+1)
		}
	}
	for step := range testfw.AtLeast(r, 200) {
		id := r.Uint64N(64)
		l := testfw.Pick(r, allLabels())
		add := r.IntN(3) != 0
		c := index.Change{Node: graph.NodeID(id), Dst: graph.NodeID(r.Uint64N(64)), Label: l}
		if r.IntN(2) == 0 {
			c.Op = map[bool]index.ChangeOp{true: index.OpAddNodeLabel, false: index.OpRemoveNodeLabel}[add]
			toggle(nodes, l, id, add)
		} else {
			c.Op = map[bool]index.ChangeOp{true: index.OpAddEdgeLabel, false: index.OpRemoveEdgeLabel}[add]
			toggle(edges, l, id, add)
		}
		m.Apply(c)
		if err := checkLabels(r, nodeIdx, nodes); err != nil {
			t.Fatalf("indexconf: node-scoped label index after change %d (%+v): %v", step, c, err)
		}
		if err := checkLabels(r, edgeIdx, edges); err != nil {
			t.Fatalf("indexconf: edge-scoped label index after change %d (%+v): %v", step, c, err)
		}
	}
}
