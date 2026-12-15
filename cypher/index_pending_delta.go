package cypher

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// pendingIndexDelta is the set of (label, property) coordinates on which the
// enclosing write transaction has already mutated the graph WITHOUT the property
// indexes having been told (rmp #2814).
//
// # Why it exists
//
// The graph is mutated EAGERLY — every statement reads through
// [lpg.Graph.WriterViewOf], which sees the transaction's own writes — while the
// property indexes are written ONLY at the transaction boundary: the write
// operators enqueue an [index.Change] per mutation into an [exec.IndexBuffer],
// and the single fan-out to [index.Manager.ApplyBatch] is
// [exec.IndexBuffer.Commit]. Between the mutation and that drain, a property
// index describes the graph as it was BEFORE the transaction started.
//
// That gap is invisible to the LABEL half of the planner, because label reads go
// through the MVCC label overlay in graph/lpg/mvcc_index.go: label adds are
// applied eagerly and removals are deferred and filtered against the reader's
// snapshot. The property half has no overlay at all —
// [github.com/FlavioCFOliveira/GoGraph/graph/index/hash.Index] carries no
// snapshot parameter — so a seek reads the pre-transaction posting list. And
// because the equality rewrite SUBSUMES the Selection it replaces
// ([tryBuildIndexSeekFromSelection] returns the seek in place of the whole
// Selection, leaving only a label residual), nothing downstream re-checks the
// value. Measured at 5b7e930, hash index on (:L, s) over 512 nodes:
//
//	uncommitted SET moves s from "v7" to "zzz", query the OLD key "v7":
//	    seek = 1 (a row no node carries any more), scan = 0
//	same, query the NEW key "zzz":
//	    seek = 0 (the row is lost),               scan = 1
//
// The remedy this type implements is to DECLINE the index access path for the
// coordinates the transaction has dirtied, which turns a wrong answer into a
// slower correct one: the fallback is the scan+filter, which reads the writer
// view and is therefore right in both directions at once.
//
// # Why these two dimensions, and no more
//
// The keys are exactly what a bound index's own [index.Subscriber.Apply] uses to
// decide whether a change concerns it (see hash/index.go Apply: the property arms
// compare Change.Property against the binding's PropertyID, the label arms
// compare Change.Label against its LabelID). So "this index would have consumed
// at least one buffered change" is precisely "this index may be stale", and the
// decline is as tight as the buffer's contents allow:
//
//   - A property change carries Property (the interned key) and Label == 0, so it
//     dirties every index on that property, whatever its label.
//   - A label change carries Label and Property == 0, so it dirties every index
//     scoped to that label, whatever its property — a bound index attaches or
//     detaches the node's CURRENT property value on a label add/remove.
//   - Edge changes dirty nothing here: every access path guarded by this type
//     seeks NODES through a node-bound index, and a node binding ignores edge
//     changes outright.
//
// A delta on (:A, x) therefore leaves seeks on (:B, y) alone, which is the point:
// the common write-then-read statement writes one property and seeks on another.
//
// # Lifetime
//
// It is built once per statement, inside the visibility barrier, from the buffer
// the statement's own mutator adapter writes into, and is read only during that
// statement's plan build. A nil *pendingIndexDelta means "nothing pending" and is
// the state every read-only query is in, so the read path pays one nil check per
// guarded access path and nothing else.
type pendingIndexDelta struct {
	// props holds the property-key NAMES with a buffered node-property change.
	// Names rather than interned ids because the plan-build sites hold the
	// property key as a string and interning at plan time would MUTATE the
	// registry; resolving ids to names here is O(buf.Len()) and read-only.
	props map[string]struct{}
	// labels holds the label NAMES with a buffered node-label change, for the
	// same reason.
	labels map[string]struct{}
	// all forces every property-index access path to decline. It is the answer to
	// "I cannot tell which coordinate this write touched", and the sound answer to
	// that is "every coordinate", never "none". Two things set it:
	//
	//   - a buffered change whose interned id will not resolve back to a name,
	//     which should not happen (the id was interned by the same registry
	//     moments earlier) and is therefore treated as the failure it would be;
	//   - a write node in THIS statement's plan whose property map is an opaque
	//     printed string or a run-time-evaluated expression — CREATE, MERGE,
	//     `SET n += …`, DELETE and DETACH DELETE. See [pendingIndexDelta.addPlanWrites].
	all bool
	// buffered is the cross-statement half alone (the changes earlier statements
	// left unflushed), or nil when there are none. ownLeaf is the statement's sole
	// seek leaf, which is judged against buffered only (rmp #3056). Both are set
	// only by [mutatorIndexDelta]; see [pendingIndexDelta.forSeekFrom].
	buffered *pendingIndexDelta
	ownLeaf  *ir.Selection
}

// blocksNodeIndex reports whether an index bound to (label, property) may be
// stale for this transaction, and must therefore not be used as an access path.
//
// A nil receiver reports false, which is what makes the read path free.
//
// An empty label is the [ir.AllNodesScan] leaf: the rewrite then has no label to
// match an index binding against, and any buffered label change could have
// attached a node to whatever label the index it finds is scoped to — so ANY
// pending label change blocks it. In practice the hash-seek funnels decline an
// empty label before reaching here ([tryNamedHashSeek]) or are reached only with
// a labelled scan leaf, so this arm is a belt on top of a brace.
func (d *pendingIndexDelta) blocksNodeIndex(label, property string) bool {
	if d == nil {
		return false
	}
	if d.all {
		return true
	}
	if _, ok := d.props[property]; ok {
		return true
	}
	if label == "" {
		return len(d.labels) > 0
	}
	_, ok := d.labels[label]
	return ok
}

// forSeekFrom returns the delta an equality seek replacing sel must respect.
//
// For the statement's sole seek leaf ([soleSeekLeaf]) that is the buffered half
// alone: the statement's own writes cannot reach that seek. For every other
// Selection it is the whole delta. A nil receiver returns nil.
func (d *pendingIndexDelta) forSeekFrom(sel *ir.Selection) *pendingIndexDelta {
	if d == nil || sel == nil || sel != d.ownLeaf {
		return d
	}
	return d.buffered
}
