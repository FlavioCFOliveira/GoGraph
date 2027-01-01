package community

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// TestLabelPropagation_Planted runs label propagation on a planted-
// partition graph with k=5 communities of 80 nodes each (40% intra,
// 1% inter) and asserts NMI >= 0.95 against the ground-truth block
// labels.
//
// The threshold was 0.70 while LabelPropagation used a deterministic
// NodeID-order, smallest-label rule, which stabilised at 3 communities
// (NMI ≈ 0.74) on this instance. Since rmp #3269 it follows Raghavan,
// Albert and Kumara 2007 (random order and tie-break), which recovers all
// 5 blocks (NMI 1.0 for each of seeds 0..199, measured), so the test now
// asserts NMI >= 0.95 for the default seed.

func TestLabelPropagation_Planted(t *testing.T) {
	t.Parallel()
	const (
		k         = 5
		blockSize = 80
		pIn       = 40
		pOut      = 1
		seed      = 42
	)

	g, err := shapegen.PlantedPartition(k, blockSize, pIn, pOut, seed).
		Build(adjlist.Config{})
	lpgtest.Own(t, g)
	if err != nil {
		t.Fatalf("PlantedPartition Build: %v", err)
	}
	a := lpgtest.Project(t, g)
	c := a.CSR.BuildSymmetric()

	p := LabelPropagation(c, DefaultLabelPropagationOptions())

	n := int(c.MaxNodeID())
	gt := groundTruth(g, a, n)

	// Align predicted and ground-truth for live nodes only.
	pred := make([]int, 0, k*blockSize)
	gtLive := make([]int, 0, k*blockSize)
	for i := 0; i < n; i++ {
		if p.Community[i] >= 0 && gt[i] >= 0 {
			pred = append(pred, p.Community[i])
			gtLive = append(gtLive, gt[i])
		}
	}

	nmiVal := nmi(pred, gtLive, p.NumCommunities, k)
	if nmiVal < 0.95 {
		t.Errorf("LabelPropagation Planted: NMI = %.4f, want >= 0.95 (NumCommunities=%d)",
			nmiVal, p.NumCommunities)
	}
}
