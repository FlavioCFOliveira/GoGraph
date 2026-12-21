package concurrency

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

const (
	// adjSources is the size of the source pool all goroutines share, so
	// writers of one source contend on its entry and its shard.
	adjSources = 64
	// adjDsts is the size of the destination pool all goroutines share, so
	// destination interning races across goroutines.
	adjDsts = 512
	// adjDstBase separates destination keys from source keys.
	adjDstBase = 1 << 30
)

// edgeStore is the write surface the AdjList workers drive; the detector
// tests substitute broken implementations.
type edgeStore interface {
	AddEdge(src, dst int, w float64) error
	RemoveEdge(src, dst int) error
}

// adjWeight is the weight of every src→dst edge: one value per pair, so
// removing "the first matching slot" is the same multiset change whatever
// the slot order.
func adjWeight(src, dst int) float64 { return float64(src)*1e4 + float64(dst-adjDstBase) }

// adjModel is one goroutine's serial model: the multiset of destinations of
// the edges it added and has not removed, per source, and the number of
// ErrShardFull results it observed. A goroutine removes only edges it added
// itself, and every edge of one (src, dst) pair carries the same weight, so
// the final multiplicity of each pair is the sum over the goroutines' models
// whatever the interleaving: adds commute, and each removal finds the
// remover's own earlier copy still present.
type adjModel struct {
	dsts map[int][]int
	full int
}

// adjOutcome is the comparison of one run with its models.
type adjOutcome struct {
	diffs []string
	full  int
}

// runAdjList drives a fresh AdjList at level with ops operations through
// wrap(a), then compares it with the per-goroutine models.
func runAdjList(t *testing.T, env *testfw.Env, level, ops, shardCap int, wrap func(*adjlist.AdjList[int, float64]) edgeStore) adjOutcome {
	t.Helper()
	a := adjlist.New[int, float64](adjlist.Config{MaxShardCapacity: shardCap})
	st := wrap(a)
	models := make([]adjModel, level)
	stress.Run(t, env, stress.Config{
		Workers: []stress.Worker{func(_ context.Context, g *stress.Goroutine) error {
			m, err := adjWork(a, st, g, shardCap)
			models[g.Index] = m
			return err
		}},
		Ops:    ops,
		Levels: []int{level},
	})
	return compareAdjList(a, models)
}

// adjWork is one goroutine's workload on the shared sources: 60 % AddEdge,
// 40 % RemoveEdge (mostly of an edge it added, otherwise of a pair never
// added).
func adjWork(a *adjlist.AdjList[int, float64], st edgeStore, g *stress.Goroutine, shardCap int) (adjModel, error) {
	const unknown, ok, full = 0, 1, 2
	m := adjModel{dsts: make(map[int][]int, adjSources)}
	status := make(map[int]int, adjSources)
	r := g.Rand
	for range g.Ops {
		if g.Stopped() {
			break
		}
		src := r.IntN(adjSources)
		cur := m.dsts[src]
		if r.IntN(10) < 6 || len(cur) == 0 {
			dst := adjDstBase + r.IntN(adjDsts)
			err := st.AddEdge(src, dst, adjWeight(src, dst))
			switch {
			case err == nil:
				if status[src] == full {
					return m, fmt.Errorf("AddEdge(%d, %d) succeeded after the same source returned ErrShardFull", src, dst)
				}
				status[src] = ok
				m.dsts[src] = append(cur, dst)
			case errors.Is(err, adjlist.ErrShardFull):
				if shardCap == 0 {
					return m, fmt.Errorf("AddEdge(%d, %d): ErrShardFull without a shard cap", src, dst)
				}
				if status[src] == ok {
					return m, fmt.Errorf("AddEdge(%d, %d) returned ErrShardFull after the same source succeeded", src, dst)
				}
				// Every AddEdge on this source fails (its NodeID is fixed), so
				// no goroutine can have published an edge for it.
				if n := entryLen(a, src); n != 0 {
					return m, fmt.Errorf("AddEdge(%d, %d) returned ErrShardFull but the source publishes %d edges", src, dst, n)
				}
				status[src] = full
				m.full++
			default:
				return m, fmt.Errorf("AddEdge(%d, %d): %w", src, dst, err)
			}
			continue
		}
		var dst int
		if r.IntN(5) > 0 {
			i := r.IntN(len(cur))
			dst = cur[i]
			cur[i] = cur[len(cur)-1]
			m.dsts[src] = cur[:len(cur)-1]
		} else {
			dst = adjDstBase + adjDsts + r.IntN(adjDsts) // never added: a no-op
		}
		if err := st.RemoveEdge(src, dst); err != nil {
			return m, fmt.Errorf("RemoveEdge(%d, %d): %w", src, dst, err)
		}
	}
	return m, nil
}

// entryLen is the number of out-edges a currently publishes for src.
func entryLen(a *adjlist.AdjList[int, float64], src int) int {
	id, ok := a.Mapper().Lookup(src)
	if !ok {
		return 0
	}
	nb, _ := a.LoadEntry(id)
	return len(nb)
}

