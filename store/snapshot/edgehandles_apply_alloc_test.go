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
// of it in those copies (rmp #3132). The apply then restored each record as one
// write that built the bag once. For records of one label and 8 properties of
// 48-byte strings, the per-call apply allocated 4,887-4,917 B per record and
// the bulk apply 1,339-1,342 B (both measured). Since rmp #3137 the properties
// are the cells of the record's slot, restored per source in one block rebuild:
// 1,492 B per record (measured, 2,001 parallel slots of one source); the
// 2,560 B budget still separates it from the per-call apply,
// and the restored values are checked so a cheaper but wrong apply cannot pass.
func TestApplyEdgeHandlesToGraph_NoPreImageCopy(t *testing.T) {
	const (
		nRecords = 2000
		nProps   = 8
		budget   = 2560 // bytes per record
	)
	// Every record names a real slot: since rmp #3137 a record's properties are
	// the cells of the slot its handle names, and a record naming none is
	// dropped. The slots are parallel a -> b relationships, one per record,
	// restored in one per-source run.
	g := lpg.New[string, int64](adjlist.Config{})
	for range nRecords + 1 {
		if _, err := g.AddEdgeH("a", "b", 0); err != nil {
			t.Fatal(err)
		}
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
	hs := g.AppendEdgeHandles("a", "b", nil)
	if err := ApplyEdgeHandlesToGraph(g, EdgeHandlesReadback{Records: []EdgeHandleRecord{record(hs[0])}}); err != nil {
		t.Fatal(err)
	}
	rb := EdgeHandlesReadback{Records: make([]EdgeHandleRecord, 0, nRecords)}
	for _, h := range hs[1:] {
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

	got := g.EdgePropertiesByHandleID(graph.NodeID(aID), graph.NodeID(bID), hs[nRecords])
	if len(got) != nProps {
		t.Fatalf("last record restored %d properties, want %d", len(got), nProps)
	}
	if l := g.EdgeLabelsByHandleID(graph.NodeID(aID), graph.NodeID(bID), hs[nRecords]); len(l) != 1 || l[0] != "REL" {
		t.Fatalf("last record restored labels %v, want [REL]", l)
	}
	if perRecord > budget {
		t.Fatalf("restoring one record of %d properties allocated %d B, want <= %d B: "+
			"the MVCC pre-image copy per property is back", nProps, perRecord, budget)
	}
}
