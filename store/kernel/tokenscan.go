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
// Once the page cache has had to evict pages, a scan of a label that is not small reads its
// nodes through a pagecache.BulkRead ring, as [NodeCursor.Scan] does, and one that finds a page
// absent reads the pages of its next candidates ahead ([readahead.Nodes]).
//
// A LabelScanCursor is owned by one goroutine and is not safe for concurrent use. It may be
// re-initialised any number of times; [LabelScanCursor.Close] ends its use.
//
// A closed cursor reads nothing: its positioning calls and Err fail with an error wrapping
// [ErrInvalidArgument], and a second Close does nothing. What Close gives to the next
// reader is the pooled state, never the cursor the caller holds (rmp #4079).
type LabelScanCursor struct{ *labelScan }

// closedLabelScanCursor is the state of every closed cursor. Nothing writes to it.
var closedLabelScanCursor = &labelScan{err: errCursorClosed}

// labelScan is the pooled state of a [LabelScanCursor].
type labelScan struct {
	k    *Kernel
	inv  cursorInv // invariant state (gograph_invariants); empty otherwise
	tc   index.TokenCursor
	open bool  // tc is set
	err  error // of a closed cursor
}

// InitLabel starts an iteration over the nodes that carry label at snapshot
// s, among the ids in [from, to); to = 0 means no upper bound, and the range
// supports morsel partitioning. Errors surface through Next and Err.
func (c *labelScan) InitLabel(ctx context.Context, s mvcc.Snapshot, label uint32, from, to uint64) {
	c.inv.live("LabelScanCursor.InitLabel")
	c.inv.set(stateInitial)
	if c.k == nil {
		return // closed: reported by Err
	}
	c.release()
	c.tc, c.open = *c.k.idx.Labels().Scan(ctx, label, from, to, s), true
	scanAhead(&c.tc, c.k.ahead)
}

// InitLabels starts an iteration over the nodes that carry EVERY label of
// labels at snapshot s, among the ids in [from, to); to = 0 means no upper
// bound. The labels' token-index bitsets are ANDed before any recheck
// ([index.TokenIndex.ScanAll]), so a node is rechecked only when its bit is
// set for every label. labels is copied. Errors surface through Next and Err.
func (c *labelScan) InitLabels(ctx context.Context, s mvcc.Snapshot, labels []uint32, from, to uint64) {
	c.inv.live("LabelScanCursor.InitLabels")
	c.inv.set(stateInitial)
	if c.k == nil {
		return // closed: reported by Err
	}
	c.release()
	c.tc, c.open = *c.k.idx.Labels().ScanAll(ctx, labels, from, to, s), true
	scanAhead(&c.tc, c.k.ahead)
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
func (c *labelScan) InitRelType(ctx context.Context, s mvcc.Snapshot, relType uint32, from, to uint64) {
	c.inv.live("LabelScanCursor.InitRelType")
	c.inv.set(stateInitial)
	if c.k == nil {
		return // closed: reported by Err
	}
	c.release()
	c.tc, c.open = *c.k.idx.RelTypes().Scan(ctx, relType, from, to, s), true
}

// Next advances to the next entity and reports whether there is one. It
// returns false at the end of the range and on an error (see Err).
func (c *labelScan) Next() bool {
	c.inv.live("LabelScanCursor.Next")
	if c.inv.exhausted() {
		return false
	}
	ok := c.open && c.tc.Next()
	c.inv.set(stepState(ok))
	return ok
}

// ID returns the current entity id: a node id after InitLabel, a
// relationship id after InitRelType.
func (c *labelScan) ID() uint64 {
	c.inv.access("LabelScanCursor.ID")
	if !c.open {
		return 0
	}
	return c.tc.ID()
}

// ReadWhole makes the scan of a label read the whole version of each node from the next one
// on, not its labels alone, so that [LabelScanCursor.PropBlock] hands on its properties without
// a second read. The nodes it returns are the same.
func (c *labelScan) ReadWhole() {
	c.inv.live("LabelScanCursor.ReadWhole")
	if c.open {
		c.tc.ReadWhole()
	}
}

// PropBlock is [NodeCursor.PropBlock] of the current node of a label scan after
// [LabelScanCursor.ReadWhole]; it returns false without it.
func (c *labelScan) PropBlock() ([]byte, bool) {
	c.inv.live("LabelScanCursor.PropBlock")
	if !c.open {
		return nil, false
	}
	return c.tc.PropBlock()
}

// Err returns the error that ended the iteration, or nil.
func (c *labelScan) Err() error {
	c.inv.live("LabelScanCursor.Err")
	if !c.open {
		return c.err
	}
	return c.tc.Err()
}

// release returns the current index cursor to its pool.
func (c *labelScan) release() {
	if c.open {
		c.tc.Close()
		c.open = false
	}
}

// Close ends the iteration and returns its state to the kernel's pool. Close is idempotent
// (under the gograph_invariants tag a second Close panics instead, and the state is not
// recycled: invariants.go).
func (h *LabelScanCursor) Close() {
	c := h.labelScan
	if c == nil || c == closedLabelScanCursor {
		return
	}
	c.inv.close("LabelScanCursor.Close")
	c.release()
	if !invariantsEnabled {
		h.labelScan = closedLabelScanCursor
		c.k.scanPool.Put(c)
	}
}
