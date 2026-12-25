package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// CountCursor reads the durable counters (§12.7, §15.9) at one snapshot,
// plus the reader transaction's own uncommitted deltas. Counts are exact or
// declined (D24): a false result means the counter's RAM log was trimmed
// above the snapshot, and the caller must take the exact path (a scan with
// visibility), never an approximation. The own deltas are the whole
// transaction's: count.TxDeltas carries no statement cid.
//
// A CountCursor is a small plain value; it holds no resource and needs no
// Close. It is safe for concurrent use when own is nil; otherwise it shares
// own, which belongs to its transaction's goroutine.
type CountCursor struct {
	k   *Kernel
	own *count.TxDeltas
	s   mvcc.Snapshot
}

// Counts returns the count cursor of snapshot s; own is the reader
// transaction's uncommitted count deltas, nil for none.
func (k *Kernel) Counts(s mvcc.Snapshot, own *count.TxDeltas) CountCursor {
	return CountCursor{k: k, own: own, s: s}
}

// Count returns counter key at the cursor's snapshot and true, or false when
// it must be computed by the exact path. Errors are those of the COUNTS tree
// and ctx's, and graph.ErrViewClosed once the reader of the snapshot has ended.
func (c CountCursor) Count(ctx context.Context, key count.Key) (int64, bool, error) {
	if c.s.Ended() {
		return 0, false, graph.ErrViewClosed
	}
	return c.k.counts.Count(ctx, key, c.s.StartTS, c.own)
}

// Nodes returns the number of nodes carrying label, or of all nodes for
// count.AnyLabel.
func (c CountCursor) Nodes(ctx context.Context, label uint32) (int64, bool, error) {
	if label == count.AnyLabel {
		return c.Count(ctx, count.NodesKey())
	}
	return c.Count(ctx, count.NodesByLabelKey(label))
}

// Relationships returns the number of relationships (:start)-[:relType]->(:end),
// where start and end may be count.AnyLabel and relType count.AnyType. With
// both labels any it reads E(relType); with one label, D(label, relType, dir)
// of that endpoint; with both, T(start, relType, end).
func (c CountCursor) Relationships(ctx context.Context, start, relType, end uint32) (int64, bool, error) {
	switch {
	case start == count.AnyLabel && end == count.AnyLabel:
		return c.Count(ctx, count.EdgesKey(relType))
	case end == count.AnyLabel:
		return c.Count(ctx, count.DegreeSumKey(start, relType, count.DirOut))
	case start == count.AnyLabel:
		return c.Count(ctx, count.DegreeSumKey(end, relType, count.DirIn))
	default:
		return c.Count(ctx, count.TripleKey(start, relType, end))
	}
}
