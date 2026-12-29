package cypher

// count_estimate.go — the relationship-degree estimate D(label, relType, dir)
// the anchor swap (anchor_swap_plan.go) and the EXPLAIN annotation
// (explain_estimate.go) consume, as estimate-provenance values for the
// planner's trustworthiness veto (planStaysDefault, estimate.go).
//
// It reads the paged store's durable relationship counters at the snapshot the
// resolver reads ([pagedRelCountEstimate], D24): an exact counter yields
// estExact, a declining one estFallback, which keeps the written plan. The
// engine maintains no in-memory count store (rmp #3532, FINDING 5785).

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
)

// degreeCardinalityEstimate returns D(label, relType, dir) from the paged
// store's durable relationship counters at the snapshot src reads
// ([pagedRelCountEstimate]): exact when the counter is exact for that snapshot,
// estFallback when it declines or src reads no paged store. An unknown label or
// relationship type resolves to an exact 0 (no such degree can exist).
func degreeCardinalityEstimate(src any, label, relType string, dir count.Direction) estimate {
	ps := pagedSeamOf(src)
	if ps == nil {
		return estimate{rows: 0, source: estFallback}
	}
	if dir == count.In {
		return pagedRelCountEstimate(resolverContext(src), ps, "", relType, label)
	}
	return pagedRelCountEstimate(resolverContext(src), ps, label, relType, "")
}
