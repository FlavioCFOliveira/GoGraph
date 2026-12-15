package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// LabelScanCursor iterates the ids of the entities that carry one token at a
// snapshot, in ascending id order, from the token indexes (§12.5): the nodes
// of a label ([LabelScanCursor.InitLabel]) or the relationships of a type
// ([LabelScanCursor.InitRelType]). Every candidate is rechecked against the
// version the snapshot sees (D9a), so each id it returns names an entity that
// exists at the snapshot and carries the token; the caller reads the entity
// with a [NodeCursor] or [RelCursor].
//
// A LabelScanCursor is owned by one goroutine and is not safe for concurrent
// use. It may be re-initialised any number of times; [LabelScanCursor.Close]
// returns it to its kernel's pool.
type LabelScanCursor struct {
	k    *Kernel
	tc   *index.TokenCursor
	live bool
}

// InitLabel starts an iteration over the nodes that carry label at snapshot
// s, among the ids in [from, to); to = 0 means no upper bound, and the range
// supports morsel partitioning. Errors surface through Next and Err.
func (c *LabelScanCursor) InitLabel(ctx context.Context, s mvcc.Snapshot, label uint32, from, to uint64) {
	c.release()
	c.tc = c.k.idx.Labels().Scan(ctx, label, from, to, s)
}

// InitLabels starts an iteration over the nodes that carry EVERY label of
// labels at snapshot s, among the ids in [from, to); to = 0 means no upper
// bound. The labels' token-index bitsets are ANDed before any recheck
// ([index.TokenIndex.ScanAll]), so a node is rechecked only when its bit is
// set for every label. labels is copied. Errors surface through Next and Err.
func (c *LabelScanCursor) InitLabels(ctx context.Context, s mvcc.Snapshot, labels []uint32, from, to uint64) {
	c.release()
	c.tc = c.k.idx.Labels().ScanAll(ctx, labels, from, to, s)
}

// LabelsCountBound returns an upper bound of the number of nodes that carry
// every label of labels at any live snapshot, from the token index alone: the
// population of the AND of the labels' bitsets, no record read
// ([index.TokenIndex.CountAllBound]). It never under-counts.
func (k *Kernel) LabelsCountBound(ctx context.Context, labels []uint32) (uint64, error) {
	return k.idx.Labels().CountAllBound(ctx, labels)
}

// InitRelType starts an iteration over the relationships of type relType at
// snapshot s, among the ids in [from, to); to = 0 means no upper bound.
// Errors surface through Next and Err.
func (c *LabelScanCursor) InitRelType(ctx context.Context, s mvcc.Snapshot, relType uint32, from, to uint64) {
	c.release()
	c.tc = c.k.idx.RelTypes().Scan(ctx, relType, from, to, s)
}

// Next advances to the next entity and reports whether there is one. It
// returns false at the end of the range and on an error (see Err).
func (c *LabelScanCursor) Next() bool { return c.tc != nil && c.tc.Next() }

// ID returns the current entity id: a node id after InitLabel, a
// relationship id after InitRelType.
func (c *LabelScanCursor) ID() uint64 {
	if c.tc == nil {
		return 0
	}
	return c.tc.ID()
}

// Err returns the error that ended the iteration, or nil.
func (c *LabelScanCursor) Err() error {
	if c.tc == nil {
		return nil
	}
	return c.tc.Err()
}

// release returns the current index cursor to its pool.
func (c *LabelScanCursor) release() {
	if c.tc != nil {
		c.tc.Close()
		c.tc = nil
	}
}

// Close ends the iteration and returns the cursor to its kernel's pool. The
// cursor must not be used afterwards; Close is idempotent.
func (c *LabelScanCursor) Close() {
	if !c.live {
		return
	}
	c.release()
	c.live = false
	c.k.scanPool.Put(c)
}
