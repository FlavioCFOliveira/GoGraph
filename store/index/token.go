package index

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TokenIndex is one token index (docs/storage-format-v1.md §12.5, N54): the
// node labels (LABEL_INDEX, tree 6) or the relationship types
// (RELTYPE_INDEX, tree 7). Entry (token, id>>6) holds a 64-bit bitset whose
// bit id&63 marks id as a candidate carrier of token (D9a): set by the writing
// transaction ([TokenIndex.Add]), cleared only by purge ([Purger]) or by the
// rollback of the set ([Indexes.UndoBit]); every scan rechecks each candidate
// against the version its reader's snapshot sees.
//
// TokenIndex is safe for concurrent use by any number of goroutines. Changes
// of one bitset serialise on the stripe of its id range; scans take no lock.
type TokenIndex struct {
	x      *Indexes
	tree   *btree.Tree
	treeID uint32
	entity Entity
}

// Entity returns the entity kind whose tokens the index holds.
func (t *TokenIndex) Entity() Entity { return t.entity }

// Add marks entity id as a candidate carrier of token, as part of w's
// transaction. When the bit is already set nothing is written; otherwise the
// bit is set in one WRITE record with its IDXBIT undo record, prepared under
// the leaf's exclusive latch (FINDING 4274: undo only on a 0 → 1 flip).
//
// The caller has already written the record version that carries token (the
// write-before-index protocol, doc.go) and holds no page latch. Add waits for
// the stripe of id's range, page I/O, undo space and WAL credits, honouring
// ctx; it fails with the errors of the undo handle, the tree and the WAL.
func (t *TokenIndex) Add(ctx context.Context, w *Writer, token uint32, id uint64) error {
	if err := w.begin(ctx, undo.IndexBitBytes); err != nil {
		return err
	}
	defer w.end(t.x)
	mu := t.x.lockEntity(t.entity, id)
	defer mu.Unlock()
	if err := w.takeCredits(ctx, t.x); err != nil {
		return err
	}
	key := TokenKey(&w.tok, token, id)
	cur, found, err := t.bitset(ctx, key, &w.val)
	if err != nil {
		return err
	}
	bit := uint8(id & 63)
	if cur&(1<<bit) != 0 {
		return nil
	}
	binary.LittleEndian.PutUint64(w.val[:], cur|1<<bit)
	w.log = writeLog{
		tx: w.Tx, credits: &w.credits, treeID: t.treeID, cid: w.CID,
		kind: writeBit, bit: bit, w0: tokenWord(token), w1: id >> 6,
	}
	e := btree.Entry{Key: key, Value: w.val[:]}
	if found {
		err = t.tree.Update(ctx, e, &w.log)
	} else {
		err = t.tree.Insert(ctx, e, &w.log)
	}
	w.log.AbandonFill()
	return err
}

// bitset reads the bitset of key (0 and false when absent). The caller holds
// the key's stripe, so the value stays current until it logs its change.
func (t *TokenIndex) bitset(ctx context.Context, key []byte, buf *[tokenValueBytes]byte) (uint64, bool, error) {
	v, _, found, err := t.tree.Get(ctx, key, buf[:0])
	if err != nil || !found {
		return 0, false, err
	}
	if len(v) != tokenValueBytes {
		return 0, false, corrupt("token-index value is not a 64-bit bitset")
	}
	return binary.LittleEndian.Uint64(v), true, nil
}

// clearBit clears the bit of id in token's bitset, logging the leaf change
// through lg, and reports whether the bit was set. An entry left empty is
// deleted. The caller holds id's stripe and took lg's WAL credits.
func (t *TokenIndex) clearBit(ctx context.Context, token uint32, id uint64, lg btree.Logger) (bool, error) {
	var kb [tokenKeyBytes]byte
	var vb [tokenValueBytes]byte
	key := TokenKey(&kb, token, id)
	cur, found, err := t.bitset(ctx, key, &vb)
	if err != nil {
		return false, err
	}
	mask := uint64(1) << (id & 63)
	if !found || cur&mask == 0 {
		return false, nil
	}
	if next := cur &^ mask; next != 0 {
		binary.LittleEndian.PutUint64(vb[:], next)
		if err := t.tree.Update(ctx, btree.Entry{Key: key, Value: vb[:]}, lg); err != nil {
			return false, err
		}
		return true, nil
	}
	deleted, err := t.tree.Delete(ctx, key, lg)
	if !deleted {
		if err == nil {
			err = corrupt("token-index entry vanished under its stripe")
		}
		return false, err
	}
	// The delete is logged; an error is that of the merge after it.
	return true, err
}

