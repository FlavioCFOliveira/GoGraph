package traversal

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/extern"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
)

// visitor is the callback every traversal takes.
type visitor = func(node graph.NodeID, depth int) bool

// walk is one traversal entry point bound to its graph and source.
type walk struct {
	name string
	run  func(ctx context.Context, visit visitor) error
}

// record returns every visit of w.
func record(w walk) ([]oracle.Visit, error) {
	var out []oracle.Visit
	err := w.run(context.Background(), func(node graph.NodeID, depth int) bool {
		out = append(out, oracle.Visit{Node: node, Depth: depth})
		return true
	})
	return out, err
}

// checkStop verifies that a visit function returning false on visit k ends the
// walk there, after the first k visits of full.
func checkStop(w walk, full []oracle.Visit, k int) error {
	var got []oracle.Visit
	err := w.run(context.Background(), func(node graph.NodeID, depth int) bool {
		got = append(got, oracle.Visit{Node: node, Depth: depth})
		return len(got) < k
	})
	if err != nil {
		return fmt.Errorf("stopped at visit %d: %w", k, err)
	}
	if err := oracle.Identical(full[:k], got); err != nil {
		return fmt.Errorf("stopped at visit %d of %d: %w", k, len(full), err)
	}
	return nil
}

func bfsWalks[W any](c *csr.CSR[W], src graph.NodeID) []walk {
	return []walk{
		{"BFS", func(_ context.Context, v visitor) error { search.BFS(c, src, v); return nil }},
		{"BFSCtx", func(ctx context.Context, v visitor) error { return search.BFSCtx(ctx, c, src, v) }},
	}
}

func dfsWalks[W any](c *csr.CSR[W], src graph.NodeID) []walk {
	return []walk{
		{"DFS", func(_ context.Context, v visitor) error { search.DFS(c, src, v); return nil }},
		{"DFSCtx", func(ctx context.Context, v visitor) error { return search.DFSCtx(ctx, c, src, v) }},
	}
}

func directionOptWalks[W any](sym *csr.CSR[W], src graph.NodeID) []walk {
	return []walk{
		{"BFSDirectionOpt", func(_ context.Context, v visitor) error { search.BFSDirectionOpt(sym, src, v); return nil }},
		{"BFSDirectionOptCtx", func(ctx context.Context, v visitor) error { return search.BFSDirectionOptCtx(ctx, sym, src, v) }},
	}
}

func externWalks(r *csrfile.Reader, src graph.NodeID) []walk {
	return []walk{
		{"extern.BFS", func(_ context.Context, v visitor) error { return extern.BFS(r, src, v) }},
		{"extern.BFSCtx", func(ctx context.Context, v visitor) error { return extern.BFSCtx(ctx, r, src, v) }},
	}
}

// sources returns the sources to try on g: every id of a small graph, else the
// suggested endpoints, the id with most out-arcs (the hub) and two random ids;
// and always two ids outside the id space, from which nothing is visited.
func sources(r *rand.Rand, g *oracle.Graph[int64]) []graph.NodeID {
	out := []graph.NodeID{graph.NodeID(g.N), graph.NodeID(g.N + 1 + r.IntN(100))}
	if g.N <= 12 {
		for v := range g.N {
			out = append(out, graph.NodeID(v))
		}
		return out
	}
	hub := 0
	run := g.Out()
	for v := range run {
		if len(run[v]) > len(run[hub]) {
			hub = v
		}
	}
	return append(out, g.Source, g.Target, graph.NodeID(hub), graph.NodeID(r.IntN(g.N)), graph.NodeID(r.IntN(g.N)))
}

// judgeBFS requires the visit sequence of the FIFO search in run order, and the
// layer certificate.
func judgeBFS(g *oracle.Graph[int64], src graph.NodeID, got []oracle.Visit) error {
	return errors.Join(oracle.CheckBFS(g, src, got), oracle.Identical(oracle.BFS(g, src), got))
}

// judgeDepths requires the reference's depth map and the layer certificate, in
// any order within a level.
func judgeDepths(g *oracle.Graph[int64], src graph.NodeID, got []oracle.Visit) error {
	if err := oracle.CheckBFS(g, src, got); err != nil {
		return err
	}
	return oracle.Identical(oracle.Depths(g.N, oracle.BFS(g, src)), oracle.Depths(g.N, got))
}

func judgeDFS(g *oracle.Graph[int64], src graph.NodeID, got []oracle.Visit) error {
	return errors.Join(oracle.CheckDFS(g, src, got), oracle.Identical(oracle.DFS(g, src), got))
}

