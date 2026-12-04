package exec

// node_hash_join.go — NodeHashJoin (rmp #2165, design §4.3).

// NodeHashJoin joins the two arms of one MATCH path on the identity of a node
// they share: the operator a USING JOIN ON v hint plans. One arm binds the path
// up to v, the other scans the far end of the path and walks back to v; the
// join keeps the pairs whose v is the same node. It is a [HashJoin] whose key
// is that node's id, and inherits HashJoin's semantics, memory budget and
// output layout (buildOnLeft selects the column order).
//
// NodeHashJoin is NOT safe for concurrent use.
type NodeHashJoin struct {
	*HashJoin
}

// NewNodeHashJoin creates a NodeHashJoin; the arguments are those of
// [NewHashJoin], with buildFn and probeFn returning the join node's id.
func NewNodeHashJoin(build, probe Operator, buildFn, probeFn KeyFn, buildOnLeft bool) *NodeHashJoin {
	return &NodeHashJoin{HashJoin: NewHashJoin(build, probe, buildFn, probeFn, buildOnLeft)}
}

// WithByteBudget sets the build table's byte budget; see
// [HashJoin.WithByteBudget].
func (op *NodeHashJoin) WithByteBudget(maxBytes int64, estimateRow func(Row) int64) *NodeHashJoin {
	op.HashJoin.WithByteBudget(maxBytes, estimateRow)
	return op
}
