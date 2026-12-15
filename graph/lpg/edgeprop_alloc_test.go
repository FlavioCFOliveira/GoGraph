package lpg_test

import (
	"context"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// openPagedLPG returns an in-memory paged graph, closed at cleanup.
func openPagedLPG(t *testing.T) *paged.Graph[string, int64] {
	t.Helper()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// TestAddEdgeLabeledWithPropertyBackendAllocs guards task 3530: on a storage
// backend, AddEdgeLabeledWithProperty allocated two closures (its own and
// bw's context wrapper) and a one-element []BackendProp per call. They are now
// a pooled operation whose func value is bound once. The test compares the
// call with the backend's own cost of the same write, so it does not depend
// on the paged engine's allocation count: the lpg layer must add nothing.
func TestAddEdgeLabeledWithPropertyBackendAllocs(t *testing.T) {
	if edgePropRaceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector")
	}
	pg := openPagedLPG(t)
	g := pg.LPG()
	for _, k := range []string{"a", "b"} {
		if err := g.SetNodeLabel(k, "U"); err != nil {
			t.Fatal(err)
		}
	}
	v := lpg.Int64Value(7)
	add := func() {
		if err := g.AddEdgeLabeledWithProperty("a", "b", 1, "R", "p", v); err != nil {
			t.Fatal(err)
		}
	}
	// The same write straight through the backend, with a func value bound
	// once and a reused property array: the floor the lpg layer must match.
	props := []lpg.BackendProp{{Key: "p", Value: v}}
	direct := func(w lpg.BackendWriter[string, int64]) error {
		s, err := w.MergeNode(context.Background(), "a")
		if err != nil {
			return err
		}
		d, err := w.MergeNode(context.Background(), "b")
		if err != nil {
			return err
		}
		_, err = w.CreateRel(context.Background(), s, d, 1, "R", props)
		return err
	}
	floor := func() {
		if err := pg.WriteImplicit(context.Background(), direct); err != nil {
			t.Fatal(err)
		}
	}
	for range 16 { // warm the pools
		add()
		floor()
	}
	// Fractional per-op means, alternating the two so that pool and count-log
	// state drift alike: testing.AllocsPerRun truncates to an integer, and the
	// backend's count log allocates a fraction of an object per write.
	var got, base float64
	for range 4 {
		got += mallocsPerOp(500, add)
		base += mallocsPerOp(500, floor)
	}
	got, base = got/4, base/4
	t.Logf("AddEdgeLabeledWithProperty %.2f allocs/op, backend floor %.2f", got, base)
	if got-base >= 0.5 {
		t.Fatalf("AddEdgeLabeledWithProperty: %.2f allocs/op, backend floor %.2f: the lpg layer allocates", got, base)
	}
}

// mallocsPerOp returns the mean heap allocations of f over n calls.
func mallocsPerOp(n int, f func()) float64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	for range n {
		f()
	}
	runtime.ReadMemStats(&b)
	return float64(b.Mallocs-a.Mallocs) / float64(n)
}

// TestAddEdgeLabeledWithPropertyBackendConcurrent writes from several
// goroutines through the pooled operation and checks that every edge landed
// with its own type and property: an operation shared by two calls, or one
// reused before its write ended, would mix them.
func TestAddEdgeLabeledWithPropertyBackendConcurrent(t *testing.T) {
	g := openPagedLPG(t).LPG()
	const (
		workers = 4
		per     = 50
	)
	src := func(w int) string { return "w" + strconv.Itoa(w) }
	dst := func(w, i int) string { return "d" + strconv.Itoa(w) + "_" + strconv.Itoa(i) }
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range per {
				if err := g.AddEdgeLabeledWithProperty(src(w), dst(w, i), int64(i), "R"+src(w), "p", lpg.Int64Value(int64(w*1000+i))); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	ctx := context.Background()
	for w := range workers {
		for i := range per {
			labels := g.EdgeLabels(src(w), dst(w, i))
			if len(labels) != 1 || labels[0] != "R"+src(w) {
				t.Fatalf("edge %s->%s: type %v, want [R%s]", src(w), dst(w, i), labels, src(w))
			}
			props, err := g.EdgePropertiesCtx(ctx, src(w), dst(w, i))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := props["p"], lpg.Int64Value(int64(w*1000+i)); len(props) != 1 || got != want {
				t.Fatalf("edge %s->%s: properties %v, want p=%v", src(w), dst(w, i), props, want)
			}
		}
	}
}