// checkWalks runs every walk, judges it, stops it early at a random visit, and
// returns the number of answers compared.
func checkWalks(t *testing.T, r *rand.Rand, walks []walk, judge func(got []oracle.Visit) error) int {
	t.Helper()
	compared := 0
	for _, w := range walks {
		got, err := record(w)
		if err == nil {
			err = judge(got)
		}
		if err == nil && len(got) > 0 {
			err = checkStop(w, got, 1+r.IntN(len(got)))
			compared++
		}
		if err != nil {
			t.Errorf("%s: %v", w.name, err)
		}
		compared++
	}
	return compared
}

func TestBFS(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 4, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		r, c, compared := env.Rand(), g.CSR(t), 0
		for _, src := range sources(r, g) {
			compared += checkWalks(t, r, bfsWalks(c, src), func(got []oracle.Visit) error { return judgeBFS(g, src, got) })
		}
		return compared
	})
}

func TestDFS(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 4, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		r, c, compared := env.Rand(), g.CSR(t), 0
		for _, src := range sources(r, g) {
			compared += checkWalks(t, r, dfsWalks(c, src), func(got []oracle.Visit) error { return judgeDFS(g, src, got) })
		}
		return compared
	})
}

// TestBFSDirectionOpt runs on S(g) only: a non-symmetric CSR is outside the
// documented contract.
func TestBFSDirectionOpt(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 4, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		r, sym, c, compared := env.Rand(), g.Symmetric(), g.CSR(t).BuildSymmetric(), 0
		for _, src := range sources(r, g) {
			compared += checkWalks(t, r, directionOptWalks(c, src), func(got []oracle.Visit) error { return judgeDepths(sym, src, got) })
		}
		return compared
	})
}

func openFile(t *testing.T, dir string, c *csr.CSR[int64]) *csrfile.Reader {
	t.Helper()
	path := filepath.Join(dir, "graph.csr")
	if _, err := csrfile.WriteToFile(path, c); err != nil {
		t.Fatal(err)
	}
	r, err := csrfile.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestExternBFS(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 2, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		r, compared := env.Rand(), 0
		f := openFile(t, env.TempDir(), g.CSR(t))
		for _, src := range sources(r, g) {
			compared += checkWalks(t, r, externWalks(f, src), func(got []oracle.Visit) error { return judgeDepths(g, src, got) })
		}
		if err := f.Close(); err != nil {
			t.Error(err)
		}
		for _, w := range externWalks(f, g.Source) {
			if got, err := record(w); !errors.Is(err, csrfile.ErrReaderClosed) || len(got) > 0 {
				t.Errorf("%s on a closed reader: %d visits, error %v, want ErrReaderClosed", w.name, len(got), err)
			}
			compared++
		}
		return compared
	})
}

// TestExternBFSBlocksClose closes the reader from another goroutine during the
// first visit: Close must wait for the traversal, which must be complete.
func TestExternBFSBlocksClose(t *testing.T) {
	env := testfw.Begin(t)
	g := oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 64})
	f := openFile(t, env.TempDir(), g.CSR(t))
	closed := make(chan error, 1)
	var got []oracle.Visit
	early := false
	err := extern.BFS(f, g.Source, func(node graph.NodeID, depth int) bool {
		if len(got) == 0 {
			go func() { closed <- f.Close() }()
			time.Sleep(20 * time.Millisecond) // time for a Close that does not wait to return
		}
		got = append(got, oracle.Visit{Node: node, Depth: depth})
		early = early || len(closed) > 0
		return true
	})
	if err != nil {
		t.Errorf("traversal: %v", err)
	}
	if err := <-closed; err != nil {
		t.Errorf("Close: %v", err)
	}
	if early {
		t.Error("Close returned during the traversal")
	}
	if err := judgeDepths(g, g.Source, got); err != nil {
		t.Error(err)
	}
}

