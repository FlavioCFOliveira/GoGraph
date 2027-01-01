package search_test

import (
	"context"
	"iter"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// foreignSource is a source the algorithms do not know: they range over the sequences of
// its Out and In.
type foreignSource struct {
	s     search.AdjacencySource[int64]
	calls int
}

func (f *foreignSource) Has(ctx context.Context, n graph.NodeID) (bool, error) {
	return f.s.Has(ctx, n)
}

func (f *foreignSource) Out(ctx context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	f.calls++
	return f.s.Out(ctx, n)
}

func (f *foreignSource) In(ctx context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	f.calls++
	return f.s.In(ctx, n)
}

func (f *foreignSource) Err() error { return f.s.Err() }

// TestSourceLoopsAllocateNoSequence_4103: a sequence of Out or In is a function value of its
// own, so that a kept one stays at its node. The algorithms do not pay for it: over a source
// of this package each saves the allocation that every call costs over a foreign one.
func TestSourceLoopsAllocateNoSequence_4103(t *testing.T) {
	testfw.Begin(t)
	const n = 200
	arcs := map[graph.NodeID][]search.Arc[int64]{}
	back := map[graph.NodeID][]search.Arc[int64]{}
	for i := range graph.NodeID(n - 1) {
		arcs[i] = []search.Arc[int64]{{To: i + 1, Weight: 1}}
		back[i+1] = []search.Arc[int64]{{To: i, Weight: 1}}
	}
	own := search.NewCSRSource(conformCSR(n, arcs), conformCSR(n, back))
	ctx := t.Context()
	acct := oracle.NewAccount(t, 0)
	all := func(graph.NodeID, int) bool { return true }
	for name, run := range map[string]func(s search.AdjacencySource[int64]) error{
		"BFS": func(s search.AdjacencySource[int64]) error { return search.BFSSource(ctx, s, 0, acct, all) },
		"DFS": func(s search.AdjacencySource[int64]) error { return search.DFSSource(ctx, s, 0, acct, all) },
		"Dijkstra": func(s search.AdjacencySource[int64]) error {
			d, err := search.DijkstraSource(ctx, s, 0, acct)
			if err == nil {
				d.Release()
			}
			return err
		},
		"BellmanFord": func(s search.AdjacencySource[int64]) error {
			d, err := search.BellmanFordSource(ctx, s, 0, acct)
			if err == nil {
				d.Release()
			}
			return err
		},
		"AStar": func(s search.AdjacencySource[int64]) error {
			_, _, err := search.AStarSource(ctx, s, 0, n-1, func(graph.NodeID) int64 { return 0 }, acct)
			return err
		},
		"BiBFS": func(s search.AdjacencySource[int64]) error {
			_, err := search.BiBFSSource(ctx, s, 0, n-1, acct)
			return err
		},
		"BidirectionalDijkstra": func(s search.AdjacencySource[int64]) error {
			_, _, err := search.BidirectionalDijkstraSource(ctx, s, 0, n-1, acct)
			return err
		},
		"PushPageRank": func(s search.AdjacencySource[int64]) error {
			_, err := centrality.PersonalisedPushPageRankSource(ctx, s, 0, centrality.PPRPushOptions{Epsilon: 1e-3}, acct)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			foreign := &foreignSource{s: own}
			var err error
			allocs := func(s search.AdjacencySource[int64]) float64 {
				return testing.AllocsPerRun(20, func() {
					if e := run(s); e != nil {
						err = e
					}
				})
			}
			mine, theirs := allocs(own), allocs(foreign)
			if err != nil {
				t.Fatal(err)
			}
			calls := float64(foreign.calls) / 21 // AllocsPerRun makes one run more
			t.Logf("%.0f calls of Out and In; %.0f allocations, %.0f over a foreign source", calls, mine, theirs)
			// A tenth is left for the pools, which the race detector empties at random.
			if calls < 10 || theirs-mine < calls*0.9 {
				t.Errorf("%.0f calls of Out and In save %.0f allocations, want one for each", calls, theirs-mine)
			}
		})
	}
}

// TestKeptSequencesOfTheInterface_4103 is the case of the report: two sequences are taken
// before the first is ranged over.
func TestKeptSequencesOfTheInterface_4103(t *testing.T) {
	testfw.Begin(t)
	s := search.NewCSRSource(conformCSR(5, map[graph.NodeID][]search.Arc[int64]{
		0: {{To: 1}, {To: 2}}, 3: {{To: 4}},
	}), nil)
	ctx := t.Context()
	a, b, in := s.Out(ctx, 0), s.Out(ctx, 3), s.In(ctx, 3)
	for want, seq := range map[int]iter.Seq[search.Arc[int64]]{2: a, 1: b} {
		n := 0
		for range seq {
			n++
		}
		if n != want || s.Err() != nil {
			t.Errorf("%d arcs, Err %v; want %d", n, s.Err(), want)
		}
	}
	for range in {
		t.Error("In yields an arc without a reverse CSR")
	}
	if err := s.Err(); err != search.ErrNoReverse { //nolint:errorlint // the sentinel itself
		t.Errorf("Err = %v, want search.ErrNoReverse", err)
	}
}
