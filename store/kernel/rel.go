package kernel

import (
	"context"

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
// A RelCursor is owned by one goroutine and is not safe for concurrent use.
// It may be re-initialised any number of times; [RelCursor.Close] returns it
// to its kernel's pool. It holds no latch or pin between calls; positioned
// data stays valid until the next Single, Scan, Next or Close.
type RelCursor struct {
	k *Kernel
	//nolint:containedctx // the context of the current Single or Scan, honoured by every Next and accessor
	ctx  context.Context
	snap mvcc.Snapshot
	rb   record.RelBuffer // newest version, read through the scan's ring
	vb   record.VisBuffer // version walk and older versions
	rec  *record.RelRecord
	scan idScan
	err  error

	scanning bool
	live     bool
}

// reset clears the cursor for a new Single or Scan at snapshot s.
func (c *RelCursor) reset(ctx context.Context, s mvcc.Snapshot) {
	c.scan.stop()
	c.ctx, c.snap, c.err = ctx, s, nil
	c.scanning, c.rec = false, nil
}

// Single positions the cursor on relationship id as snapshot s sees it and
// reports whether the relationship exists at s. An id outside the
// relationship id space does not exist. A later Next returns false. Single
// waits only on latches and page I/O, honouring ctx; errors are the record
// stores' (corruption, I/O, ctx).
func (c *RelCursor) Single(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.reset(ctx, s)
	if _, _, ok := record.RelLocation(id); !ok {
		return false, nil
	}
	found, err := c.load(id)
	if err != nil {
		c.err = err
		return false, err
	}
	return found, nil
}

// Scan starts an iteration over the relationships with ids in [from, to)
// that exist at snapshot s, in ascending id order; to = 0 means no upper
// bound. Ids are bounded by the relationship allocator's high-water when Scan
// is called; disjoint ranges may be scanned by distinct cursors concurrently.
// Errors surface through Next and Err.
func (c *RelCursor) Scan(ctx context.Context, s mvcc.Snapshot, from, to uint64) {
	c.reset(ctx, s)
	if err := c.scan.start(c.k, pagefile.FileKindRels, from, to, c.k.relIDs.HighWater()); err != nil {
		c.err = err
		return
	}
	c.scanning = true
}

// Next advances a scan to the next relationship that exists at the snapshot
// and reports whether there is one. It returns false at the end of the
// range, on an error (see Err), and after Single. It allocates nothing when
// the pages are cached.
func (c *RelCursor) Next() bool {
	c.rec = nil
	if !c.scanning || c.err != nil {
		return false
	}
	for {
		id, ok, err := c.scan.step(c.ctx)
		if err != nil {
			return c.fail(err)
		}
		if !ok {
			c.scanning = false
			return false
		}
		found, err := c.load(id)
		if err != nil {
			return c.fail(err)
		}
		if found {
			return true
		}
	}
}

// fail ends the iteration with err.
func (c *RelCursor) fail(err error) bool {
	c.err, c.scanning, c.rec = err, false, nil
	c.scan.stop()
	return false
}

// load reads the version of relationship id visible to the cursor's
// snapshot and positions the cursor on it when it exists. The newest version
// is read through the scan's ring while a scan runs (nil for Single: the
// default strategy); the version walk reads undo records and older versions
// through the default strategy.
func (c *RelCursor) load(id uint64) (bool, error) {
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
func (c *RelCursor) Err() error { return c.err }

// ID returns the id of the current relationship.
func (c *RelCursor) ID() uint64 {
	if c.rec == nil {
		return 0
	}
	return c.rec.ID
}

// Type returns the type token id of the current relationship.
func (c *RelCursor) Type() uint32 {
	if c.rec == nil {
		return 0
	}
	return c.rec.Slot.Type
}

// Source returns the source node id of the current relationship.
func (c *RelCursor) Source() uint64 {
	if c.rec == nil {
		return 0
	}
	return c.rec.Slot.Src
}

// Target returns the target node id of the current relationship; equal to
// Source for a self-loop.
func (c *RelCursor) Target() uint64 {
	if c.rec == nil {
		return 0
	}
	return c.rec.Slot.Dst
}

// Weight returns the encoded weight of the current relationship in the
// store's weight encoding (record.RelStore.Weight); empty for a weightless
// store. The bytes alias the cursor and stay valid until it moves.
func (c *RelCursor) Weight() []byte {
	if c.rec == nil {
		return nil
	}
	return c.rec.Weight
}

// Properties positions pc on the properties of the current relationship
// version. pc copies the property block (or reads a chained one), so it stays
// valid after this cursor moves.
func (c *RelCursor) Properties(pc *PropertyCursor) error {
	if c.rec == nil {
		return ErrNoPosition
	}
	return pc.fromRel(c.ctx, c.rec)
}

// Close ends any iteration and returns the cursor to its kernel's pool. The
// cursor must not be used afterwards; Close is idempotent.
func (c *RelCursor) Close() {
	if !c.live {
		return
	}
	c.reset(context.Background(), mvcc.Snapshot{})
	c.ctx = nil
	c.live = false
	c.k.relPool.Put(c)
}
