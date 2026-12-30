package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// RelCursor reads relationships at a snapshot: one relationship by id
// ([RelCursor.Single]) or every relationship of an id range in ascending id
// order ([RelCursor.Scan]). Once positioned, its accessors read the
// relationship version visible at the snapshot: type, endpoints, encoded
// weight and, through a [PropertyCursor], properties.
//
// A RelCursor is owned by one goroutine and is not safe for concurrent use. It may be
// re-initialised any number of times; [RelCursor.Close] ends its use. It holds no latch or
// pin between calls; positioned data stays valid until the next Single, Scan, Next or
// Close.
//
// A closed cursor reads nothing: its positioning calls and Err fail with an error wrapping
// [ErrInvalidArgument], and a second Close does nothing. What Close gives to the next
// reader is the pooled state, never the cursor the caller holds (rmp #4079).
type RelCursor struct{ *relCursor }

// closedRelCursor is the state of every closed cursor. Nothing writes to it.
var closedRelCursor = &relCursor{err: errCursorClosed}

// relCursor is the pooled state of a [RelCursor].
type relCursor struct {
	k   *Kernel
	inv cursorInv // invariant state (gograph_invariants); empty otherwise
	//nolint:containedctx // the context of the current Single or Scan, honoured by every Next and accessor
	ctx  context.Context
	snap mvcc.Snapshot
	rb   record.RelBuffer // newest version, read through the scan's ring
	vb   record.VisBuffer // version walk and older versions
	rec  *record.RelRecord
	scan idScan
	err  error

	scanning bool
}

// reset clears the cursor for a new Single or Scan at snapshot s.
func (c *relCursor) reset(ctx context.Context, s mvcc.Snapshot) {
	if invariantsEnabled && c.rec != nil {
		poison(c.rec.Weight)
	}
	c.scan.stop()
	c.ctx, c.snap, c.err = ctx, s, nil
	c.scanning, c.rec = false, nil
}

// restart is reset for a call that reads at s ([nodeCursor.restart]).
func (c *relCursor) restart(ctx context.Context, s mvcc.Snapshot) error {
	if c.k == nil {
		return errCursorClosed
	}
	c.reset(ctx, s)
	if s.Ended() {
		c.err = graph.ErrViewClosed
	}
	return c.err
}

// Single positions the cursor on relationship id as snapshot s sees it and
// reports whether the relationship exists at s. An id outside the
// relationship id space does not exist. A later Next returns false. Single
// waits only on latches and page I/O, honouring ctx; errors are the record
// stores' (corruption, I/O, ctx).
func (c *relCursor) Single(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("RelCursor.Single")
	if err := c.restart(ctx, s); err != nil {
		return false, err
	}
	c.inv.set(stateExhausted)
	if _, _, ok := record.RelLocation(id); !ok {
		return false, nil
	}
	found, err := c.load(id)
	if err != nil {
		c.err = err
		return false, err
	}
	c.inv.set(stepState(found))
	return found, nil
}

// Scan starts an iteration over the relationships with ids in [from, to)
// that exist at snapshot s, in ascending id order; to = 0 means no upper
// bound. Ids are bounded by the relationship allocator's high-water when Scan
// is called; disjoint ranges may be scanned by distinct cursors concurrently.
// Errors surface through Next and Err.
func (c *relCursor) Scan(ctx context.Context, s mvcc.Snapshot, from, to uint64) {
	c.inv.live("RelCursor.Scan")
	if c.restart(ctx, s) != nil {
		return // reported by Err
	}
	c.inv.set(stateInitial)
	if err := c.scan.start(c.k, pagefile.FileKindRels, from, to, c.k.relIDs.HighWater()); err != nil {
		c.err = err
		c.inv.set(stateExhausted)
		return
	}
	c.scanning = true
}

