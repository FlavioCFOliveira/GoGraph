package relprop

import (
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
)

// fakeGraph is a pair → instances table standing in for the engine's resolver.
type fakeGraph struct {
	mu    sync.Mutex
	pairs map[[2]graph.NodeID][]Instance
}

func (f *fakeGraph) set(s, e graph.NodeID, ins ...Instance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pairs == nil {
		f.pairs = map[[2]graph.NodeID][]Instance{}
	}
	f.pairs[[2]graph.NodeID{s, e}] = ins
}

func (f *fakeGraph) resolve(s, e graph.NodeID, _ string, fn func(Instance)) {
	f.mu.Lock()
	ins := slices.Clone(f.pairs[[2]graph.NodeID{s, e}])
	f.mu.Unlock()
	for _, in := range ins {
		fn(in)
	}
}

func project(v any) (string, float64, bool, bool) {
	switch x := v.(type) {
	case string:
		return x, 0, true, true
	case float64:
		return "", x, false, true
	}
	return "", 0, false, false
}

func typed(h uint64, t string, v any) Instance {
	return Instance{Handle: h, Types: []string{t}, Value: v, HasValue: v != nil}
}

func handles(hs []Hit) []uint64 {
	out := make([]uint64, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.Handle)
	}
	slices.Sort(out)
	return out
}

func TestReconcile_ParallelEdgesPerHandle(t *testing.T) {
	t.Parallel()
	fg := &fakeGraph{}
	x := New(KindBTree, Binding{Type: "T", Property: "w", Project: project, Resolve: fg.resolve, TypeID: 1, PropertyID: 2})
	fg.set(1, 2, typed(10, "T", 7.0), typed(11, "T", 7.0), typed(12, "U", 7.0), typed(13, "T", "s"))
	x.Apply(index.Change{Op: index.OpAddEdgeLabel, Node: 1, Dst: 2, Label: 1})
	if got := handles(x.SeekNumber(7, nil)); !slices.Equal(got, []uint64{10, 11}) {
		t.Fatalf("parallel T instances: %v", got)
	}
	if got := handles(x.SeekString("s", nil)); !slices.Equal(got, []uint64{13}) {
		t.Fatalf("string instance: %v", got)
	}
	if x.Count() != 3 {
		t.Fatalf("count %d", x.Count())
	}
	// One parallel instance changes value; one is removed.
	fg.set(1, 2, typed(10, "T", 9.0), typed(13, "T", "s"))
	x.Apply(index.Change{Op: index.OpRemoveEdge, Node: 1, Dst: 2})
	if got := handles(x.SeekNumber(7, nil)); len(got) != 0 {
		t.Fatalf("stale entries: %v", got)
	}
	if got := handles(x.SeekNumberRange(math.Inf(-1), math.Inf(1), nil)); !slices.Equal(got, []uint64{10}) {
		t.Fatalf("after change: %v", got)
	}
	hs := x.SeekString("s", nil)
	if len(hs) != 1 || hs[0].Start != 1 || hs[0].End != 2 {
		t.Fatalf("endpoints: %+v", hs)
	}
	// The pair disappears entirely.
	fg.set(1, 2)
	x.Apply(index.Change{Op: index.OpRemoveEdge, Node: 2, Dst: 1}) // reversed orientation is reconciled too
	if x.Count() != 0 || len(x.pairs) != 0 {
		t.Fatalf("not emptied: count=%d pairs=%d", x.Count(), len(x.pairs))
	}
}

func TestReconcile_UnresolvedCounted(t *testing.T) {
	t.Parallel()
	fg := &fakeGraph{}
	x := New(KindHash, Binding{Type: "T", Property: "w", Project: project, Resolve: fg.resolve, TypeID: 1, PropertyID: 2})
	fg.set(1, 2, Instance{Handle: 0}, Instance{Handle: 5}, typed(6, "T", 1.0))
	x.Reconcile(1, 2, fg.resolve)
	if x.Unresolved() != 2 || x.Count() != 1 {
		t.Fatalf("unresolved=%d count=%d", x.Unresolved(), x.Count())
	}
	fg.set(1, 2, typed(6, "T", 1.0))
	x.Reconcile(1, 2, fg.resolve)
	if x.Unresolved() != 0 {
		t.Fatalf("unresolved after repair: %d", x.Unresolved())
	}
}

func TestLookup_KeysEveryType(t *testing.T) {
	t.Parallel()
	fg := &fakeGraph{}
	x := New(KindLookup, Binding{Resolve: fg.resolve})
	fg.set(1, 2, typed(1, "A", nil), typed(2, "B", nil))
	fg.set(3, 3, typed(3, "A", nil))
	x.Reconcile(1, 2, fg.resolve)
	x.Reconcile(3, 3, fg.resolve)
	if got := handles(x.SeekType("A", nil)); !slices.Equal(got, []uint64{1, 3}) {
		t.Fatalf("type A: %v", got)
	}
	if !x.Concerns(index.Change{Op: index.OpSetEdgeProperty, Node: 1, Dst: 2, Property: 99}) {
		t.Fatal("a lookup index is concerned by every relationship change")
	}
	if x.Concerns(index.Change{Op: index.OpSetNodeProperty, Node: 1}) {
		t.Fatal("a node change concerns no relationship index")
	}
}

func TestConcerns_PropertyIndex(t *testing.T) {
	t.Parallel()
	x := New(KindBTree, Binding{Type: "T", Property: "w", TypeID: 1, PropertyID: 2})
	for _, c := range []struct {
		c    index.Change
		want bool
	}{
		{index.Change{Op: index.OpSetEdgeProperty, Property: 2}, true},
		{index.Change{Op: index.OpSetEdgeProperty, Property: 3}, false},
		{index.Change{Op: index.OpAddEdgeLabel, Label: 1}, true},
		{index.Change{Op: index.OpAddEdgeLabel, Label: 4}, false},
		{index.Change{Op: index.OpRemoveEdge}, true},
		{index.Change{Op: index.OpAddNodeLabel, Label: 1}, false},
	} {
		if got := x.Concerns(c.c); got != c.want {
			t.Errorf("%+v: got %v", c.c, got)
		}
	}
}

// TestConcurrentReadWrite exercises lock-free reads against a writer (-race).
func TestConcurrentReadWrite(t *testing.T) {
	t.Parallel()
	fg := &fakeGraph{}
	x := New(KindBTree, Binding{Type: "T", Property: "w", Project: project, Resolve: fg.resolve, TypeID: 1, PropertyID: 2})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = x.SeekNumberRange(0, 100, nil)
					_ = x.Count()
				}
			}
		}()
	}
	for i := 0; i < 500; i++ {
		n := graph.NodeID(i % 17)
		fg.set(n, n+1, typed(uint64(i+1), "T", float64(i%10)))
		x.Reconcile(n, n+1, fg.resolve)
	}
	close(stop)
	wg.Wait()
	if x.Count() != 17 {
		t.Fatalf("count %d, want one entry per pair", x.Count())
	}
}
