package btree

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// splitFillCase is one tree shape of the split-fill tests.
type splitFillCase struct {
	name    string
	tree    func(ctx context.Context, h *harness) *Tree
	key     func(tr *Tree, k uint64) []byte
	value   []byte
	entrySz int // bytes one entry takes in a page, slot included
}

// splitFillCases are a FIXED tree (TreeFreeNodeIDs, 16-byte entries) and a
// SLOTTED tree (8-byte keys, 64-byte values).
func splitFillCases() []splitFillCase {
	return []splitFillCase{
		{
			name:  "fixed",
			tree:  func(ctx context.Context, h *harness) *Tree { return h.sysTree(ctx, TreeFreeNodeIDs) },
			key:   func(tr *Tree, k uint64) []byte { return fixedKey(tr.desc, k) },
			value: make([]byte, 8), entrySz: 16,
		},
		{
			name:  "slotted",
			tree:  func(ctx context.Context, h *harness) *Tree { return h.userTree(ctx, FirstUserTree) },
			key:   func(_ *Tree, k uint64) []byte { return binary.BigEndian.AppendUint64(nil, k) },
			value: make([]byte, 64), entrySz: slottedEntrySize(8, 64) + 2,
		},
	}
}

// leafFills returns the used body bytes of every leaf of directory tree tr,
// in key order, after verifying the tree.
func leafFills(ctx context.Context, t testing.TB, h *harness, tr *Tree) []int {
	t.Helper()
	src := h.liveSource(ctx)
	_, pages, err := checkDirTree(src, tr, h.allocs[pagefile.FileKindIndex].Extent())
	if err != nil {
		t.Fatalf("tree check: %v", err)
	}
	var fills []int
	for _, p := range pages { // level 0 first, in chain order
		img, err := src(pagefile.FileKindIndex, p)
		if err != nil {
			t.Fatal(err)
		}
		n := imgNode(img)
		if !n.isLeaf() {
			break
		}
		u := int(n.count) * int(n.entryWidth)
		if n.layout == LayoutSlotted {
			live, err := slottedLive(img, int(n.count), int(n.upper))
			if err != nil {
				t.Fatal(err)
			}
			u = live + 2*int(n.count)
		}
		fills = append(fills, u)
	}
	return fills
}

// TestAppendSplitFillsLeftLeaf is the regression of task 3518: ascending
// inserts must leave every leaf but the rightmost filled to the bulk-load
// leaf fill (no room for one more entry under bulkLeafFill), not half full
// as a 50/50 split leaves them.
func TestAppendSplitFillsLeftLeaf(t *testing.T) {
	for _, tc := range splitFillCases() {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t, 30*time.Second)
			h := newHarness(t, harnessOpts{})
			tr := tc.tree(ctx, h)
			lg := h.leafLogger()
			// Enough entries for four leaves at 90 %.
			n := 4 * bulkLeafFill / tc.entrySz
			for i := range n {
				if err := tr.Insert(ctx, Entry{Key: tc.key(tr, uint64(i)), Value: tc.value}, lg); err != nil {
					t.Fatalf("insert %d: %v", i, err)
				}
			}
			fills := leafFills(ctx, t, h, tr)
			if len(fills) < 4 {
				t.Fatalf("%d leaves, want at least 4", len(fills))
			}
			for i, u := range fills[:len(fills)-1] {
				if u+tc.entrySz <= bulkLeafFill || u > bulkLeafFill {
					t.Errorf("leaf %d of %d uses %d of %d body bytes (%.1f %%), want (%d, %d]",
						i, len(fills), u, bodyBytes, 100*float64(u)/bodyBytes, bulkLeafFill-tc.entrySz, bulkLeafFill)
				}
			}
		})
	}
}

// TestNonAppendSplitStaysHalf checks that a split of the rightmost leaf for
// a key that does not sort after all its keys keeps the 50/50 split, and
// that the next append split then fills its left leaf.
func TestNonAppendSplitStaysHalf(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	tr := h.sysTree(ctx, TreeFreeNodeIDs)
	lg := h.leafLogger()
	capacity := bodyBytes / int(tr.desc.EntryWidth)
	v := make([]byte, 8)
	for i := range capacity { // even keys: one full root leaf
		if err := tr.Insert(ctx, Entry{Key: fixedKey(tr.desc, uint64(2*i)), Value: v}, lg); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := tr.Insert(ctx, Entry{Key: fixedKey(tr.desc, 1), Value: v}, lg); err != nil {
		t.Fatal(err)
	}
	fills := leafFills(ctx, t, h, tr)
	w := int(tr.desc.EntryWidth)
	if len(fills) != 2 || fills[0] != (capacity/2+1)*w || fills[1] != (capacity-capacity/2)*w {
		t.Fatalf("leaf fills %v after a middle insert, want the 50/50 split [%d %d]", fills, (capacity/2+1)*w, (capacity-capacity/2)*w)
	}
}

// BenchmarkInsertOrder inserts b.N keys in ascending or scrambled order into
// a FIXED and a SLOTTED tree and reports the tree's leaf pages per thousand
// keys and the mean leaf fill (task 3518).
func BenchmarkInsertOrder(b *testing.B) {
	for _, tc := range splitFillCases() {
		for _, order := range []string{"ascending", "random"} {
			b.Run(tc.name+"/"+order, func(b *testing.B) {
				ctx := testCtx(b, 10*time.Minute)
				h := newHarness(b, harnessOpts{frames: 4096})
				tr := tc.tree(ctx, h)
				lg := h.leafLogger()
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					k := uint64(i)
					if order == "random" {
						k *= 0x9E3779B97F4A7C15 // a bijection of uint64: distinct, scrambled keys
					}
					if err := tr.Insert(ctx, Entry{Key: tc.key(tr, k), Value: tc.value}, lg); err != nil {
						b.Fatalf("insert %d: %v", i, err)
					}
				}
				b.StopTimer()
				fills := leafFills(ctx, b, h, tr)
				total := 0
				for _, u := range fills {
					total += u
				}
				b.ReportMetric(1000*float64(len(fills))/float64(b.N), "leaves/kkey")
				b.ReportMetric(100*float64(total)/float64(len(fills)*bodyBytes), "leaf-fill-%")
			})
		}
	}
}
