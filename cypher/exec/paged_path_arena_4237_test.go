package exec

// paged_path_arena_4237_test.go — the pooled arrays of allShortestPaths (rmp #4237).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// layered returns the edges of a graph of layers of width nodes, each joined to every node of the
// next: width^(layers-2) shortest paths from node 0 to node (layers-1)*width.
func layered(layers, width int) (n int, edges [][3]int) {
	for l := range layers - 1 {
		for a := range width {
			for b := range width {
				edges = append(edges, [3]int{l*width + a, (l+1)*width + b, 0})
			}
		}
	}
	return layers * width, edges
}

func allPaths(t *testing.T, op *PagedAllShortestPaths) (rows []expr.Value) {
	t.Helper()
	var row Row
	for {
		ok, err := op.Next(&row)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return rows
		}
		rows = append(rows, row[len(row)-1])
	}
}

// The second of two equal statements begins with the arrays of the first and does not grow them,
// and the paths that the first returned do not change.
func TestAllShortestPathsReusesArrays_4237(t *testing.T) {
	testfw.Begin(t)
	n, edges := layered(6, 8)
	tg := newTreeGraph(t, n, edges, []string{"R"})
	// The ids of the nodes do not follow the order in which they were made.
	view, ok := tg.ps.(interface {
		NodeIDOf(ctx context.Context, key string) (graph.NodeID, bool, error)
	})
	if !ok {
		t.Fatalf("%T finds no node by its key", tg.ps)
	}
	id := func(i int) uint64 {
		id, found, err := view.NodeIDOf(t.Context(), fmt.Sprintf("n%04d", i))
		if err != nil || !found {
			t.Fatalf("node %d: %v, %v", i, found, err)
		}
		return uint64(id)
	}
	input := []Row{pairRow(id(0), id(n-8)), pairRow(id(0), id(n-1))}
	var first []expr.Value
	var want string
	for range 50 { // under the race detector a sync.Pool drops some of what it is given
		op := NewPagedAllShortestPaths(&treeRowsOp{rows: input}, tg.ps, []string{"R"}, DirOut, 0, 1)
		if err := op.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		links, level, next := cap(op.s.links), cap(op.s.frontier), cap(op.s.next)
		got := allPaths(t, op)
		if first == nil {
			first, want = got, fmt.Sprint(got)
			if len(got) != 2*8*8*8*8 {
				t.Fatalf("%d paths", len(got))
			}
		} else if fmt.Sprint(got) != want {
			t.Fatal("the paths differ in a later statement")
		}
		reused := links > 0 && cap(op.s.links) == links && cap(op.s.frontier)+cap(op.s.next) == level+next
		if err := op.Close(); err != nil {
			t.Fatal(err)
		}
		if op.s.links != nil || op.s.levels != nil || op.s.frontier != nil || op.s.next != nil {
			t.Fatal("a closed operator keeps its arrays")
		}
		if reused {
			if fmt.Sprint(first) != want {
				t.Fatal("the paths of the first statement changed")
			}
			return
		}
	}
	t.Fatal("no statement reused the arrays of the one before")
}

// An array above its bound is dropped, and the others stay.
func TestPathArenaBounds_4237(t *testing.T) {
	testfw.Begin(t)
	s := pagedPathSearch{}
	s.takeArena()
	a := s.arena
	s.links = make([]pagedPredLink, 7, maxPooledLinks+1)
	s.levels, s.levelsN = map[uint64]pagedLevelNode{1: {}}, maxPooledLevels+1
	s.frontier = make([]uint64, 7, maxPooledLevel+1)
	s.next = make([]uint64, 7, maxPooledLevel)
	next := &s.next[0]
	s.putArena() // nothing else takes it from the pool before the look: the test is not parallel
	if a.links != nil || a.levels != nil || a.frontier != nil {
		t.Errorf("the pool keeps an array above its bound: %d links, %d levels, %d nodes", cap(a.links), len(a.levels), cap(a.frontier))
	}
	if cap(a.next) != maxPooledLevel || &a.next[:1][0] != next {
		t.Error("an array at its bound was dropped")
	}
}

// The statement is charged for what it takes, and takes nothing that is large for its limit.
func TestPathArenaCharged_4237(t *testing.T) {
	testfw.Begin(t)
	const links = 1 << 15 // 1 MiB
	for _, limit := range []int64{0, 64 << 20, 1 << 20} {
		s := pagedPathSearch{}
		ctx, st, err := memtrack.NewPool(0).Begin(t.Context(), 0, 0, limit)
		if err != nil {
			t.Fatal(err)
		}
		s.t.mem.Bind(memtrack.FromContext(ctx))
		a := &pathArena{links: make([]pagedPredLink, 0, links)}
		pathArenaPool.Put(a)
		s.takeArena()
		if s.arena == a { // else the pool gave another one, or none
			if took := cap(s.links) == links; took != (limit != 1<<20) {
				t.Errorf("limit %d: took the array: %t", limit, took)
			}
		}
		held := int64(cap(s.links))*pagedPredLinkBytes + int64(cap(s.frontier)+cap(s.next))*pagedU64Bytes
		if used := s.t.mem.Used(); used < held {
			t.Errorf("limit %d: %d bytes charged for %d held", limit, used, held)
		}
		s.t.mem.Close()
		s.drop()
		st.Close()
	}
}
