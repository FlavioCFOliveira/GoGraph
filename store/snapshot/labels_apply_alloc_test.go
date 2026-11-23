package snapshot

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestApplyLabelsToGraph_HubLoadIsLinear is the regression gate for rmp #3133.
// Replaying a source node's per-slot relationship types one
// SetEdgeRelTypeAtSlotByID per record copied the node's whole label column on
// every record, O(degree²) bytes per node: opening the gograph graph allocated
// 5,132 MiB in adjlist.setEdgeLabelSlotsAtTx. The replay now copies each
// source's column once, O(degree).
//
// The hub below has degree 2048 and one record per slot. The per-record replay
// allocated 17,171,352 B here (each record copies the 2048-entry uint32
// column); the per-source run allocates 262,176 B (both measured). The 512 B
// per record budget (1 MiB) separates the two by more than an order of
// magnitude, and the replayed types are checked so a faster but wrong replay
// cannot pass.
func TestApplyLabelsToGraph_HubLoadIsLinear(t *testing.T) {
	const (
		degree = 2048
		budget = 512 * degree // bytes
	)
	g := lpg.New[string, int64](adjlist.Config{})
	for d := range degree {
		if err := g.AddEdge("hub", fmt.Sprintf("n%04d", d), 0); err != nil {
			t.Fatal(err)
		}
	}
	m := g.AdjList().Mapper()
	hubID, _ := m.Lookup("hub")
	rb := LabelsReadback{Strings: []string{"R0", "R1"}, Version: labelsFormatVersionPerSlot}
	for d := range degree {
		dstID, _ := m.Lookup(fmt.Sprintf("n%04d", d))
		rb.EdgeLabels = append(rb.EdgeLabels, EdgeLabelEntry{
			Src: uint64(hubID), Dst: uint64(dstID), Slot: 0, StringIdx: uint32(d % 2),
		})
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := ApplyLabelsToGraph(g, rb); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	got := after.TotalAlloc - before.TotalAlloc
	t.Logf("ApplyLabelsToGraph allocated %d B for %d records (budget %d B)", got, degree, budget)
	if got > budget {
		t.Fatalf("ApplyLabelsToGraph allocated %d B for %d records, budget %d B: the label column is being copied per record",
			got, degree, budget)
	}

	for _, d := range []int{0, 1, 1023, degree - 1} {
		want := []string{fmt.Sprintf("R%d", d%2)}
		if labels := g.EdgeLabels("hub", fmt.Sprintf("n%04d", d)); len(labels) != 1 || labels[0] != want[0] {
			t.Fatalf("n%04d: EdgeLabels = %v, want %v", d, labels, want)
		}
	}
}
