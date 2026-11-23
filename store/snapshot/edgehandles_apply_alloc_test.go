package snapshot

// edgehandles_apply_alloc_test.go — allocation gate of the per-handle restore
// (rmp #3135). Layer: short.

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestApplyEdgeHandlesToGraph_NoPreImageCopy is the regression gate of rmp
// #3135 at the snapshot apply. One SetEdgePropertyByHandleID per restored
// property copied the instance's whole bag as the MVCC pre-image on every
// property after the first and rebuilt the bag one record larger each time:
// on the audited store the edge-handle restore allocated 10,551 MiB, 4,670 MiB
// of it in those copies (rmp #3132). The apply now restores each record as one
// write that builds the bag once. For records of one label and 8 properties of
// 48-byte strings, the per-call apply allocated 4,887-4,917 B per record and
// the bulk apply allocates 1,339-1,342 B (both measured); the 2,560 B budget
// separates them,
// and the restored values are checked so a cheaper but wrong apply cannot pass.
func TestApplyEdgeHandlesToGraph_NoPreImageCopy(t *testing.T) {
	const (
		nRecords = 2000
		nProps   = 8
		budget   = 2560 // bytes per record
	)
	g := lpg.New[string, int64](adjlist.Config{})
	if err := g.AddEdge("a", "b", 0); err != nil {
		t.Fatal(err)
	}
	m := g.AdjList().Mapper()
	aID, _ := m.Lookup("a")
	bID, _ := m.Lookup("b")
	props := make(map[string]lpg.PropertyValue, nProps)
	for k := range nProps {
		props[fmt.Sprintf("key%d", k)] = lpg.StringValue(strings.Repeat("v", 48))
	}
	record := func(h uint64) EdgeHandleRecord {
		return EdgeHandleRecord{Src: uint64(aID), Dst: uint64(bID), Handle: h, Labels: []string{"REL"}, Properties: props}
	}
	// Intern every token first so the measured apply counts only the restore.
	if err := ApplyEdgeHandlesToGraph(g, EdgeHandlesReadback{Records: []EdgeHandleRecord{record(1)}}); err != nil {
		t.Fatal(err)
	}
	rb := EdgeHandlesReadback{Records: make([]EdgeHandleRecord, 0, nRecords)}
	for h := uint64(2); h < nRecords+2; h++ {
		rb.Records = append(rb.Records, record(h))
	}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := ApplyEdgeHandlesToGraph(g, rb); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	perRecord := (after.TotalAlloc - before.TotalAlloc) / nRecords
	t.Logf("ApplyEdgeHandlesToGraph: %d B per record", perRecord)

	got := g.EdgePropertiesByHandleID(graph.NodeID(aID), graph.NodeID(bID), nRecords+1)
	if len(got) != nProps {
		t.Fatalf("last record restored %d properties, want %d", len(got), nProps)
	}
	if l := g.EdgeLabelsByHandleID(graph.NodeID(aID), graph.NodeID(bID), nRecords+1); len(l) != 1 || l[0] != "REL" {
		t.Fatalf("last record restored labels %v, want [REL]", l)
	}
	if perRecord > budget {
		t.Fatalf("restoring one record of %d properties allocated %d B, want <= %d B: "+
			"the MVCC pre-image copy per property is back", nProps, perRecord, budget)
	}
}
