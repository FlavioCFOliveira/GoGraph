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
// An IndexSeekCursor is owned by one goroutine and is not safe for concurrent
// use. It may be re-initialised any number of times; [IndexSeekCursor.Close]
// returns it to its kernel's pool.
type IndexSeekCursor struct {
	k    *Kernel
	pc   *index.PropCursor
	err  error
	live bool
}

// SeekEqual starts an iteration over the entities whose value of idx's
// property equals v at snapshot s. Errors — a nil idx (ErrInvalidArgument),
// index.ErrUnsupportedSeek, a value the property store refuses — surface
// through Next and Err.
func (c *IndexSeekCursor) SeekEqual(ctx context.Context, s mvcc.Snapshot, idx *index.PropIndex, v value.PropertyValue) {
	c.release()
	if idx == nil {
		c.err = fmt.Errorf("%w: nil property index", ErrInvalidArgument)
		return
	}
	c.pc, c.err = idx.SeekEqual(ctx, v, s)
}

// SeekRange starts an iteration over the entities whose value of idx's
// property lies between lo and hi at snapshot s; a nil bound is unbounded.
// Errors — a nil idx (ErrInvalidArgument), index.ErrUnsupportedSeek —
// surface through Next and Err.
func (c *IndexSeekCursor) SeekRange(ctx context.Context, s mvcc.Snapshot, idx *index.PropIndex, lo, hi *index.Bound) {
	c.release()
	if idx == nil {
		c.err = fmt.Errorf("%w: nil property index", ErrInvalidArgument)
		return
	}
	c.pc, c.err = idx.SeekRange(ctx, lo, hi, s)
}

// Next advances to the next admitted entity and reports whether there is
// one. It returns false at the end of the seek and on an error (see Err).
func (c *IndexSeekCursor) Next() bool { return c.err == nil && c.pc != nil && c.pc.Next() }

// ID returns the current entity id.
func (c *IndexSeekCursor) ID() uint64 {
	if c.pc == nil {
		return 0
	}
	return c.pc.ID()
}

// Err returns the error that ended the seek, or nil.
func (c *IndexSeekCursor) Err() error {
	if c.err != nil || c.pc == nil {
		return c.err
	}
	return c.pc.Err()
}

// release returns the current index cursor to its pool.
func (c *IndexSeekCursor) release() {
	if c.pc != nil {
		c.pc.Close()
		c.pc = nil
	}
	c.err = nil
}

// Close ends the seek and returns the cursor to its kernel's pool. The cursor
// must not be used afterwards; Close is idempotent.
func (c *IndexSeekCursor) Close() {
	if !c.live {
		return
	}
	c.release()
	c.live = false
	c.k.seekPool.Put(c)
}
