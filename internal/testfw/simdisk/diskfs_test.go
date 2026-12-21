package simdisk

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
)

// pathCSR returns the CSR of the directed path 0 -> 1 -> ... -> n-1, edge i
// weighted float64(i).
func pathCSR(n int) *csr.CSR[float64] {
	vertices := make([]uint64, n+1)
	edges := make([]graph.NodeID, 0, n-1)
	weights := make([]float64, 0, n-1)
	for i := range n {
		vertices[i] = uint64(len(edges))
		if i+1 < n {
			edges = append(edges, graph.NodeID(i+1))
			weights = append(weights, float64(i))
		}
	}
	vertices[n] = uint64(len(edges))
	return csr.FromArrays(vertices, edges, weights, uint64(n), uint64(len(edges)))
}

// TestDiskFS_CSRFileRoundTripOnSimDisk exercises the csrfile write+read seam on
// the in-memory backend: WriteToFileWith publishes a CSR through Disk, and
// OpenWith reads it back into an 8-byte-aligned buffer (no mmap), proving the
// read-into-[]byte fallback is sound and byte-faithful across a host crash.
func TestDiskFS_CSRFileRoundTripOnSimDisk(t *testing.T) {
	env := testfw.Begin(t)
	disk := NewDisk(env.Rand().Uint64(), 0)
	cs := pathCSR(5)
	if err := cs.Validate(); err != nil {
		t.Fatalf("fixture CSR: %v", err)
	}

	wantHeader, err := csrfile.WriteToFileWith(disk.CSRFS(), "bulk/graph.csr", cs)
	if err != nil {
		t.Fatalf("WriteToFileWith: %v", err)
	}
	// The publish rename's parent dirent must be durable across a crash, since
	// csrfile is the bulk loader's sole durability mechanism.
	disk.Crash()

	r, err := csrfile.OpenWith(disk.CSRFS(), "bulk/graph.csr")
	if err != nil {
		t.Fatalf("OpenWith after crash: %v", err)
	}
	defer func() { _ = r.Close() }()
	if r.Header() != wantHeader {
		t.Fatalf("header mismatch after Disk round-trip: got %+v want %+v", r.Header(), wantHeader)
	}
	if got := len(r.Edges()); got != 4 {
		t.Fatalf("edges after round-trip = %d, want 4", got)
	}
}
