package cypher

// index_snapshot_read.go — the snapshot a MATCH access path that reads a property
// index is built for (rmp #2937).
//
// [seekSnapshot] is resolved once per plan build from the view the build reads
// through ([indexSeekSnapshotOf]). On the paged engine (sprint 382 task 3455)
// an index lookup rechecks every candidate against the reader's snapshot (D9a),
// so a build carries no proof that an index describes that snapshot: the proof
// and the snapshot residual that answered from the snapshot when the proof
// failed served the retired in-memory engine and are gone (rmp #3532, FINDING
// 5785).

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// seekSnapshot is the view a plan build hands to every index-driven access
// path. The zero value carries no view, which is the state of a build with no
// snapshot-bound view (the public [BuildPlanWithMutator] path with a
// caller-supplied resolver).
type seekSnapshot struct {
	// view is the reader's view.
	view *lpg.ReadView[string, float64]
	// paged is the paged-engine seam of view (sprint 382 task 3455): its index
	// lookups recheck every candidate against the reader's snapshot (D9a).
	paged exec.PagedSource
}

// indexSeekSnapshotOf resolves the seek snapshot of a build that reads through
// g.
func indexSeekSnapshotOf(g *lpg.ReadView[string, float64]) seekSnapshot {
	if g == nil {
		return seekSnapshot{}
	}
	return seekSnapshot{view: g, paged: pagedOf(g)}
}
