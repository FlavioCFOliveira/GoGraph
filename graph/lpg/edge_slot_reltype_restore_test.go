package lpg

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// pairTypeState returns, for every destination in dsts, the per-slot inline
// types (by canonical ordinal) and the overflow list of the pair s→dst, the two
// halves of a pair's durable type state.
func pairTypeState(g *Graph[string, int64], dsts []string) map[string][2][]string {
	srcID, _ := g.adj.Mapper().Lookup("s")
	out := make(map[string][2][]string, len(dsts))
	for _, dst := range dsts {
		dstID, _ := g.adj.Mapper().Lookup(dst)
		var slots, over []string
		g.ForEachPairSlotRelTypeByID(srcID, dstID, func(ord int, name string) {
			slots = append(slots, fmt.Sprintf("%d:%s", ord, name))
		})
		g.ForEachPairOverflowRelTypeByID(srcID, dstID, func(name string) { over = append(over, name) })
		out[dst] = [2][]string{slots, over}
	}
	return out
}

// TestRestoreEdgeRelTypeSlots_MatchesSequentialSets pins the contract of
// [Graph.restoreEdgeRelTypeSlots]: applying a run of per-slot assignments in one
// call leaves the source's label column, every pair's overflow list (in order),
// and the missing count exactly as one SetEdgeRelTypeAtSlotByID per assignment,
// in the same order, would. The run covers parallel slots in non-canonical
// adjacency order (handle-carrying before handle-less), slots typed before the
// run, the same slot assigned twice, out-of-range ordinals, and a destination
// with no edge.
func TestRestoreEdgeRelTypeSlots_MatchesSequentialSets(t *testing.T) {
	names := []string{"A", "B", "C"}
	rapid.Check(t, func(t *rapid.T) {
		nDst := rapid.IntRange(1, 6).Draw(t, "nDst")
		seq := New[string, int64](adjlist.Config{})
		bulk := New[string, int64](adjlist.Config{})
		both := func(f func(g *Graph[string, int64]) error) {
			for _, g := range []*Graph[string, int64]{seq, bulk} {
				if err := f(g); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
		}
		// Intern the names in one order on both graphs, so the raw label
		// columns compare by value.
		for _, name := range names {
			both(func(g *Graph[string, int64]) error { _, err := g.Registry().Intern(name); return err })
		}
		dsts := make([]string, 0, nDst+1)
		for d := range nDst {
			dst := fmt.Sprintf("d%d", d)
			dsts = append(dsts, dst)
			for range rapid.IntRange(1, 3).Draw(t, "copies") {
				if rapid.Bool().Draw(t, "handle") {
					both(func(g *Graph[string, int64]) error { _, err := g.AddEdgeH("s", dst, 0); return err })
				} else {
					both(func(g *Graph[string, int64]) error { return g.AddEdge("s", dst, 0) })
				}
			}
		}
		both(func(g *Graph[string, int64]) error { return g.AddNode("orphan") })
		dsts = append(dsts, "orphan")

		srcID, _ := seq.adj.Mapper().Lookup("s")
		// Slots typed before the run, identically on both graphs.
		for range rapid.IntRange(0, 4).Draw(t, "pre") {
			dstID, _ := seq.adj.Mapper().Lookup(rapid.SampledFrom(dsts[:nDst]).Draw(t, "preDst"))
			ord := rapid.IntRange(0, 2).Draw(t, "preOrd")
			name := rapid.SampledFrom(names).Draw(t, "preName")
			both(func(g *Graph[string, int64]) error {
				_, err := g.SetEdgeRelTypeAtSlotByID(srcID, dstID, ord, name)
				return err
			})
		}

		n := rapid.IntRange(0, 40).Draw(t, "n")
		recs := make([]edgeSlotRelTypeRestore, 0, n)
		wantMissing := 0
		for range n {
			dstID, _ := seq.adj.Mapper().Lookup(rapid.SampledFrom(dsts).Draw(t, "dst"))
			ord := rapid.IntRange(-1, 3).Draw(t, "ord")
			name := rapid.SampledFrom(names).Draw(t, "name")
			placed, err := seq.SetEdgeRelTypeAtSlotByID(srcID, dstID, ord, name)
			if err != nil {
				t.Fatalf("SetEdgeRelTypeAtSlotByID: %v", err)
			}
			if !placed {
				wantMissing++
			}
			recs = append(recs, edgeSlotRelTypeRestore{Dst: dstID, Ordinal: ord, Name: name})
		}
		missing, err := bulk.restoreEdgeRelTypeSlots(srcID, recs)
		if err != nil {
			t.Fatalf("restoreEdgeRelTypeSlots: %v", err)
		}
		if missing != wantMissing {
			t.Fatalf("missing = %d, want %d", missing, wantMissing)
		}
		if got, want := bulk.adj.LoadEntryLabels(srcID), seq.adj.LoadEntryLabels(srcID); !slices.Equal(got, want) {
			t.Fatalf("label column = %v, want %v", got, want)
		}
		if got, want := pairTypeState(bulk, dsts), pairTypeState(seq, dsts); !reflect.DeepEqual(got, want) {
			t.Fatalf("pair type state differs:\n bulk %v\n seq  %v", got, want)
		}
		for _, dst := range dsts {
			if got, want := bulk.EdgeLabels("s", dst), seq.EdgeLabels("s", dst); !reflect.DeepEqual(got, want) {
				t.Fatalf("EdgeLabels(s, %s) = %v, want %v", dst, got, want)
			}
		}
	})
}

// TestRestoreEdgeRelTypeSlots_LeavesPriorColumnIntact pins the isolation half:
// the label column a reader loaded before the call keeps every entry it held.
func TestRestoreEdgeRelTypeSlots_LeavesPriorColumnIntact(t *testing.T) {
	g := New[string, int64](adjlist.Config{})
	const deg = 32
	for d := range deg {
		if err := g.AddEdge("s", fmt.Sprintf("d%d", d), 0); err != nil {
			t.Fatal(err)
		}
	}
	srcID, _ := g.adj.Mapper().Lookup("s")
	d0, _ := g.adj.Mapper().Lookup("d0")
	if _, err := g.SetEdgeRelTypeAtSlotByID(srcID, d0, 0, "A"); err != nil {
		t.Fatal(err)
	}
	before := g.adj.LoadEntryLabels(srcID)
	prior := slices.Clone(before)
	recs := make([]edgeSlotRelTypeRestore, 0, deg)
	for d := range deg {
		dstID, _ := g.adj.Mapper().Lookup(fmt.Sprintf("d%d", d))
		recs = append(recs, edgeSlotRelTypeRestore{Dst: dstID, Name: "B"})
	}
	if _, err := g.restoreEdgeRelTypeSlots(srcID, recs); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before, prior) {
		t.Fatalf("prior column mutated in place: %v, was %v", before, prior)
	}
	if got := g.EdgeLabels("s", "d7"); !reflect.DeepEqual(got, []string{"B"}) {
		t.Fatalf("EdgeLabels(s, d7) = %v, want [B]", got)
	}
	if got := g.EdgeLabels("s", "d0"); len(got) != 2 {
		t.Fatalf("EdgeLabels(s, d0) = %v, want A inline plus B in overflow", got)
	}
}

// TestRestoreEdgeRelTypeSlots_RefusesLongNameWholly pins that a name longer
// than MaxTokenLen refuses the whole run before any state changes.
func TestRestoreEdgeRelTypeSlots_RefusesLongNameWholly(t *testing.T) {
	g := New[string, int64](adjlist.Config{})
	if err := g.AddEdge("s", "d", 0); err != nil {
		t.Fatal(err)
	}
	srcID, _ := g.adj.Mapper().Lookup("s")
	dID, _ := g.adj.Mapper().Lookup("d")
	recs := []edgeSlotRelTypeRestore{
		{Dst: dID, Name: "OK"},
		{Dst: dID, Name: string(make([]byte, MaxTokenLen+1))},
	}
	if _, err := g.restoreEdgeRelTypeSlots(srcID, recs); !errors.Is(err, ErrTokenTooLong) {
		t.Fatalf("err = %v, want ErrTokenTooLong", err)
	}
	if got := g.EdgeLabels("s", "d"); len(got) != 0 {
		t.Fatalf("EdgeLabels = %v after a refused run, want none", got)
	}
}