// Scan returns a cursor over the entities that carry token at snapshot s,
// among the ids in [from, to), in ascending id order. Every candidate the
// index holds is rechecked against the version s sees (D9a). to = 0 or
// math.MaxUint64 means no upper bound. The cursor holds no latch between
// calls; Close returns it to the pool.
func (t *TokenIndex) Scan(ctx context.Context, token uint32, from, to uint64, s mvcc.Snapshot) *TokenCursor {
	c, _ := t.x.tokCursors.Get().(*TokenCursor)
	if c == nil {
		c = new(TokenCursor)
	}
	lk, _ := t.x.lookups.Get().(*lookup)
	if lk == nil {
		lk = new(lookup)
	}
	*c = TokenCursor{t: t, ctx: ctx, s: s, lk: lk, token: token, from: from, to: to}
	if to == 0 {
		c.to = math.MaxUint64
	}
	binary.LittleEndian.PutUint64(c.lo[0:], tokenWord(token))
	binary.LittleEndian.PutUint64(c.lo[8:], from>>6)
	if c.to == math.MaxUint64 {
		binary.LittleEndian.PutUint64(c.hi[0:], tokenWord(token)|1)
		binary.LittleEndian.PutUint64(c.hi[8:], 0)
	} else {
		binary.LittleEndian.PutUint64(c.hi[0:], tokenWord(token))
		binary.LittleEndian.PutUint64(c.hi[8:], (c.to-1)>>6+1)
	}
	if from >= c.to {
		c.done = true
		return c
	}
	c.bc = t.tree.Seek(ctx, c.lo[:], c.hi[:])
	return c
}

// TokenCursor iterates the entities a [TokenIndex.Scan] admits.
//
// A TokenCursor is owned by one goroutine and is not safe for concurrent use.
// ID is valid after a Next that returned true.
type TokenCursor struct {
	t     *TokenIndex
	ctx   context.Context //nolint:containedctx // the scan's context, checked by every Next
	bc    *btree.Cursor
	lk    *lookup
	err   error
	s     mvcc.Snapshot
	from  uint64
	to    uint64
	base  uint64
	bits  uint64
	id    uint64
	token uint32
	lo    [tokenKeyBytes]byte
	hi    [tokenKeyBytes]byte
	done  bool
}

// Next advances to the next entity that carries the token at the snapshot
// and reports whether there is one. It returns false at the end of the range
// or on an error (see Err).
func (c *TokenCursor) Next() bool {
	for !c.done {
		if err := c.ctx.Err(); err != nil {
			return c.fail(err)
		}
		if c.bits == 0 {
			if !c.advance() {
				return false
			}
			continue
		}
		b := uint64(bits.TrailingZeros64(c.bits)) //nolint:gosec // G115: a trailing-zero count is in [0, 63] for a non-zero word
		c.bits &^= 1 << b
		id := c.base | b
		if id < c.from || id >= c.to {
			continue
		}
		ok, err := c.lk.hasToken(c.ctx, c.t.x, c.t.entity, id, c.token, c.s)
		if err != nil {
			return c.fail(err)
		}
		if ok {
			c.id = id
			return true
		}
	}
	return false
}

// advance loads the next bitset of the range.
func (c *TokenCursor) advance() bool {
	if !c.bc.Next() {
		if err := c.bc.Err(); err != nil {
			return c.fail(err)
		}
		c.done = true
		return false
	}
	k, v := c.bc.Key(), c.bc.Value()
	if len(k) != tokenKeyBytes || len(v) != tokenValueBytes || binary.LittleEndian.Uint64(k) != tokenWord(c.token) {
		return c.fail(corrupt("token-index entry outside its scan range or of the wrong shape"))
	}
	w1 := binary.LittleEndian.Uint64(k[8:])
	if w1 > math.MaxUint64>>6 {
		return c.fail(corrupt("token-index id range out of bounds"))
	}
	c.base, c.bits = w1<<6, binary.LittleEndian.Uint64(v)
	return true
}

// fail ends the iteration with err.
func (c *TokenCursor) fail(err error) bool {
	c.err, c.done = err, true
	return false
}

// ID returns the current entity id.
func (c *TokenCursor) ID() uint64 { return c.id }