// Next advances a scan to the next relationship that exists at the snapshot
// and reports whether there is one. It returns false at the end of the
// range, on an error (see Err), and after Single. It allocates nothing when
// the pages are cached.
func (c *relCursor) Next() bool {
	c.inv.live("RelCursor.Next")
	if c.inv.exhausted() || c.k == nil {
		return false
	}
	if invariantsEnabled && c.rec != nil {
		poison(c.rec.Weight)
	}
	c.rec = nil
	if !c.scanning || c.err != nil {
		c.inv.set(stateExhausted)
		return false
	}
	for {
		if c.snap.Ended() {
			return c.fail(graph.ErrViewClosed)
		}
		id, ok, err := c.scan.step(c.ctx)
		if err != nil {
			return c.fail(err)
		}
		if !ok {
			c.scanning = false
			c.inv.set(stateExhausted)
			return false
		}
		found, err := c.load(id)
		if err != nil {
			return c.fail(err)
		}
		if found {
			c.inv.set(statePositioned)
			return true
		}
	}
}

// fail ends the iteration with err.
func (c *relCursor) fail(err error) bool {
	c.inv.set(stateExhausted)
	c.err, c.scanning, c.rec = err, false, nil
	c.scan.stop()
	return false
}

// load reads the version of relationship id visible to the cursor's
// snapshot and positions the cursor on it when it exists. The newest version
// is read through the scan's ring while a scan runs (nil for Single: the
// default strategy); the version walk reads undo records and older versions
// through the default strategy.
func (c *relCursor) load(id uint64) (bool, error) {
	cur, err := c.k.rels.ReadVia(c.ctx, c.scan.ring, id, &c.rb)
	if err != nil {
		c.rec = nil
		return false, err
	}
	rec, ok, err := c.k.vis.RelVersion(c.ctx, cur, c.snap, &c.vb)
	if err != nil || !ok {
		c.rec = nil
		return false, err
	}
	c.rec = rec
	return true, nil
}

// Err returns the error that ended the last Single or iteration, or nil.
func (c *relCursor) Err() error {
	c.inv.live("RelCursor.Err")
	return c.err
}

// ID returns the id of the current relationship.
func (c *relCursor) ID() uint64 {
	c.inv.access("RelCursor.ID")
	if c.rec == nil {
		return 0
	}
	return c.rec.ID
}

// Type returns the type token id of the current relationship.
func (c *relCursor) Type() uint32 {
	c.inv.access("RelCursor.Type")
	if c.rec == nil {
		return 0
	}
	return c.rec.Slot.Type
}

// Source returns the source node id of the current relationship.
func (c *relCursor) Source() uint64 {
	c.inv.access("RelCursor.Source")
	if c.rec == nil {
		return 0
	}
	return c.rec.Slot.Src
}

// Target returns the target node id of the current relationship; equal to
// Source for a self-loop.
func (c *relCursor) Target() uint64 {
	c.inv.access("RelCursor.Target")
	if c.rec == nil {
		return 0
	}
	return c.rec.Slot.Dst
}

// Weight returns the encoded weight of the current relationship in the
// store's weight encoding (record.RelStore.Weight); empty for a weightless
// store. The bytes alias the cursor and stay valid until it moves.
func (c *relCursor) Weight() []byte {
	c.inv.access("RelCursor.Weight")
	if c.rec == nil {
		return nil
	}
	return c.rec.Weight
}

// Properties positions pc on the properties of the current relationship
// version. pc copies the property block (or reads a chained one), so it stays
// valid after this cursor moves.
func (c *relCursor) Properties(pc *PropertyCursor) error {
	c.inv.live("RelCursor.Properties")
	if c.rec == nil {
		return ErrNoPosition
	}
	return pc.fromRel(c.ctx, c.snap, c.rec, false)
}

// Close ends any iteration and returns its state to the kernel's pool. Close is idempotent
// (under the gograph_invariants tag a second Close panics instead, and the state is not
// recycled: invariants.go).
func (h *RelCursor) Close() {
	c := h.relCursor
	if c == nil || c == closedRelCursor {
		return
	}
	c.inv.close("RelCursor.Close")
	c.reset(context.Background(), mvcc.Snapshot{})
	c.ctx = nil
	if !invariantsEnabled {
		h.relCursor = closedRelCursor
		c.k.relPool.Put(c)
	}
}
