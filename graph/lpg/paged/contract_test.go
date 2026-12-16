package paged_test

// contract_test.go — the graph.GraphV2 behavioural suite of sprint 382 task
// 3482, run unchanged against every constructor of an *lpg.Graph:
//
//   - lpg.New: the in-memory engine kept until its retirement (task 3497), the
//     reference the paged engine must match;
//   - paged.OpenInMemory: the paged engine's in-memory mode (D3a);
//   - store.OpenPaged: the store-backed constructor over a durable directory.
//
// Every read goes through the *lpg.Graph a caller holds, so the routing of
// graph/lpg backend.go (Order, Size, HasEdge, View, AddNode, AddEdge,
// RemoveEdge, CloseCtx) is exercised, not only paged.Graph. Store directories
// follow TMPDIR (the RAM drive in targeted runs).

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// contractEngine is one constructor of the suite. open returns the graph
// with a nil-free backend contract: backed reports whether the graph must
// carry a storage backend.
type contractEngine struct {
	name   string
	backed bool
	open   func(t *testing.T) *lpg.Graph[int, int64]
}

// smallPaged keeps each paged store small and quiet: a 4 MiB cache, four
// undo streams, and no background checkpoint during a test.
func smallPaged() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            4,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
	}
}

// closeGraph closes g with a bounded deadline, failing the test on error.
func closeGraph(t *testing.T, g *lpg.Graph[int, int64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.CloseCtx(ctx); err != nil {
		t.Errorf("CloseCtx: %v", err)
	}
}

func contractEngines() []contractEngine {
	return []contractEngine{
		{name: "lpg.NewCtx", backed: true, open: func(t *testing.T) *lpg.Graph[int, int64] {
			g, err := lpg.NewCtx[int, int64](t.Context(), lpg.Config{PageCacheBytes: 4 << 20}, codec.Int(), codec.Int64Weight())
			if err != nil {
				t.Fatalf("NewCtx: %v", err)
			}
			t.Cleanup(func() { closeGraph(t, g) })
			return g
		}},
		{name: "paged.OpenInMemory", backed: true, open: func(t *testing.T) *lpg.Graph[int, int64] {
			pg, err := paged.OpenInMemory(t.Context(), paged.Config[int, int64]{
				Codec: codec.Int(), WeightCodec: codec.Int64Weight(),
			}, smallPaged())
			if err != nil {
				t.Fatalf("OpenInMemory: %v", err)
			}
			g := lpgOf(pg)
			t.Cleanup(func() { closeGraph(t, g) })
			return g
		}},
		{name: "store.OpenPaged", backed: true, open: func(t *testing.T) *lpg.Graph[int, int64] {
			o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"), store.Options[int, int64]{
				Codec: codec.Int(), WeightCodec: codec.Int64Weight(),
			}, smallPaged())
			if err != nil {
				t.Fatalf("OpenPaged: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := o.CloseCtx(ctx); err != nil {
					t.Errorf("Opened.CloseCtx: %v", err)
				}
			})
			return o.Graph()
		}},
	}
}

// neighbours collects the out-neighbours of n through v as a multiset
// "neighbour/weight" -> count, and returns v.Err after the iteration.
func neighbours(ctx context.Context, v graph.View[int, int64], n int) (map[[2]int64]int, error) {
	got := map[[2]int64]int{}
	for k, w := range v.Neighbours(ctx, n) {
		got[[2]int64{int64(k), w}]++
	}
	return got, v.Err()
}

// mustCount checks g.Order and g.Size.
func mustCount(t *testing.T, g graph.GraphV2[int, int64], order, size uint64) {
	t.Helper()
	ctx := t.Context()
	if n, err := g.Order(ctx); err != nil || n != order {
		t.Fatalf("Order = %d, %v; want %d, nil", n, err, order)
	}
	if n, err := g.Size(ctx); err != nil || n != size {
		t.Fatalf("Size = %d, %v; want %d, nil", n, err, size)
	}
}