// TestBFSMetamorphic compares production with itself on transformed inputs whose
// effect on the depths is known.
func TestBFSMetamorphic(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](oracle.DomainEmpty), 3, 32, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		r, compared := env.Rand(), 0
		run := func(h *oracle.Graph[int64], src graph.NodeID) []oracle.Visit {
			got, err := record(bfsWalks(h.CSR(t), src)[1])
			if err != nil {
				t.Error(err)
			}
			return got
		}
		base := run(g, g.Source)
		depth := oracle.Depths(g.N, base)
		// same requires depth[v] at id at[v] of h (v itself when at is nil).
		same := func(name string, h *oracle.Graph[int64], at []graph.NodeID) {
			src := g.Source
			if at != nil {
				src = at[src]
			}
			got := oracle.Depths(h.N, run(h, src))
			reached := 0
			for v, want := range depth {
				id := graph.NodeID(v)
				if at != nil {
					id = at[v]
				}
				if got[id] != want {
					t.Errorf("%s: depth of id %d is %d, want %d", name, v, got[id], want)
				}
			}
			for _, d := range got {
				if d >= 0 {
					reached++
				}
			}
			if reached != len(base) {
				t.Errorf("%s: %d ids reached, want %d", name, reached, len(base))
			}
			compared++
		}
		perm := oracle.RandomPerm(r, g.N)
		same("relabel", g.Relabel(perm), perm)
		same("arc order", g.ShuffleArcs(r), nil)
		same("parallel arcs and loops", g.Duplicate(1+r.IntN(3)).WithArcs(oracle.Arc[int64]{From: g.Source, To: g.Source}), nil)
		wide, at := g.Interleave(r, 1+r.IntN(3), 1+r.IntN(3))
		same("interleaved ids", wide, at)
		h := oracle.Generate[int64](r, oracle.DomainCyc, oracle.Spec{N: 8})
		if err := oracle.Identical(base, run(g.Union(h), g.Source)); err != nil {
			t.Errorf("disjoint union: %v", err)
		}
		return compared + 1
	})
}

// biPath is one bidirectional entry point.
type biPath struct {
	name string
	run  func(src, dst graph.NodeID) ([]graph.NodeID, error)
}

func biWalks(ctx context.Context, c, rev *csr.CSR[int64]) []biPath {
	return []biPath{
		{"BiBFS", func(s, d graph.NodeID) ([]graph.NodeID, error) { return search.BiBFS(c, s, d) }},
		{"BiBFSCtx", func(s, d graph.NodeID) ([]graph.NodeID, error) { return search.BiBFSCtx(ctx, c, s, d) }},
		{"BiBFSOn", func(s, d graph.NodeID) ([]graph.NodeID, error) { return search.BiBFSOn(c, rev, s, d) }},
		{"BiBFSOnCtx", func(s, d graph.NodeID) ([]graph.NodeID, error) { return search.BiBFSOnCtx(ctx, c, rev, s, d) }},
	}
}

// judgeHopPath requires a path of hops arcs, or ErrNoPath and no path when hops
// is negative.
func judgeHopPath(g *oracle.Graph[int64], src, dst graph.NodeID, hops int, path []graph.NodeID, err error) error {
	if hops < 0 {
		if !errors.Is(err, search.ErrNoPath) || path != nil {
			return fmt.Errorf("%d→%d is unreachable: path %v, error %w, want ErrNoPath", src, dst, path, orNone(err))
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("%d→%d at distance %d: %w", src, dst, hops, err)
	}
	return oracle.CheckHopPath(g, src, dst, path, hops)
}

var errNone = errors.New("none")

// orNone names a nil error in a message that wraps one.
func orNone(err error) error {
	if err == nil {
		return errNone
	}
	return err
}

func TestBiBFS(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 4, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		compared := 0
		for _, h := range []*oracle.Graph[int64]{g, g.Symmetric()} {
			compared += checkBiBFS(t, env.Rand(), h)
		}
		return compared
	})
}

func checkBiBFS(t *testing.T, r *rand.Rand, g *oracle.Graph[int64]) int {
	t.Helper()
	c := g.CSR(t)
	rev := c.BuildReverse()
	flipped := rev.BuildReverse()
	compared := 0
	for _, src := range sources(r, g) {
		hops := oracle.Hops(g, src)
		for _, dst := range sources(r, g) {
			want := -1
			if src < graph.NodeID(g.N) && dst < graph.NodeID(g.N) {
				want = hops[dst]
			}
			var first []graph.NodeID
			for i, w := range biWalks(t.Context(), c, rev) {
				path, err := w.run(src, dst)
				if err := judgeHopPath(g, src, dst, want, path, err); err != nil {
					t.Errorf("%s: %v", w.name, err)
				}
				// On a symmetric CSR the plain entry points read c as its own
				// reverse, whose run order may differ from rev's.
				if i == 0 {
					first = path
				} else if !c.IsSymmetric() {
					if err := oracle.Identical(first, path); err != nil {
						t.Errorf("%s against BiBFS, %d→%d: %v", w.name, src, dst, err)
					}
				}
				compared++
			}
			back, err := search.BiBFSOn(rev, flipped, dst, src)
			if err := judgeHopPath(g.Reverse(), dst, src, want, back, err); err != nil {
				t.Errorf("reversed graph: %v", err)
			}
			compared++
		}
	}
	return compared
}
