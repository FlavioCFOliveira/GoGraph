package snapshot

// edgehandles_apply_order_test.go — the materialised edge-handle restore applies
// a record's properties in a deterministic order (rmp #3137). Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestApplyEdgeHandlesToGraph_KeyInternOrderIsDeterministic is the regression
// gate of the v6 restore nondeterminism. Since manifest version 6 a handled
// relationship's properties live only in edgehandles.bin, so the edge-handle
// restore is the first to meet their keys and interns them. ApplyEdgeHandlesToGraph
// built each record's property row by ranging over EdgeHandleRecord.Properties,
// a Go map, so the restored key registry, and the key table of every later
// properties.bin, followed map iteration order: the streamed and materialised
// restores of one snapshot re-serialised differently in 2 of 10 runs of
// TestRestoreStreamed_EquivalentToMaterialised.
//
// The restore must intern a record's keys in the order the streamed restore
// reads them, the writer's ascending key-name order. Sixteen keys make a random
// order sorted by chance with negligible probability, and the check is repeated
// so that a regression fails on every run.
func TestApplyEdgeHandlesToGraph_KeyInternOrderIsDeterministic(t *testing.T) {
	t.Parallel()
	const (
		nProps  = 16
		nTrials = 8
	)
	want := make([]string, nProps)
	props := make(map[string]lpg.PropertyValue, nProps)
	for k := range nProps {
		want[k] = fmt.Sprintf("p%02d", k)
		props[want[k]] = lpg.Int64Value(int64(k))
	}
	for trial := range nTrials {
		g := lpg.New[string, int64](adjlist.Config{})
		h, err := g.AddEdgeH("a", "b", 0)
		if err != nil {
			t.Fatal(err)
		}
		m := g.AdjList().Mapper()
		aID, _ := m.Lookup("a")
		bID, _ := m.Lookup("b")
		rb := EdgeHandlesReadback{Records: []EdgeHandleRecord{{
			Src: uint64(aID), Dst: uint64(bID), Handle: h, Properties: props,
		}}}
		if err := ApplyEdgeHandlesToGraph(g, rb); err != nil {
			t.Fatal(err)
		}
		if got := snapshotPropertyKeys(g.PropertyKeys()); !slices.Equal(got, want) {
			t.Fatalf("trial %d: restored key registry %v, want %v", trial, got, want)
		}
		if got := g.EdgePropertiesByHandle("a", "b", h); len(got) != nProps {
			t.Fatalf("trial %d: restored %d properties, want %d", trial, len(got), nProps)
		}
	}
}
