package cypher

// path_length_only.go — answering `length(p)` without building the path
// (rmp #3335).
//
// A named path is carried in the row as raw coordinates — the anchor and the
// Expand triplets of a fixed-length pattern ([pathChainInfo]), or the flat hop
// list a VarLengthExpand or ShortestPath emits ([pathVarInfo]) — and
// [populateRowCtx] used to turn it into a whole [expr.PathValue] for every row an
// expression read it on: every node with all its properties and labels, every
// relationship with its type and properties. `length(p)` reads only the number
// of relationships. On the Portal BASE catalogue Q087 (`RETURN length(p) / 2,
// count(x)` over a shortest path) spent 1.34 of its 1.61 s, and 1.5 GiB of
// allocation, building paths nothing else read.
//
// When the scalar-use analysis proves `length(p)` is the ONLY use of p
// ([nodeScalarUse.pathLengthOnly]), the row context binds p to a path that has
// the right number of relationships and nothing else. fnLength reads
// len(Relationships) and nothing more, and no other reader can see the value:
// the analysis found no other use, and the context is discarded after the
// expression is evaluated.
//
// The hop count is taken under EXACTLY the success and failure conditions of
// [buildPathValueFromChainInfo] and [buildPathValueFromVLEMeta]: where the
// builder would fail, the counter fails too, and [populateRowCtx] then runs the
// builders themselves, so every fall-through of the ladder is unchanged.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// lengthOnlyRels backs the relationship slice of a length-only path of at most
// its size. It is never written: a length-only path is read only by fnLength,
// which reads the slice's length, and the slice is handed out with its capacity
// clipped to its length, so no append can reach the array. Being immutable, it
// is safe for concurrent use by every row of every query.
var lengthOnlyRels [64]expr.RelationshipValue

// lengthOnlyPath returns a path whose only meaningful field is its number of
// relationships, hops. Its nodes are absent and its relationships are zero
// values; see the file comment for why no reader can observe either.
func lengthOnlyPath(hops int) expr.PathValue {
	if hops <= len(lengthOnlyRels) {
		return expr.PathValue{Relationships: lengthOnlyRels[:hops:hops]}
	}
	return expr.PathValue{Relationships: make([]expr.RelationshipValue, hops)}
}

// pathLengthOnlyValue is the length-only counterpart of the two path
// reconstructions of [populateRowCtx], taken in the ladder's order: the chained
// path, its null-padded OPTIONAL MATCH form, then the variable-length path. ok
// is false when every reconstruction the binding carries would fail; the caller
// then runs the ladder itself, which fails the same way.
func pathLengthOnlyValue(row exec.Row, b *boundVar) (expr.Value, bool) {
	if b.kind&bindPathChain != 0 {
		if hops, ok := chainPathHops(row, b.meta.chain); ok {
			return lengthOnlyPath(hops), true
		}
		if chainHopNullPadded(row, b.meta.chain) {
			return expr.Null, true
		}
	}
	if b.kind&bindPathVLE != 0 {
		if hops, ok := vlePathHops(row, b.meta.path); ok {
			return lengthOnlyPath(hops), true
		}
	}
	return nil, false
}

// chainPathHops returns the number of relationships [buildPathValueFromChainInfo]
// would put in the path, and false exactly when that builder would fail.
func chainPathHops(row exec.Row, cinfo pathChainInfo) (int, bool) {
	if cinfo.leadingCol >= len(row) {
		return 0, false
	}
	leadVal := row[cinfo.leadingCol]
	if leadVal == nil || expr.IsNull(leadVal) {
		return 0, false
	}
	switch leadVal.(type) {
	case expr.NodeValue, expr.IntegerValue:
	default:
		return 0, false
	}
	for _, step := range cinfo.steps {
		if step.edgeCol >= len(row) || step.dstCol >= len(row) {
			return 0, false
		}
		switch row[step.edgeCol].(type) {
		case expr.IntegerValue, expr.RelationshipValue:
		default:
			return 0, false
		}
		switch row[step.dstCol].(type) {
		case expr.IntegerValue, expr.NodeValue:
		default:
			return 0, false
		}
	}
	return len(cinfo.steps), true
}

// vlePathHops returns the number of relationships [buildPathValueFromVLEMeta]
// would put in the path, and false whenever that builder would not return a
// path. It walks the same leading steps and segments with the same checks,
// counting instead of building.
func vlePathHops(row exec.Row, pmeta pathVarInfo) (int, bool) {
	segments := pmeta.segments
	if len(segments) == 0 {
		segments = []pathVarSegment{{listCol: pmeta.listCol, edgeType: pmeta.edgeType}}
	}
	nodes, rels := 0, 0
	for i, step := range pmeta.leadingSteps {
		if step.edgeCol >= len(row) || step.dstCol >= len(row) || step.srcCol >= len(row) {
			break
		}
		_, eOK := row[step.edgeCol].(expr.IntegerValue)
		_, dOK := row[step.dstCol].(expr.IntegerValue)
		_, sOK := row[step.srcCol].(expr.IntegerValue)
		if !eOK || !dOK || !sOK {
			break
		}
		if i == 0 {
			nodes++
		}
		nodes++
		rels++
	}
	leadingNodeCount := nodes
	for segIdx, seg := range segments {
		if seg.listCol >= len(row) {
			return 0, false
		}
		lv, ok := row[seg.listCol].(expr.ListValue)
		if !ok {
			return 0, false
		}
		if len(lv) == 0 {
			continue
		}
		nHops := (len(lv) - 1) / exec.VLEHopStride
		if segIdx == 0 && leadingNodeCount == 0 {
			if _, ok2 := lv[0].(expr.IntegerValue); !ok2 {
				return 0, false
			}
			nodes++
		}
		for h := 0; h < nHops; h++ {
			_, ok1 := lv[1+exec.VLEHopStride*h].(expr.IntegerValue)
			_, ok2 := lv[2+exec.VLEHopStride*h].(expr.IntegerValue)
			_, ok3 := lv[3+exec.VLEHopStride*h].(expr.IntegerValue)
			if !ok1 || !ok2 || !ok3 {
				return 0, false
			}
			if nodes == 0 {
				if _, ok4 := lv[0].(expr.IntegerValue); ok4 {
					nodes++
				}
			}
			if nodes == 0 {
				// The builder indexes an empty node list here; let it, so the
				// outcome stays exactly its own.
				return 0, false
			}
			nodes++
			rels++
		}
	}
	if nodes == 0 {
		return 0, false
	}
	return rels, true
}
