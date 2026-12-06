package exec

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// refreshNodeCells rewrites every NodeValue cell of row that denotes the node
// nodeKey with that node's labels and properties as the writing statement now
// sees them (rmp #3215).
//
// A NodeValue in a row is a snapshot: an upstream projection or a write clause
// materialised it, and a later read of `n.p` reads the snapshot, not the graph.
// The write operators used to refresh only the cell of the variable they wrote
// through, so a write through an alias of the same node — `UNWIND [n] AS z SET
// z.p = 5`, `SET (CASE … END).p = 5`, `SET m.k.p = 5`, or a second MATCH
// binding the same node — left `n` stale, and `RETURN n.p` answered the
// pre-write value in the same statement. openCypher reads a variable as the
// entity it denotes, so every cell denoting the node sees the statement's own
// writes, which is also what a later MATCH in the same statement returns.
//
// A cell holding the node as an IntegerValue NodeID needs no refresh: it is
// read live. The node's id is resolved, and its labels and properties fetched,
// at most once per call, and only when some cell is a NodeValue.
func refreshNodeCells(row Row, mut GraphMutator, nodeKey string) {
	var (
		id       uint64
		resolved bool
		props    expr.MapValue
		labels   []string
		loaded   bool
	)
	for i, c := range row {
		nv, isNode := c.(expr.NodeValue)
		if !isNode {
			continue
		}
		// The node's id is resolved on the first NodeValue cell, so a row that
		// carries none — the common case — costs no mutator call.
		if !resolved {
			nid, ok := mut.ResolveNodeID(nodeKey)
			if !ok {
				return
			}
			id, resolved = uint64(nid), true
		}
		if nv.ID != id {
			continue
		}
		if !loaded {
			props = lpgPropsToMapValue(mut.NodeProperties(nodeKey))
			labels = mut.NodeLabels(nodeKey)
			loaded = true
		}
		nv.Properties = props
		nv.Labels = labels
		row[i] = nv
	}
}

// refreshRelCells is [refreshNodeCells] for a relationship: every
// RelationshipValue cell of row that denotes the instance (srcKey, dstKey,
// handle) gets that instance's own properties. A handle of 0 carries no
// identity, so nothing is refreshed then.
func refreshRelCells(row Row, mut GraphMutator, srcKey, dstKey string, handle uint64) {
	if handle == 0 {
		return
	}
	var (
		props  expr.MapValue
		loaded bool
	)
	for i, c := range row {
		rv, isRel := c.(expr.RelationshipValue)
		if !isRel || rv.ID != handle {
			continue
		}
		if !loaded {
			props = lpgPropsToMapValue(relInstanceProps(mut, srcKey, dstKey, handle))
			loaded = true
		}
		rv.Properties = props
		row[i] = rv
	}
}
