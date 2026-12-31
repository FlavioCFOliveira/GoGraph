package cypher

// count_estimate.go — the relationship-degree estimate D(label, relType, dir)
// the anchor swap (anchor_swap_plan.go), the walk from a bound end (bound_end_plan.go) and
// the EXPLAIN annotation (explain_estimate.go) consume, as estimate-provenance values for the
// planner's trustworthiness veto (planStaysDefault, estimate.go).

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
)

// degreeCardinalityEstimate returns D(label, relType, dir) at the snapshot src reads
// ([pagedRelCountEstimate]): from the statistics of the engine of src, an exact 0 where there
// can be no such relationship, and estFallback when neither knows or src reads no paged store.
func degreeCardinalityEstimate(src any, label, relType string, dir count.Direction) relEstimate {
	ps := pagedSeamOf(src)
	if ps == nil {
		return relEstimate{estimate: estimate{source: estFallback}}
	}
	var st *relStatistics
	if s, ok := src.(relStatisticsSource); ok {
		st = s.relStatistics()
	}
	return pagedRelCountEstimate(resolverContext(src), ps, st, label, relType, dir)
}
