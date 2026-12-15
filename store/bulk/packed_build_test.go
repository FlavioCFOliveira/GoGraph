package bulk_test

// packed_build_test.go — helpers of the packed-chain checks of the bulk
// builder (storage format 1.1 §10.5, task 3524).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// headRuns returns the number of packed chains' head runs (runs of owner
// kind CHAIN) in props.bin of c, and the largest number one owner holds.
func headRuns(t *testing.T, c *paged.Components) (total, maxPerOwner int) {
	t.Helper()
	if !c.Files.PacksChains() {
		t.Fatalf("store of format minor %d does not pack chains", c.Files.FormatMinor())
	}
	ext := c.Allocs[pagefile.FileKindProps].Extent()
	byOwner := map[uint64]int{}
	var pg [pagefile.PageSize / 8]uint64
	for page := uint64(1); page < ext; page++ {
		if pagefile.IsReservedPage(pagefile.FileKindProps, page) {
			continue
		}
		if err := c.Pager.ReadPage(t.Context(), pagefile.FileKindProps, page, &pg); err != nil {
			t.Fatalf("read props page %d: %v", page, err)
		}
		if pagefile.HeaderFromWords([4]uint64(pg[:4])).Type != pagefile.PageTypeDynamic {
			continue
		}
		for u := 0; u < 255; {
			if pg[4+u/64]>>(u%64)&1 == 0 {
				u++
				continue
			}
			w1 := pg[8+u*8+1]
			if w1>>32&0xFF == uint64(record.OwnerChain) {
				total++
				byOwner[pg[8+u*8]]++
			}
			u += max(1, int(w1&0xFFFF))
		}
	}
	for _, n := range byOwner {
		maxPerOwner = max(maxPerOwner, n)
	}
	return total, maxPerOwner
}
