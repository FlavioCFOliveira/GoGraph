package snapshot

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestApplyPropertiesToGraph_HubLoadIsLinear is the regression gate for
// rmp #3130. Replaying a source node's per-pair edge properties one
// SetEdgeProperty per record copied the node's columnar block on every record,
// O(degree²·keys) bytes per node: opening a 2.2 GB graph allocated 218.6 GiB,
// 86% of it in edgePropCols.set. The replay now rebuilds each source's block
// once, O(degree·keys).
//
// The hub below has degree 1024 and 4 string keys, 4096 records. The per-record
// replay allocated 95,296,904 B here (each record copies a 1024-slot string
// column); the per-source rebuild allocates 1,026,752 B (both measured). The 512 B/record
// budget (2 MiB) separates the two by more than an order of magnitude, and the
// replayed values are checked so a faster but wrong replay cannot pass.
func TestApplyPropertiesToGraph_HubLoadIsLinear(t *testing.T) {
	const (
		degree = 1024
		nKeys  = 4
		budget = 512 * degree * nKeys // bytes
	)
	g := lpg.New[string, int64](adjlist.Config{})
	for d := range degree {
		if err := g.AddEdge("hub", fmt.Sprintf("n%04d", d), 0); err != nil {
			t.Fatal(err)
		}
	}
	m := g.AdjList().Mapper()
	hubID, _ := m.Lookup("hub")
	rb := PropertiesReadback{Keys: make([]string, nKeys)}
	for k := range nKeys {
		rb.Keys[k] = fmt.Sprintf("key%d", k)
	}
	for d := range degree {
		dstID, _ := m.Lookup(fmt.Sprintf("n%04d", d))
		for k := range nKeys {
			vb, err := encodePropertyValue(lpg.StringValue(fmt.Sprintf("v%d-%d", d, k)))
			if err != nil {
				t.Fatal(err)
			}
			rb.EdgeProperties = append(rb.EdgeProperties, EdgePropertyEntry{
				Src: uint64(hubID), Dst: uint64(dstID), KeyIdx: uint32(k), Kind: lpg.PropString, ValueBytes: vb,
			})
		}
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := ApplyPropertiesToGraph(g, rb); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	t.Logf("ApplyPropertiesToGraph allocated %d B for %d records (budget %d B)", after.TotalAlloc-before.TotalAlloc, degree*nKeys, budget)
	if got := after.TotalAlloc - before.TotalAlloc; got > budget {
		t.Fatalf("ApplyPropertiesToGraph allocated %d B for %d records, budget %d B: the per-source block is being copied per record",
			got, degree*nKeys, budget)
	}

	for _, d := range []int{0, 511, degree - 1} {
		props := g.EdgeProperties("hub", fmt.Sprintf("n%04d", d))
		if len(props) != nKeys {
			t.Fatalf("n%04d: %d properties, want %d", d, len(props), nKeys)
		}
		for k := range nKeys {
			if s, _ := props[rb.Keys[k]].String(); s != fmt.Sprintf("v%d-%d", d, k) {
				t.Fatalf("n%04d.%s = %q", d, rb.Keys[k], s)
			}
		}
	}
}