// compareAdjList compares a with the union of the models, source by source:
// an edge the models hold and a lacks is a lost write, an edge a holds and
// the models lack is a phantom.
func compareAdjList(a *adjlist.AdjList[int, float64], models []adjModel) adjOutcome {
	var out adjOutcome
	total := 0
	for _, m := range models {
		out.full += m.full
	}
	for src := range adjSources {
		var want []int
		for _, m := range models {
			want = append(want, m.dsts[src]...)
		}
		slices.Sort(want)
		total += len(want)
		var got []int
		for dst, w := range a.Neighbours(src) {
			got = append(got, dst)
			if w != adjWeight(src, dst) {
				out.diffs = append(out.diffs, fmt.Sprintf("corrupt weight: %d→%d has %v, want %v", src, dst, w, adjWeight(src, dst)))
			}
		}
		slices.Sort(got)
		lost, phantom := multisetDiff(want, got)
		for _, d := range lost {
			out.diffs = append(out.diffs, fmt.Sprintf("lost write: %d→%d", src, d))
		}
		for _, d := range phantom {
			out.diffs = append(out.diffs, fmt.Sprintf("phantom: %d→%d", src, d))
		}
	}
	if size := a.Size(); size != uint64(total) {
		out.diffs = append(out.diffs, fmt.Sprintf("size %d, model %d", size, total))
	}
	return out
}

// multisetDiff returns the elements of the sorted want missing from the
// sorted got, and the elements of got missing from want, with multiplicity.
func multisetDiff(want, got []int) (missing, extra []int) {
	i, j := 0, 0
	for i < len(want) && j < len(got) {
		switch {
		case want[i] == got[j]:
			i++
			j++
		case want[i] < got[j]:
			missing = append(missing, want[i])
			i++
		default:
			extra = append(extra, got[j])
			j++
		}
	}
	return append(missing, want[i:]...), append(extra, got[j:]...)
}

// direct drives the AdjList itself.
func direct(a *adjlist.AdjList[int, float64]) edgeStore { return a }

// TestAdjListWritersMatchSerialModel runs concurrent AddEdge and RemoveEdge at
// every level and requires the end state to equal the per-goroutine serial
// models; with a shard cap of one slot, ErrShardFull must occur, publish
// nothing, and be stable per source.
func TestAdjListWritersMatchSerialModel(t *testing.T) {
	env := testfw.Begin(t)
	levels := stress.Levels(env)
	ops := testfw.AtLeast(env.Rand(), 3000)
	cases := []struct {
		name     string
		shardCap int
	}{
		{"unbounded", 0},
		{"shard-cap-1", 1},
	}
	for _, tc := range cases {
		for _, level := range levels {
			t.Run(fmt.Sprintf("%s/level=%d", tc.name, level), func(t *testing.T) {
				env := testfw.Begin(t)
				out := runAdjList(t, env, level, ops, tc.shardCap, direct)
				if len(out.diffs) > 0 {
					t.Fatalf("%d differences from the serial model, first: %s", len(out.diffs), strings.Join(out.diffs[:min(10, len(out.diffs))], "; "))
				}
				if tc.shardCap > 0 && out.full == 0 {
					t.Fatalf("no ErrShardFull with a shard cap of %d: the cap row proves nothing", tc.shardCap)
				}
			})
		}
	}
}

// lossyStore drops every 50th AddEdge while reporting success: a lost write.
type lossyStore struct {
	a *adjlist.AdjList[int, float64]
	n atomic.Int64
}

func (s *lossyStore) AddEdge(src, dst int, w float64) error {
	if s.n.Add(1)%50 == 0 {
		return nil
	}
	return s.a.AddEdge(src, dst, w)
}

func (s *lossyStore) RemoveEdge(src, dst int) error { return s.a.RemoveEdge(src, dst) }

// duplicatingStore applies every 50th AddEdge twice: a phantom edge.
type duplicatingStore struct {
	a *adjlist.AdjList[int, float64]
	n atomic.Int64
}

func (s *duplicatingStore) AddEdge(src, dst int, w float64) error {
	if s.n.Add(1)%50 == 0 {
		if err := s.a.AddEdge(src, dst, w); err != nil {
			return err
		}
	}
	return s.a.AddEdge(src, dst, w)
}

func (s *duplicatingStore) RemoveEdge(src, dst int) error { return s.a.RemoveEdge(src, dst) }

// TestAdjListDetectorsFire requires the model comparison to report a lost
// write for a store that drops writes and a phantom for one that duplicates
// them.
func TestAdjListDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name string
		wrap func(*adjlist.AdjList[int, float64]) edgeStore
		want string
	}{
		{"lost-write", func(a *adjlist.AdjList[int, float64]) edgeStore { return &lossyStore{a: a} }, "lost write: "},
		{"phantom", func(a *adjlist.AdjList[int, float64]) edgeStore { return &duplicatingStore{a: a} }, "phantom: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			out := runAdjList(t, env, stress.MaxShortLevel, 2000, 0, tc.wrap)
			found := slices.ContainsFunc(out.diffs, func(d string) bool { return strings.HasPrefix(d, tc.want) })
			if !found {
				t.Fatalf("the comparison did not report %q; differences: %v", tc.want, out.diffs)
			}
		})
	}
}