// mustHas checks g.HasEdge(src, dst).
func mustHas(t *testing.T, g graph.GraphV2[int, int64], src, dst int, want bool) {
	t.Helper()
	if ok, err := g.HasEdge(t.Context(), src, dst); err != nil || ok != want {
		t.Fatalf("HasEdge(%d, %d) = %v, %v; want %v, nil", src, dst, ok, err, want)
	}
}

// contractCase is one behaviour of the suite.
type contractCase struct {
	name string
	run  func(t *testing.T, g *lpg.Graph[int, int64])
}

// contractCases returns the behaviours every constructor must show.
func contractCases() []contractCase {
	return append(topologyCases(), viewCases()...)
}

// topologyCases are the writes and point reads of graph.GraphV2.
func topologyCases() []contractCase {
	return []contractCase{
		{"Empty", func(t *testing.T, g *lpg.Graph[int, int64]) {
			mustCount(t, g, 0, 0)
			mustHas(t, g, 1, 2, false)
		}},
		{"AddNodeIdempotent", func(t *testing.T, g *lpg.Graph[int, int64]) {
			for range 2 {
				if err := g.AddNode(1); err != nil {
					t.Fatal(err)
				}
			}
			mustCount(t, g, 1, 0)
		}},
		{"AddEdgeParallelAndDirected", func(t *testing.T, g *lpg.Graph[int, int64]) {
			for _, e := range [][3]int{{1, 2, 5}, {1, 2, 7}, {2, 3, 1}} {
				if err := g.AddEdge(e[0], e[1], int64(e[2])); err != nil {
					t.Fatal(err)
				}
			}
			mustCount(t, g, 3, 3)
			mustHas(t, g, 1, 2, true)
			mustHas(t, g, 2, 1, false)
			mustHas(t, g, 1, 99, false)
			mustHas(t, g, 99, 1, false)
		}},
		{"Neighbours", func(t *testing.T, g *lpg.Graph[int, int64]) {
			for _, e := range [][3]int{{1, 2, 5}, {1, 2, 7}, {1, 1, 3}, {2, 3, 1}} {
				if err := g.AddEdge(e[0], e[1], int64(e[2])); err != nil {
					t.Fatal(err)
				}
			}
			v, err := g.View(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			got, err := neighbours(t.Context(), v, 1)
			want := map[[2]int64]int{{2, 5}: 1, {2, 7}: 1, {1, 3}: 1}
			if err != nil || !maps.Equal(got, want) {
				t.Fatalf("Neighbours(1) = %v, %v; want %v, nil", got, err, want)
			}
			if got, err := neighbours(t.Context(), v, 99); err != nil || len(got) != 0 {
				t.Fatalf("Neighbours(unknown) = %v, %v; want empty, nil", got, err)
			}
			if got, err := neighbours(t.Context(), v, 3); err != nil || len(got) != 0 {
				t.Fatalf("Neighbours(sink) = %v, %v; want empty, nil", got, err)
			}
		}},
		{"RemoveEdge", func(t *testing.T, g *lpg.Graph[int, int64]) {
			for _, w := range []int64{5, 7} {
				if err := g.AddEdge(1, 2, w); err != nil {
					t.Fatal(err)
				}
			}
			// Absent edge and unknown endpoints: no-op, no error.
			for _, e := range [][2]int{{2, 1}, {1, 99}, {98, 99}} {
				if err := g.RemoveEdge(e[0], e[1]); err != nil {
					t.Fatalf("RemoveEdge(%d, %d) = %v, want nil", e[0], e[1], err)
				}
			}
			mustCount(t, g, 2, 2)
			if err := g.RemoveEdge(1, 2); err != nil {
				t.Fatal(err)
			}
			// One call removes one of the parallel edges; the endpoints stay.
			mustCount(t, g, 2, 1)
			mustHas(t, g, 1, 2, true)
			if err := g.RemoveEdge(1, 2); err != nil {
				t.Fatal(err)
			}
			mustCount(t, g, 2, 0)
			mustHas(t, g, 1, 2, false)
		}},
	}
}

// viewCases are the views of graph.GraphV2 and ctx cancellation.
func viewCases() []contractCase {
	return []contractCase{
		{"ViewIsPinned", func(t *testing.T, g *lpg.Graph[int, int64]) {
			if err := g.AddEdge(1, 2, 1); err != nil {
				t.Fatal(err)
			}
			v, err := g.View(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			if err := g.AddEdge(3, 4, 2); err != nil {
				t.Fatal(err)
			}
			if err := g.RemoveEdge(1, 2); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if n, err := v.Order(ctx); err != nil || n != 2 {
				t.Fatalf("view Order = %d, %v; want 2 (pinned)", n, err)
			}
			if n, err := v.Size(ctx); err != nil || n != 1 {
				t.Fatalf("view Size = %d, %v; want 1 (pinned)", n, err)
			}
			if ok, err := v.HasEdge(ctx, 1, 2); err != nil || !ok {
				t.Fatalf("view HasEdge(1, 2) = %v, %v; want true (pinned)", ok, err)
			}
			if ok, err := v.HasEdge(ctx, 3, 4); err != nil || ok {
				t.Fatalf("view HasEdge(3, 4) = %v, %v; want false (pinned)", ok, err)
			}
			mustCount(t, g, 4, 1)
		}},
		{"ViewClosed", func(t *testing.T, g *lpg.Graph[int, int64]) {
			if err := g.AddEdge(1, 2, 1); err != nil {
				t.Fatal(err)
			}
			v, err := g.View(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			v.Close()
			v.Close() // idempotent
			ctx := t.Context()
			if _, err := v.Order(ctx); !errors.Is(err, graph.ErrViewClosed) {
				t.Fatalf("Order after Close: %v, want ErrViewClosed", err)
			}
			if _, err := v.Size(ctx); !errors.Is(err, graph.ErrViewClosed) {
				t.Fatalf("Size after Close: %v, want ErrViewClosed", err)
			}
			if _, err := v.HasEdge(ctx, 1, 2); !errors.Is(err, graph.ErrViewClosed) {
				t.Fatalf("HasEdge after Close: %v, want ErrViewClosed", err)
			}
			got, err := neighbours(ctx, v, 1)
			if len(got) != 0 || !errors.Is(err, graph.ErrViewClosed) {
				t.Fatalf("Neighbours after Close = %v, Err %v; want nothing, ErrViewClosed", got, err)
			}
		}},
		{"CancelledContext", func(t *testing.T, g *lpg.Graph[int, int64]) {
			if err := g.AddEdge(1, 2, 1); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := g.Order(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("Order: %v, want context.Canceled", err)
			}
			if _, err := g.Size(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("Size: %v, want context.Canceled", err)
			}
			if _, err := g.HasEdge(ctx, 1, 2); !errors.Is(err, context.Canceled) {
				t.Fatalf("HasEdge: %v, want context.Canceled", err)
			}
			if v, err := g.View(ctx); !errors.Is(err, context.Canceled) || v != nil {
				t.Fatalf("View = %v, %v; want nil, context.Canceled", v, err)
			}
			v, err := g.View(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			if _, err := v.Order(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("view Order: %v, want context.Canceled", err)
			}
			if _, err := v.Size(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("view Size: %v, want context.Canceled", err)
			}
			if _, err := v.HasEdge(ctx, 1, 2); !errors.Is(err, context.Canceled) {
				t.Fatalf("view HasEdge: %v, want context.Canceled", err)
			}
			got, err := neighbours(ctx, v, 1)
			if len(got) != 0 || !errors.Is(err, context.Canceled) {
				t.Fatalf("Neighbours = %v, Err %v; want nothing, context.Canceled", got, err)
			}
			// The failure is sticky on the view; the graph is unaffected.
			if err := v.Err(); !errors.Is(err, context.Canceled) {
				t.Fatalf("Err after a later call: %v, want context.Canceled", err)
			}
			mustCount(t, g, 2, 1)
		}},
	}
}

// TestGraphV2Contract runs the behavioural suite on every constructor.
func TestGraphV2Contract(t *testing.T) {
	t.Parallel()
	cases := contractCases()
	for _, e := range contractEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					g := e.open(t)
					if got := g.Backend() != nil; got != e.backed {
						t.Fatalf("Backend() != nil is %v, want %v", got, e.backed)
					}
					c.run(t, g)
				})
			}
		})
	}
}
