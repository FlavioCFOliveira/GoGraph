package exec

import (
	"testing"
	"unsafe"
)

// TestExpandLayoutUnchangedByStoredDir guards the placement rule the Expand
// struct documents (rmp #2629): adding a field EARLIER in it shifts every field
// after it, and the reverse-cursor state is cache-line sensitive — placing
// dstAdmit beside multiplicity measured +6.74% median on a benchmark carrying no
// gate at all.
//
// rmp #2864 added two bools, emitStoredDir and cPendInv. Both are appended at
// the END, where they share the word dstGated already occupies, so the struct
// neither grows nor moves anything. These are the numbers measured on HEAD
// (a2c04c10) before the change, and cPendInv was moved here from beside the
// other cPend* fields precisely because sitting there pushed the four bools
// after cPendRemaining one byte along.
//
// rmp #2883 appended ONE pointer, live, after every existing field: the size
// grows from 576 to 584 and no existing offset moves. The two-binary interleaved
// A/B on BenchmarkExpandDir_InVsOut_Baseline was run for it (4f733f9e against the
// change); its result is recorded in the task.
//
// rmp #2926 appended ONE Row, pull, after live: the receiver of the per-row input
// pull, which had escaped to the heap on every row. The size grows from 584 to
// 608 and, again, no existing offset moves. The two-binary interleaved A/B on
// BenchmarkExpandDir_InVsOut_Baseline was run for it (fd696e6b against the
// change); its result is recorded in the task.
//
// rmp #3332/#3334 appended the typed-walk selections (fwdSel, revSel and their
// bases), the per-input-row source box srcVal and the type-index state pointer
// typed, after pull, and placed the edgeUnread bool in the free byte after
// cPendInv: the size grows from 608 to 696 and no existing offset moves. The
// two-binary interleaved A/B on BenchmarkExpandDir_InVsOut_Baseline was run for
// it (5f916f58 against the change); its result is recorded in the task.
//
// rmp #3347 appended the row path's id boxer (box), and the decoded
// cyphermorphism cells (relIDs, relIDsState), after typed: the size grows from
// 696 to 760 and no existing offset moves. The two-binary interleaved A/B on
// BenchmarkExpandDir_InVsOut_Baseline was run for it (443fe0cc against the
// change); its result is recorded in the task.
//
// rmp #3345 moved the expand-into seek counters into the operator (intoSeeks,
// intoSeeksRev, two uint16) and placed them in the padding after relIDsState:
// the size stays 760, so with the 8-byte malloc header of an object over 512
// bytes an Expand still fits the 768-byte size class, and no offset moves. Two
// padding bytes remain; a field past them takes it to the 896-byte class, 128 B
// more per hop.
//
// A failure is not necessarily a defect — a Go release may repack the struct —
// but it does mean the layout moved, and the rule is that a layout move is
// measured with the two-binary interleaved A/B on
// BenchmarkExpandDir_InVsOut_Baseline before it is accepted.
func TestExpandLayoutUnchangedByStoredDir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"Sizeof(Expand)", unsafe.Sizeof(Expand{}), 760},
		{"Offsetof(intoSeeksRev)", unsafe.Offsetof(Expand{}.intoSeeksRev), 756},
		{"Offsetof(intoSeeks)", unsafe.Offsetof(Expand{}.intoSeeks), 754},
		{"Offsetof(relIDsState)", unsafe.Offsetof(Expand{}.relIDsState), 752},
		{"Offsetof(relIDs)", unsafe.Offsetof(Expand{}.relIDs), 728},
		{"Offsetof(box)", unsafe.Offsetof(Expand{}.box), 696},
		{"Offsetof(typed)", unsafe.Offsetof(Expand{}.typed), 688},
		{"Offsetof(fwdSel)", unsafe.Offsetof(Expand{}.fwdSel), 608},
		{"Offsetof(edgeUnread)", unsafe.Offsetof(Expand{}.edgeUnread), 571},
		{"Offsetof(pull)", unsafe.Offsetof(Expand{}.pull), 584},
		{"Offsetof(live)", unsafe.Offsetof(Expand{}.live), 576},
		{"Offsetof(dstAdmit)", unsafe.Offsetof(Expand{}.dstAdmit), 560},
		{"Offsetof(dir)", unsafe.Offsetof(Expand{}.dir), 552},
		{"Offsetof(slotsRejected)", unsafe.Offsetof(Expand{}.slotsRejected), 496},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d (the layout moved: re-run the two-binary "+
				"A/B on BenchmarkExpandDir_InVsOut_Baseline before accepting it)",
				tc.name, tc.got, tc.want)
		}
	}
}
