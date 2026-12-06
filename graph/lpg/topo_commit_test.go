package lpg

// topo_commit_test.go — the publish-ordered topology version (rmp #3167).
//
// [Graph.TopoCommitTS] must (1) stay put on a commit that changed no topology,
// (2) reach a topology commit's timestamp on every commit path, and (3) do so
// BEFORE the commit is visible, so no reader can start at an instant that
// includes the commit and still read the old version.
//
// Layer: short.

import (
	"fmt"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

func topoCommitGraph(t *testing.T) *Graph[string, float64] {
	t.Helper()
	g := New[string, float64](adjlist.Config{})
	if err := g.AddEdge("a", "b", 0); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	return g
}

// TestTopoCommitTS_NeutralCommitsLeaveIt covers the direct and the bracketed
// write paths with commits that change only labels and properties.
func TestTopoCommitTS_NeutralCommitsLeaveIt(t *testing.T) {
	t.Parallel()
	g := topoCommitGraph(t)
	before, visible := g.TopoCommitTS(), g.mvccClock.ReadTS()
	if before == 0 {
		t.Fatal("the fixture's edge commit was not recorded")
	}
	if err := g.SetNodeProperty("a", "k", Int64Value(1)); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}
	if err := g.SetNodeLabel("a", "L"); err != nil {
		t.Fatalf("SetNodeLabel: %v", err)
	}
	if err := g.ApplyVersioned(func(tx WriteTx) error {
		return g.Writer(tx).SetNodeProperty("b", "k", StringValue("v"))
	}); err != nil {
		t.Fatalf("ApplyVersioned: %v", err)
	}
	if g.mvccClock.ReadTS() <= visible {
		t.Fatal("the neutral writes published nothing, so this test proves nothing")
	}
	if got := g.TopoCommitTS(); got != before {
		t.Errorf("TopoCommitTS moved from %d to %d on label/property-only commits", before, got)
	}
}

// TestTopoCommitTS_EveryCommitPathRecords drives each way a topology change
// reaches publication and requires the version to equal the instant it
// published at.
func TestTopoCommitTS_EveryCommitPathRecords(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		write func(g *Graph[string, float64]) error
	}{
		{"direct edge", func(g *Graph[string, float64]) error { return g.AddEdge("a", "c", 0) }},
		{"direct node removal", func(g *Graph[string, float64]) error { return g.RemoveNode("b") }},
		{"bracket edge", func(g *Graph[string, float64]) error {
			return g.ApplyVersioned(func(tx WriteTx) error { return g.Writer(tx).AddEdge("a", "c", 0) })
		}},
		{"bracket edge removal", func(g *Graph[string, float64]) error {
			return g.ApplyVersioned(func(tx WriteTx) error {
				if !g.Writer(tx).RemoveEdge("a", "b") {
					return fmt.Errorf("RemoveEdge reported no removal")
				}
				return nil
			})
		}},
		{"bracket edge label", func(g *Graph[string, float64]) error {
			return g.ApplyVersioned(func(tx WriteTx) error { return g.Writer(tx).SetEdgeLabel("a", "b", "R") })
		}},
		{"early-allocated instant", func(g *Graph[string, float64]) error {
			return g.ApplyVersioned(func(tx WriteTx) error {
				if err := g.Writer(tx).AddEdge("a", "c", 0); err != nil {
					return err
				}
				// The durable path allocates before its WAL fsync and marks the
				// record ready only in the bracket's end.
				g.AllocateCommitTS(tx)
				return nil
			})
		}},
		{"untransacted adjacency", func(g *Graph[string, float64]) error { return g.AdjList().AddEdge("a", "c", 0) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := topoCommitGraph(t)
			before := g.TopoCommitTS()
			if err := tc.write(g); err != nil {
				t.Fatalf("write: %v", err)
			}
			published := g.mvccClock.ReadTS()
			if got := g.TopoCommitTS(); got <= before || got != published {
				t.Errorf("TopoCommitTS = %d (was %d), want the published instant %d", got, before, published)
			}
		})
	}
}

// TestTopoCommitTS_RecordedBeforeVisible samples, under concurrent topology
// commits, the visible instant, then the version, then whether each commit's
// arc is visible at that instant. An arc visible at S whose commit timestamp is
// above the version read after S would be a commit that became visible before
// it was recorded.
func TestTopoCommitTS_RecordedBeforeVisible(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	const commits = 200
	type sample struct {
		visible  [commits]bool
		topoRead uint64
	}
	var (
		commitTS [commits]uint64
		samples  []sample
		mu       sync.Mutex
		done     = make(chan struct{})
		sampled  = make(chan struct{})
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for first := true; ; first = false {
			select {
			case <-done:
				return
			default:
			}
			snap := g.BeginRead()
			var s sample
			s.topoRead = g.TopoCommitTS()
			for i := range commits {
				s.visible[i] = g.HasEdgeAsOf("hub", fmt.Sprintf("n%d", i), snap)
			}
			g.EndRead(snap)
			mu.Lock()
			samples = append(samples, s)
			mu.Unlock()
			if first {
				close(sampled)
			}
		}
	}()
	// The commits start once the reader is sampling, so the two overlap even on a
	// loaded host.
	<-sampled
	for i := range commits {
		if err := g.AddEdge("hub", fmt.Sprintf("n%d", i), 0); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
		commitTS[i] = g.TopoCommitTS()
	}
	close(done)
	wg.Wait()
	if len(samples) == 0 {
		t.Fatal("the reader took no sample, so this test proves nothing")
	}
	for _, s := range samples {
		for i := range commits {
			if s.visible[i] && commitTS[i] > s.topoRead {
				t.Fatalf("arc %d (commit %d) visible to a reader that read TopoCommitTS %d after its instant",
					i, commitTS[i], s.topoRead)
			}
		}
	}
}

// TestTopoCommitTS_UnversionedStampRecords: on a graph whose versioning
// substrate is off, [Graph.deltaStamp] still takes and publishes a fresh
// instant for a write it stamps. It must record that instant as a topology
// commit like every other path, so the two counters cannot disagree if the
// substrate is armed later.
func TestTopoCommitTS_UnversionedStampRecords(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	g.disarmMVCCForTest()
	if _, ts := g.deltaStamp(nil); ts == 0 {
		t.Fatal("the unversioned stamp took no instant, so this test proves nothing")
	}
	published := g.mvccClock.ReadTS()
	if got := g.TopoCommitTS(); got != published {
		t.Errorf("TopoCommitTS = %d after an unversioned stamp published %d", got, published)
	}
}