// Err returns the error that ended the iteration, or nil.
func (c *TokenCursor) Err() error { return c.err }

// Close ends the iteration and returns the cursor to its pool. The cursor
// must not be used afterwards.
func (c *TokenCursor) Close() {
	x := c.t.x
	if c.bc != nil {
		c.bc.Close()
	}
	c.lk.trim()
	x.lookups.Put(c.lk)
	*c = TokenCursor{}
	x.tokCursors.Put(c)
}

// UndoBit applies the rollback of an IDXBIT undo record (format §13.3,
// §15.5): it clears the bit the record names in LABEL_INDEX or
// RELTYPE_INDEX, logging the leaf change through lg — the CLR logger of the
// rollback, whose WAL credits are taken after the stripe and before any
// latch ([undo.CreditTaker]) — and
// reports whether the bit was set. A bit already clear changes nothing (a
// repeated rollback after a crash). It takes the stripe of the record's id
// range.
func (x *Indexes) UndoBit(ctx context.Context, rec *undo.Record, lg btree.Logger) (bool, error) {
	if rec == nil || rec.Kind != undo.KindIndexBit {
		return false, ErrInvalidConfig
	}
	var t *TokenIndex
	switch rec.TreeID {
	case btree.TreeLabelIndex:
		t = &x.labels
	case btree.TreeRelTypeIndex:
		t = &x.types
	default:
		return false, corrupt("IDXBIT undo record names a tree that is not a token index")
	}
	w0, w1 := rec.KeyWords[0], rec.KeyWords[1]
	if w0&math.MaxUint32 != 0 || rec.Bit > 63 || w1 > math.MaxUint64>>6 {
		return false, corrupt("IDXBIT undo record key out of the token-index layout")
	}
	id := w1<<6 | uint64(rec.Bit)
	mu := x.lockEntity(t.entity, id)
	defer mu.Unlock()
	// The CLR's WAL credits after the stripe, never before it (task 3427;
	// NOTE 4708 on task 3436).
	if ct, ok := lg.(undo.CreditTaker); ok {
		if err := ct.TakeCredits(ctx); err != nil {
			return false, err
		}
	}
	return t.clearBit(ctx, uint32(w0>>32), id, lg)
}

// UndoInsert applies the rollback of an IDXINS undo record (format §13.3,
// §15.5): it deletes the entry the record names from its property-index tree,
// logging the leaf change through lg — the CLR logger of the rollback, whose
// WAL credits are taken after the stripe and before any latch
// ([undo.CreditTaker]) — and reports whether
// the entry was present. An absent entry, or a tree dropped since, changes
// nothing. It takes the stripe of the entry's entity when the index is
// registered.
func (x *Indexes) UndoInsert(ctx context.Context, rec *undo.Record, lg btree.Logger) (bool, error) {
	if rec == nil || rec.Kind != undo.KindIndexInsert {
		return false, ErrInvalidConfig
	}
	if len(rec.Key) < idBytes {
		return false, corrupt("IDXINS undo record key shorter than an entity id")
	}
	id := binary.BigEndian.Uint64(rec.Key[len(rec.Key)-idBytes:])
	var tree *btree.Tree
	if p, ok := x.Property(rec.TreeID); ok {
		// A property-index key is a value followed by the entity id. An
		// unregistered tree may be a system tree whose key is the id alone
		// (KEY_BY_ID, logged by record.UserKeyStore).
		if len(rec.Key) == idBytes {
			return false, corrupt("IDXINS undo record of a property index without a value")
		}
		tree = p.tree
		mu := x.lockEntity(p.def.Entity, id)
		defer mu.Unlock()
	} else {
		// Unregistered: no writer or purger of this package reaches the tree.
		t, err := x.dir.Open(ctx, rec.TreeID)
		if errors.Is(err, btree.ErrTreeNotFound) || errors.Is(err, btree.ErrTreeDropped) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		tree = t
	}
	// The CLR's WAL credits after the stripe, never before it (task 3427;
	// NOTE 4708 on task 3436).
	if ct, ok := lg.(undo.CreditTaker); ok {
		if err := ct.TakeCredits(ctx); err != nil {
			return false, err
		}
	}
	found, err := tree.Delete(ctx, rec.Key, lg)
	if errors.Is(err, btree.ErrTreeDropped) {
		return false, nil
	}
	return found, err
}
