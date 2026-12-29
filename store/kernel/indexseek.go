package kernel

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// IndexSeekCursor iterates the ids of the entities a property index admits
// at a snapshot (§12.6; D9a, D10a): an equality seek
// ([IndexSeekCursor.SeekEqual]) or a range seek ([IndexSeekCursor.SeekRange])
// under openCypher equality and ordering, in key order (value, then id)
// within each key range. Every candidate is rechecked against the version the
// snapshot sees, so each id names an entity that exists at the snapshot,
// carries the index's label or type and holds a matching value. Ids are node
// ids for a node index and relationship ids for a relationship index
// (index.PropDef.Entity); [Kernel.FindIndex] locates an index.
//
// An IndexSeekCursor is owned by one goroutine and is not safe for concurrent use. It may
// be re-initialised any number of times; [IndexSeekCursor.Close] ends its use.
//
// A closed cursor reads nothing: its positioning calls and Err fail with an error wrapping
// [ErrInvalidArgument], and a second Close does nothing. What Close gives to the next
// reader is the pooled state, never the cursor the caller holds (rmp #4079).
type IndexSeekCursor struct{ *indexSeek }

// closedIndexSeekCursor is the state of every closed cursor. Nothing writes to it.
var closedIndexSeekCursor = &indexSeek{err: errCursorClosed}

// indexSeek is the pooled state of a [IndexSeekCursor].
type indexSeek struct {
	k    *Kernel
	inv  cursorInv // invariant state (gograph_invariants); empty otherwise
	pc   index.PropCursor
	open bool // pc is set
	err  error
}

// SeekEqual starts an iteration over the entities whose value of idx's
// property equals v at snapshot s. Errors — a nil idx (ErrInvalidArgument),
// index.ErrUnsupportedSeek, a value the property store refuses — surface
// through Next and Err.
func (c *indexSeek) SeekEqual(ctx context.Context, s mvcc.Snapshot, idx *index.PropIndex, v value.PropertyValue) {
	c.inv.live("IndexSeekCursor.SeekEqual")
	c.inv.set(stateInitial)
	if c.k == nil {
		return // closed: reported by Err
	}
	c.release()
	if idx == nil {
		c.err = fmt.Errorf("%w: nil property index", ErrInvalidArgument)
		return
	}
	c.set(idx.SeekEqual(ctx, v, s))
}

// SeekRange starts an iteration over the entities whose value of idx's
// property lies between lo and hi at snapshot s; a nil bound is unbounded.
// Errors — a nil idx (ErrInvalidArgument), index.ErrUnsupportedSeek —
// surface through Next and Err.
func (c *indexSeek) SeekRange(ctx context.Context, s mvcc.Snapshot, idx *index.PropIndex, lo, hi *index.Bound) {
	c.inv.live("IndexSeekCursor.SeekRange")
	c.inv.set(stateInitial)
	if c.k == nil {
		return // closed: reported by Err
	}
	c.release()
	if idx == nil {
		c.err = fmt.Errorf("%w: nil property index", ErrInvalidArgument)
		return
	}
	c.set(idx.SeekRange(ctx, lo, hi, s))
}

// set makes pc the cursor of the seek, or err its error.
func (c *indexSeek) set(pc *index.PropCursor, err error) {
	if c.err = err; err == nil {
		c.pc, c.open = *pc, true
	}
}

// Next advances to the next admitted entity and reports whether there is
// one. It returns false at the end of the seek and on an error (see Err).
func (c *indexSeek) Next() bool {
	c.inv.live("IndexSeekCursor.Next")
	if c.inv.exhausted() {
		return false
	}
	ok := c.err == nil && c.open && c.pc.Next()
	c.inv.set(stepState(ok))
	return ok
}

// ID returns the current entity id.
func (c *indexSeek) ID() uint64 {
	c.inv.access("IndexSeekCursor.ID")
	if !c.open {
		return 0
	}
	return c.pc.ID()
}

// Err returns the error that ended the seek, or nil.
func (c *indexSeek) Err() error {
	c.inv.live("IndexSeekCursor.Err")
	if c.err != nil || !c.open {
		return c.err
	}
	return c.pc.Err()
}

// release returns the current index cursor to its pool.
func (c *indexSeek) release() {
	if c.open {
		c.pc.Close()
		c.open = false
	}
	c.err = nil
}

// Close ends the seek and returns its state to the kernel's pool. Close is idempotent
// (under the gograph_invariants tag a second Close panics instead, and the state is not
// recycled: invariants.go).
func (h *IndexSeekCursor) Close() {
	c := h.indexSeek
	if c == nil || c == closedIndexSeekCursor {
		return
	}
	c.inv.close("IndexSeekCursor.Close")
	c.release()
	if !invariantsEnabled {
		h.indexSeek = closedIndexSeekCursor
		c.k.seekPool.Put(c)
	}
}
