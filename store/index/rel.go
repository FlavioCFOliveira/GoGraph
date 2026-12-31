package index

import (
	"context"
	"math"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Relationship indexes (sprint 382 task 3439, catalogue need N56;
// docs/storage-format-v1.md §12.5, §12.6; decisions D9a, D10a).
//
// They are durable B+trees; graph/index/relprop describes them to the planner:
//
//   - a relationship-PROPERTY index (hash or btree kind, D10a: one ordered
//     tree serves both) is a [PropIndex] registered with Entity [EntityRel]:
//     key enc(value) ‖ relationship id, maintained, rolled back and purged
//     exactly as a node property index (Insert, UndoInsert, [Purger]);
//   - the relationship-TYPE (LOOKUP) index is RELTYPE_INDEX ([Indexes.RelTypes],
//     tree 7), which the engine keeps for every relationship whatever the
//     schema holds, so a LOOKUP definition needs no tree of its own.
//
// A relationship id is the stable handle of one relationship instance, so
// parallel relationships of one node pair are distinct entries. Purge removes
// an entry keyed by a relationship id before the record purger releases that
// id ([Purger] sits in front of store/record.SlotPurger; 3436 DECISION 4636),
// so a reused id never inherits a stale entry.
//
// [RelCursor] answers both kinds with the relationship's type and stored
// endpoints, read from the same visible version the D9a recheck resolves:
// the consumer (the relationship index scan operator) needs the endpoints of
// each hit, and resolving the version once serves the value, the type and the
// endpoints together.

// RelHit is one relationship a [RelCursor] returns: its id (the stable handle
// of the instance), its type, and its stored start and end node, as the
// version visible at the cursor's snapshot holds them.
//
// A RelHit is a plain value and safe for concurrent reads.
type RelHit struct {
	// ID is the relationship id.
	ID uint64
	// Start and End are the stored source and destination node ids; equal
	// for a self-loop.
	Start, End uint64
	// Type is the relationship type token id.
	Type uint32
}

// relMode is the source a RelCursor iterates.
type relMode uint8

const (
	relNone   relMode = iota
	relLookup         // RELTYPE_INDEX bitsets (LOOKUP)
	relProp           // a relationship property index
)

// RelCursor iterates the relationships a relationship index admits at one
// snapshot: [RelCursor.Lookup] over the type index, [RelCursor.SeekEqual] and
// [RelCursor.SeekRange] over a relationship property index. Every candidate is
// rechecked against the version the snapshot sees (D9a): the relationship
// must exist, have the index's type and, for a property index, hold the
// indexed property with a value whose key form is the entry's.
//
// The zero RelCursor is ready to use and may be kept on the caller's stack and
// reused: each Lookup or Seek starts a new iteration, and Close releases the
// pooled state of the current one. Hit is valid after a Next that returned
// true. A RelCursor is owned by one goroutine and is not safe for concurrent
// use.
type RelCursor struct {
	tc   *TokenCursor
	pc   *PropCursor
	err  error
	hit  RelHit
	mode relMode
	done bool
}

// Lookup starts an iteration over the relationships of type relType at
// snapshot s whose ids lie in [from, to), in ascending id order, read from
// RELTYPE_INDEX (the LOOKUP index). to = 0 or math.MaxUint64 means no upper
// bound; the id range supports morsel partitioning. An iteration c was running
// is closed first.
func (c *RelCursor) Lookup(ctx context.Context, x *Indexes, relType uint32, from, to uint64, s mvcc.Snapshot) {
	c.Close()
	c.tc = x.types.Scan(ctx, relType, from, to, s)
	c.mode = relLookup
}

// SeekEqual starts an iteration over the relationships whose value of p's
// property equals v at snapshot s, under the openCypher equality of
// [PropIndex.SeekEqual]. It fails with an error wrapping [ErrInvalidConfig]
// when p is not a relationship index, with [ErrUnsupportedSeek] for a list
// holding numbers, and with an error wrapping record.ErrInvalidValue for a
// value the property store refuses; c is then closed. An iteration c was
// running is closed first.
func (c *RelCursor) SeekEqual(ctx context.Context, p *PropIndex, v value.PropertyValue, s mvcc.Snapshot) error {
	c.Close()
	if err := relIndex(p); err != nil {
		return err
	}
	pc, err := p.SeekEqual(ctx, v, s)
	if err != nil {
		return err
	}
	c.pc, c.mode = pc, relProp
	return nil
}

// SeekRange starts an iteration over the relationships whose value of p's
// property lies between lo and hi at snapshot s, under the openCypher ordering
// of [PropIndex.SeekRange] (a nil bound is unbounded; both nil admits every
// relationship of p's type that holds the property). Errors are those of
// [RelCursor.SeekEqual], with [ErrUnsupportedSeek] for a bound of a kind
// openCypher does not order.
func (c *RelCursor) SeekRange(ctx context.Context, p *PropIndex, lo, hi *Bound, s mvcc.Snapshot) error {
	c.Close()
	if err := relIndex(p); err != nil {
		return err
	}
	pc, err := p.SeekRange(ctx, lo, hi, s)
	if err != nil {
		return err
	}
	c.pc, c.mode = pc, relProp
	return nil
}

// relIndex checks that p is a registered relationship property index.
func relIndex(p *PropIndex) error {
	if p == nil || p.def.Entity != EntityRel {
		return ErrInvalidConfig
	}
	return nil
}

// Next advances to the next admitted relationship and reports whether there
// is one. It returns false at the end of the iteration, on an error (see
// Err), and when no iteration was started.
func (c *RelCursor) Next() bool {
	if c.done {
		return false
	}
	switch c.mode {
	case relLookup:
		return c.nextLookup()
	case relProp:
		return c.nextProp()
	}
	return false
}

// nextLookup is Next over the type index: the bitset walk of
// [TokenCursor.Next], with a recheck that keeps the visible version's
// endpoints.
func (c *RelCursor) nextLookup() bool {
	t := c.tc
	x := t.t.x
	for !t.done {
		if err := readable(t.ctx, t.s); err != nil {
			return c.fail(err)
		}
		if t.bits == 0 {
			if !t.advance() {
				return c.fail(t.err)
			}
			continue
		}
		b := uint64(bits.TrailingZeros64(t.bits)) //nolint:gosec // G115: a trailing-zero count is in [0, 63] for a non-zero word
		t.bits &^= 1 << b
		id := t.base | b
		if id < t.from || id >= t.to {
			continue
		}
		rec, ok, err := x.vis.Rel(t.ctx, id, t.s, &t.lk.vb)
		if err != nil {
			return c.fail(err)
		}
		if ok && rec.Slot.Type == t.token {
			c.set(rec)
			return true
		}
	}
	return c.fail(t.err)
}

// nextProp is Next over a relationship property index: the range walk of
// [PropCursor.Next], with a recheck that keeps the visible version's type and
// endpoints.
func (c *RelCursor) nextProp() bool {
	pc := c.pc
	for !pc.done {
		if err := readable(pc.ctx, pc.s); err != nil {
			return c.fail(err)
		}
		if !pc.open {
			if pc.ri >= pc.nr {
				pc.done = true
				return c.fail(nil)
			}
			r := &pc.ranges[pc.ri]
			pc.bc, pc.open = *pc.p.tree.Seek(pc.ctx, pc.bytesOf(r.treeLo), pc.bytesOf(r.treeHi)), true
		}
		if !pc.bc.Next() {
			err := pc.bc.Err()
			pc.bc.Close()
			pc.open = false
			pc.ri++
			if err != nil {
				return c.fail(err)
			}
			continue
		}
		r := &pc.ranges[pc.ri]
		key, f := pc.bc.Key(), pc.bc.Flags()
		part, id, ok := splitEntryKey(key, f)
		if !ok {
			return c.fail(corrupt("property-index entry key of the wrong shape"))
		}
		oversize := f&btree.FlagOversize != 0
		if !oversize && !pc.admits(r, part) {
			continue
		}
		rec, has, err := relValue(pc.ctx, pc.p, pc.lk, id, pc.s)
		if err != nil {
			return c.fail(err)
		}
		if !has || !formMatches(part, f, pc.lk.enc) || (oversize && !pc.admits(r, pc.lk.enc)) {
			continue
		}
		c.set(rec)
		return true
	}
	return c.fail(pc.err)
}

// relValue is the D9a recheck of a relationship property index entry: it
// resolves the version of relationship id visible to s (aliasing lk.vb), and
// reports whether it exists, has p's type and holds p's property, whose full
// encoding it leaves in lk.enc. It applies the steps of
// store/record.Visibility.RecheckRelProp — the visible version, its property
// block read through the chain store when it is chained (PROPS_CHAIN), the
// property entry, an out-of-line value read through its chain — on a version
// it keeps, so the hit's type and endpoints come from the same resolution.
func relValue(ctx context.Context, p *PropIndex, lk *lookup, id uint64, s mvcc.Snapshot) (*record.RelRecord, bool, error) {
	x := p.x
	rec, ok, err := x.vis.Rel(ctx, id, s, &lk.vb)
	if err != nil || !ok || rec.Slot.Type != p.def.Token {
		return nil, false, err
	}
	block, err := relPropBlock(ctx, x.chains, rec, &lk.props)
	if err != nil {
		return nil, false, err
	}
	has, err := propEnc(ctx, x.chains, block, id, p.def.PropKey, &lk.val, &lk.enc)
	if err != nil || !has {
		return nil, false, err
	}
	return rec, true, nil
}

// set records rec as the current hit.
func (c *RelCursor) set(rec *record.RelRecord) {
	c.hit = RelHit{ID: rec.ID, Start: rec.Slot.Src, End: rec.Slot.Dst, Type: rec.Slot.Type}
}

// fail ends the iteration with err (nil at the end of the range).
func (c *RelCursor) fail(err error) bool {
	c.err, c.done = err, true
	return false
}

// Hit returns the current relationship.
func (c *RelCursor) Hit() RelHit { return c.hit }

// Err returns the error that ended the iteration, or nil.
func (c *RelCursor) Err() error { return c.err }

// Close ends the current iteration and returns its pooled state. c may be
// reused by a new Lookup or Seek; closing a closed or zero cursor does
// nothing.
func (c *RelCursor) Close() {
	if c.tc != nil {
		c.tc.Close()
	}
	if c.pc != nil {
		c.pc.Close()
	}
	*c = RelCursor{}
}

// CountRangeBound returns an upper bound of [PropIndex.CountRange] without a read of any
// entity: the number of index entries of the range. It counts the old versions that have not
// been purged, and may count the values equal to an exclusive bound. A seek of the range reads
// each entry it counts. It stops as [PropIndex.CountRange] does, after budget entries, and
// reads a few entries of each leaf. It serves the choice of a plan, never an answer. Errors are
// those of [PropIndex.CountRange].
//
// One closed bound given as both lo and hi asks for the values equal to it: the count is that
// of [PropIndex.SeekEqual], for every value which that seeks, those without an order included.
//
// It is for the packages of the engine, not for programs that use a store.
func (p *PropIndex) CountRangeBound(ctx context.Context, lo, hi *Bound, s mvcc.Snapshot, budget uint64) (uint64, bool, error) {
	var c *propScan
	var err error
	if lo != nil && lo == hi && !lo.Exclusive {
		c, err = p.seekEqual(ctx, lo.Value, s)
	} else {
		c, err = p.seekRange(ctx, lo, hi, s)
	}
	if err != nil {
		return 0, false, err
	}
	defer c.release()
	var n uint64
	for i := range c.ranges[:c.nr] {
		r := &c.ranges[i]
		bc := p.tree.Seek(ctx, c.bytesOf(r.treeLo), c.bytesOf(r.treeHi))
		for bc.Next() {
			if err := readable(ctx, s); err != nil {
				bc.Close()
				return 0, false, err
			}
			if n += 1 + uint64(bc.SkipLeaf()); n > budget { //nolint:gosec // G115: a count of entries of one page
				bc.Close()
				return budget + 1, false, nil
			}
		}
		err := bc.Err()
		bc.Close()
		if err != nil {
			return 0, false, err
		}
	}
	return n, true, nil
}

// CountRange counts the entities whose value of p's property lies between lo
// and hi at snapshot s (the admission of [PropIndex.SeekRange], every
// candidate rechecked), stopping once the count exceeds budget. It returns the
// exact count and true, or budget+1 and false when the count exceeds budget
// (budget = math.MaxUint64 never stops early). It reads the entity of every entry; the
// planner's gates take [PropIndex.CountRangeBound]. Errors are those
// of [PropIndex.SeekRange] and of the scan.
func (p *PropIndex) CountRange(ctx context.Context, lo, hi *Bound, s mvcc.Snapshot, budget uint64) (uint64, bool, error) {
	c, err := p.SeekRange(ctx, lo, hi, s)
	if err != nil {
		return 0, false, err
	}
	defer c.Close()
	var n uint64
	for c.Next() {
		if n == budget && budget != math.MaxUint64 {
			return budget + 1, false, nil
		}
		n++
	}
	if err := c.Err(); err != nil {
		return 0, false, err
	}
	return n, true, nil
}
