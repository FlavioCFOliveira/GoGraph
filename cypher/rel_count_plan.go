package cypher

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// tryBuildRelCount returns an [exec.PagedRelCount] and true when p counts the
// rows of a pattern that has exactly one row per relationship of the named
// types, and false otherwise (rmp #3582): the relationship counterpart of
// [tryBuildLabelCountScan], and the case Neo4j plans as
// RelationshipCountFromCountStore. The recognised shape is:
//
//   - no grouping key and one aggregate, a non-DISTINCT count(*). A count of the
//     relationship or of an endpoint arrives in that form
//     ([rewriteCountVarToCountStar]); any other argument has its own null
//     semantics;
//   - one directed hop, with one type or more, straight over a scan of every
//     node: MATCH ()-[r:T|U]->(), or its mirror image. Every relationship has
//     one source and one target, so either direction reads it once, a
//     self-loop included.
//
// Everything that filters or multiplies the rows declines:
//
//   - an undirected hop gives two rows for a relationship and one for a
//     self-loop, and no counter tells the loops apart;
//   - a label, a property map or a WHERE is a Selection or a label scan in the
//     plan, so the child is not a bare hop or its input not a bare scan;
//   - one variable at both ends, or an end that an earlier clause bound, sets
//     IntoVar; several hops nest one hop in the other.
//
// Only a build over the whole graph is served: a morsel worker's share is not
// the count. No size gate applies, as for the node counts. A declined shape
// leaves schema untouched.
func tryBuildRelCount(p *ir.EagerAggregation, walker nodeWalkerIface, schema map[string]int, bopts *buildOpts) (exec.Operator, bool) {
	if len(p.GroupBy) != 0 || len(p.Aggregates) != 1 {
		return nil, false
	}
	agg := &p.Aggregates[0]
	if agg.Function != "count" || agg.Distinct || agg.Argument != "" {
		return nil, false
	}
	hop, ok := p.Child.(*ir.Expand)
	if !ok || len(hop.RelTypes) == 0 || hop.IntoVar != "" || hop.PathVar != "" || len(hop.SiblingRelVars) != 0 ||
		(hop.Direction != ir.DirectionOutgoing && hop.Direction != ir.DirectionIncoming) {
		return nil, false
	}
	if scan, bare := hop.Child.(*ir.AllNodesScan); !bare || scan.NodeVar != hop.FromVar {
		return nil, false
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.morsel != nil {
		return nil, false
	}
	ps := pagedOf(lw.g)
	if ps == nil {
		return nil, false
	}
	installCountAggSchema(schema, agg.OutputName, bopts)
	op := exec.NewPagedRelCount(ps, hop.RelTypes)
	claimCountStoreLeaf(bopts, op)
	return op, true
}
