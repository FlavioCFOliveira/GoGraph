package index

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TokenIndex is one token index (docs/storage-format-v1.md §12.5, N54): the
// node labels (LABEL_INDEX, tree 6) or the relationship types
// (RELTYPE_INDEX, tree 7). Entry (token, id>>6) holds a 64-bit bitset whose
// bit id&63 marks id as a candidate carrier of token (D9a): set by the writing
// transaction ([TokenIndex.Add]), cleared only by purge ([Purger]: of the
// version that carried the token, or of a rolled-back transaction that added
// it over a set bit) or by the rollback of the set ([Indexes.UndoBit]); every
// scan rechecks each candidate against the version its reader's snapshot
// sees.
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
// transaction, in one descent of the tree ([btree.Tree.Edit]). When the bit is clear it is set in one WRITE record with its
// IDXBIT undo record, prepared under the leaf's exclusive latch; rollback
// clears it. When the bit is already set the leaf is not changed (FINDING
// 4274: rollback must not clear what another version may need), and an
// undo-only WRITE record logs the no-flip IDXBIT record, whose rollback
// changes nothing and which purge of the transaction, if it rolls back,
// re-checks (rmp #3739).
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
	bit := uint8(id & 63)
	w.log = writeLog{
		tx: w.Tx, credits: &w.credits, treeID: t.treeID, cid: w.CID,
		kind: writeBit, bit: bit, w0: tokenWord(token), w1: id >> 6,
	}
	set, err := t.tree.Edit(ctx, TokenKey(&w.tok, token, id), w.val[:0], (*bitSetter)(w))
	w.log.AbandonFill()
	if err != nil || set {
		return err
	}
	return w.logNoFlipBit(ctx, t.treeID, bit, tokenWord(token), id>>6)
}

// bitSetter is the [btree.EntryEditor] of [TokenIndex.Add]: a [Writer] that sets the bit w.log.bit
// of the bitset it is given, unless the bit is set. It logs the change through w.log.
//
// Concurrency: that of the Writer.
type bitSetter Writer

// EditEntry implements [btree.EntryEditor]. Its caller holds the stripe of the bitset, so a second
// run finds the value of the first.
func (w *bitSetter) EditEntry(_ context.Context, value []byte, _ btree.EntryFlags, found bool) ([]byte, btree.EntryFlags, bool, error) {
	var cur uint64
	if found {
		if len(value) != tokenValueBytes {
			return nil, 0, false, corrupt("token-index value is not a 64-bit bitset")
		}
		cur = binary.LittleEndian.Uint64(value)
	}
	mask := uint64(1) << w.log.bit
	if cur&mask != 0 {
		return nil, 0, false, nil
	}
	binary.LittleEndian.PutUint64(w.val[:], cur|mask)
	return w.val[:], 0, true, nil
}

// LogLeaf implements [btree.Logger].
func (w *bitSetter) LogLeaf(c pagecache.PageChange) error { return w.log.LogLeaf(c) }

// FillValue implements [btree.ValueFiller].
func (w *bitSetter) FillValue(ctx context.Context, value []byte) error {
	return w.log.FillValue(ctx, value)
}

// AbandonFill implements [btree.ValueFiller].
func (w *bitSetter) AbandonFill() { w.log.AbandonFill() }

// HeldCredits implements [btree.CreditHolder].
func (w *bitSetter) HeldCredits() *wal.Credits { return w.log.HeldCredits() }

var (
	_ btree.EntryEditor  = (*bitSetter)(nil)
	_ btree.ValueFiller  = (*bitSetter)(nil)
	_ btree.CreditHolder = (*bitSetter)(nil)
)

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
	return &TokenCursor{t.scan(ctx, token, from, to, s)} // inlined, as btree.Tree.Seek is
}

func (t *TokenIndex) scan(ctx context.Context, token uint32, from, to uint64, s mvcc.Snapshot) *tokenScan {
	c, _ := t.x.tokCursors.Get().(*tokenScan)
	if c == nil {
		c = new(tokenScan)
	}
	lk, _ := t.x.lookups.Get().(*lookup)
	if lk == nil {
		lk = new(lookup)
	}
	*c = tokenScan{t: t, ctx: ctx, s: s, lk: lk, token: token, from: from, to: to}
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
	c.bc = *t.tree.Seek(ctx, c.lo[:], c.hi[:])
	return c
}

// ScanAll returns a cursor over the entities that carry EVERY token of tokens
// at snapshot s, among the ids in [from, to), in ascending id order: the
// set-at-a-time conjunction of a multi-label node pattern. One token is
// [TokenIndex.Scan].
//
// The bitsets of the tokens are walked in lockstep by id range and ANDed word
// by word, so only an id whose bit is set for every token is rechecked (D9a),
// once, against the version s sees. This is sound because a bit is cleared
// only by purge or by the rollback of its own set: each token's bitsets are a
// superset of its carriers at every snapshot a reader may hold, so their AND
// is a superset of the conjunction, and the recheck removes the rest. The
// cost is the token-index entries of the ranges plus one recheck per
// surviving id, where a scan of one token with a per-candidate test of the
// others pays one recheck per carrier of the first token.
//
// tokens is copied; an empty tokens yields an empty cursor. to = 0 or
// math.MaxUint64 means no upper bound. Close returns the cursor to the pool.
func (t *TokenIndex) ScanAll(ctx context.Context, tokens []uint32, from, to uint64, s mvcc.Snapshot) *TokenCursor {
	return &TokenCursor{t.scanAll(ctx, tokens, from, to, s)}
}

func (t *TokenIndex) scanAll(ctx context.Context, tokens []uint32, from, to uint64, s mvcc.Snapshot) *tokenScan {
	if len(tokens) == 1 {
		return t.scan(ctx, tokens[0], from, to, s)
	}
	c, _ := t.x.tokCursors.Get().(*tokenScan)
	if c == nil {
		c = new(tokenScan)
	}
	lk, _ := t.x.lookups.Get().(*lookup)
	if lk == nil {
		lk = new(lookup)
	}
	legs, toks := c.legs[:0], c.toks[:0]
	*c = tokenScan{t: t, ctx: ctx, s: s, lk: lk, from: from, to: to}
	if to == 0 {
		c.to = math.MaxUint64
	}
	if len(tokens) == 0 || from >= c.to {
		c.legs, c.toks, c.done = legs, toks, true
		return c
	}
	// Every leg is appended before any Seek, so the lo/hi arrays the tree
	// cursors keep referencing do not move under them.
	for _, tok := range tokens {
		var lg tokenLeg
		lg.token = tok
		binary.LittleEndian.PutUint64(lg.lo[0:], tokenWord(tok))
		binary.LittleEndian.PutUint64(lg.lo[8:], from>>6)
		if c.to == math.MaxUint64 {
			binary.LittleEndian.PutUint64(lg.hi[0:], tokenWord(tok)|1)
			binary.LittleEndian.PutUint64(lg.hi[8:], 0)
		} else {
			binary.LittleEndian.PutUint64(lg.hi[0:], tokenWord(tok))
			binary.LittleEndian.PutUint64(lg.hi[8:], (c.to-1)>>6+1)
		}
		legs = append(legs, lg)
		toks = append(toks, tok)
	}
	for i := range legs {
		legs[i].bc = *t.tree.Seek(ctx, legs[i].lo[:], legs[i].hi[:])
	}
	c.legs, c.toks = legs, toks
	return c
}

// CountAllBound returns an upper bound of the number of entities that carry
// every token of tokens at any snapshot a reader may hold: the population of
// the AND of the tokens' bitsets, with no recheck. A bit is cleared only by
// purge or by the rollback of its own set, so the bound never under-counts;
// it over-counts by the stale candidates purge has not yet cleared. The cost
// is the token-index entries of the tokens' id ranges and no record read. An
// empty tokens counts 0.
func (t *TokenIndex) CountAllBound(ctx context.Context, tokens []uint32) (uint64, error) {
	if len(tokens) == 0 {
		return 0, nil
	}
	var none mvcc.Snapshot
	c := t.ScanAll(ctx, tokens, 0, 0, none)
	defer c.Close()
	var n uint64
	for !c.done && c.advance() {
		n += uint64(bits.OnesCount64(c.bits)) //nolint:gosec // G115: a population count is in [0, 64]
		c.bits = 0
	}
	return n, c.err
}

// tokenLeg is one token's walk of a [TokenIndex.ScanAll] conjunction: its
// tree cursor, its key bounds, and the id range (w1) and bitset of its
// current entry.
type tokenLeg struct {
	bc    btree.Cursor
	w1    uint64
	bits  uint64
	lo    [tokenKeyBytes]byte
	hi    [tokenKeyBytes]byte
	token uint32
}

// TokenCursor iterates the entities a [TokenIndex.Scan] admits.
//
// A TokenCursor is owned by one goroutine and is not safe for concurrent use.
// ID is valid after a Next that returned true. A closed cursor returns nothing, its Err is
// not nil, and a second Close does nothing ([btree.Cursor]).
type TokenCursor struct{ *tokenScan }

// closedTokenScan is the state of every closed cursor. Nothing writes to it.
var closedTokenScan = &tokenScan{err: errCursorClosed, done: true}

// tokenScan is the pooled state of a [TokenCursor].
type tokenScan struct {
	t     *TokenIndex
	ctx   context.Context //nolint:containedctx // the scan's context, checked by every Next
	bc    btree.Cursor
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
	// legs and toks are set by ScanAll (two or more tokens) and empty for
	// Scan.
	legs []tokenLeg
	toks []uint32
	// whole is set by ReadWhole; body is then the version of the current node, in lk, and
	// read that there is one.
	body  *record.NodeBody
	whole bool
	read  bool
	// second says that a bitset was loaded before the present one.
	second bool
	// src is the read-ahead of the store, nil for none, and ahead the scan's own part of it,
	// nil until the page cache is full (tokenahead.go).
	src   *readahead.Source
	ahead *tokenAhead
}

// Next advances to the next entity that carries the token at the snapshot
// and reports whether there is one. It returns false at the end of the range
// or on an error (see Err).
func (c *tokenScan) Next() bool {
	for c.err == nil && (!c.done || c.ahead.queued()) {
		if err := readable(c.ctx, c.s); err != nil {
			return c.fail(err)
		}
		var id uint64
		if c.ahead.takes() {
			if !c.ahead.fill(c) {
				return false
			}
			id, _ = c.ahead.nodes.Pop(c.ctx)
		} else {
			if c.bits == 0 {
				if !c.advance() {
					return false
				}
				if c.ahead == nil && c.second && c.src.Crowded() {
					c.startAhead()
				}
				c.second = true
				continue
			}
			var in bool
			if id, in = c.candidate(); !in {
				continue
			}
			if c.ahead != nil {
				c.ahead.nodes.Missed(id)
			}
		}
		var ok bool
		var err error
		switch {
		case c.whole:
			ok, err = c.readWhole(id)
		case len(c.legs) == 0:
			ok, err = c.lk.hasToken(c.ctx, c.t.x, c.t.entity, id, c.token, c.s)
		default:
			ok, err = c.lk.hasTokens(c.ctx, c.t.x, c.t.entity, id, c.toks, c.s)
		}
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

// candidate takes the next id out of the loaded bitset, which is not empty, and reports whether it
// is in the range of the scan.
func (c *tokenScan) candidate() (id uint64, in bool) {
	b := uint64(bits.TrailingZeros64(c.bits)) //nolint:gosec // G115: a trailing-zero count is in [0, 63] for a non-zero word
	c.bits &^= 1 << b
	id = c.base | b
	return id, id >= c.from && id < c.to
}

// advance loads the next bitset of the range: the token's next entry, or for
// a conjunction the AND of the next id range every leg holds.
func (c *tokenScan) advance() bool {
	if len(c.legs) != 0 {
		return c.advanceAll()
	}
	w1, b, ok := c.step(&c.bc, c.token)
	if !ok {
		return false
	}
	c.base, c.bits = w1<<6, b
	return true
}

// step moves bc to its next entry and decodes it as token's bitset. At the
// end of the range or on an error it ends the iteration and returns false.
func (c *tokenScan) step(bc *btree.Cursor, token uint32) (w1, b uint64, ok bool) {
	if !bc.Next() {
		if err := bc.Err(); err != nil {
			return 0, 0, c.fail(err)
		}
		c.done = true
		return 0, 0, false
	}
	k, v := bc.Key(), bc.Value()
	if len(k) != tokenKeyBytes || len(v) != tokenValueBytes || binary.LittleEndian.Uint64(k) != tokenWord(token) {
		return 0, 0, c.fail(corrupt("token-index entry outside its scan range or of the wrong shape"))
	}
	w1 = binary.LittleEndian.Uint64(k[8:])
	if w1 > math.MaxUint64>>6 {
		return 0, 0, c.fail(corrupt("token-index id range out of bounds"))
	}
	return w1, binary.LittleEndian.Uint64(v), true
}

// stepLeg moves leg i to its next entry.
func (c *tokenScan) stepLeg(i int) bool {
	lg := &c.legs[i]
	w1, b, ok := c.step(&lg.bc, lg.token)
	if ok {
		lg.w1, lg.bits = w1, b
	}
	return ok
}

// legSeekAfter is the number of entries a lagging leg steps through before it
// re-seeks to the target id range: a few steps are cheaper than a descent
// when the gap is short, and the descent bounds the cost of a long one.
const legSeekAfter = 4

// reachLeg moves leg i to its first entry at or after id range target.
func (c *tokenScan) reachLeg(i int, target uint64) bool {
	lg := &c.legs[i]
	for n := 0; lg.w1 < target; n++ {
		if n == legSeekAfter {
			// Re-seek: a new tree cursor from (token, target) to the leg's
			// unchanged upper bound.
			lg.bc.Close()
			binary.LittleEndian.PutUint64(lg.lo[8:], target)
			lg.bc = *c.t.tree.Seek(c.ctx, lg.lo[:], lg.hi[:])
		}
		if !c.stepLeg(i) {
			return false
		}
	}
	return true
}

// advanceAll loads the AND of the next id range present in every leg: a
// leapfrog over the legs' entries, each leg moved forward until it reaches the
// largest range any leg holds. A range absent from one leg has no id in the
// conjunction. The iteration ends when any leg is exhausted.
func (c *tokenScan) advanceAll() bool {
	// Every leg leaves its last aligned range (or, on the first call, loads
	// its first entry).
	for i := range c.legs {
		if !c.stepLeg(i) {
			return false
		}
	}
	for {
		if err := c.ctx.Err(); err != nil {
			return c.fail(err)
		}
		target := c.legs[0].w1
		for i := 1; i < len(c.legs); i++ {
			target = max(target, c.legs[i].w1)
		}
		aligned := true
		for i := range c.legs {
			if !c.reachLeg(i, target) {
				return false
			}
			if c.legs[i].w1 != target {
				aligned = false
			}
		}
		if aligned {
			b := c.legs[0].bits
			for i := 1; i < len(c.legs); i++ {
				b &= c.legs[i].bits
			}
			c.base, c.bits = target<<6, b
			return true
		}
	}
}

// fail ends the iteration with err.
func (c *tokenScan) fail(err error) bool {
	c.err, c.done = err, true
	return false
}

// ReadWhole makes the recheck of a node read its whole version, not its label list alone, from
// the next call of Next on, so that [TokenCursor.PropBlock] can hand on the properties of the
// node. It changes nothing in a scan of relationships.
func (c *tokenScan) ReadWhole() { c.whole = c.t != nil && c.t.entity == EntityNode }

// readWhole is the recheck of node id after ReadWhole: [lookup.hasTokens] on the whole version.
func (c *tokenScan) readWhole(id uint64) (bool, error) {
	c.read = false
	var ok bool
	var err error
	if c.body, ok, err = c.lk.visibleNode(c.ctx, c.t.x, id, c.s); err != nil || !ok {
		return false, err
	}
	labels := c.body.Labels()
	toks := c.toks
	if len(c.legs) == 0 {
		toks = []uint32{c.token}
	}
	for _, t := range toks {
		if has, err := nodeHasLabel(c.ctx, c.t.x.chains, &labels, id, t, &c.lk.chain); err != nil || !has {
			return false, err
		}
	}
	c.read = true
	return true, nil
}

// PropBlock returns the property block of the current node (§8.4) without copying it, or false
// when the node keeps it in a chain and when the scan does not read whole nodes. The bytes are
// valid until the next call of Next or Close.
func (c *tokenScan) PropBlock() ([]byte, bool) {
	if !c.read {
		return nil, false
	}
	_, chained := c.body.PropsChain()
	return c.body.PropBlock(), !chained
}

// ID returns the current entity id.
func (c *tokenScan) ID() uint64 { return c.id }

// Err returns the error that ended the iteration, or nil.
func (c *tokenScan) Err() error { return c.err }

// Close ends the iteration and returns its state to the pool. Closing a closed or zero
// cursor does nothing.
func (h *TokenCursor) Close() {
	c := h.tokenScan
	if c == nil || c == closedTokenScan {
		return
	}
	h.tokenScan = closedTokenScan
	x := c.t.x
	c.bc.Close()
	legs := c.legs
	for i := range legs {
		legs[i].bc.Close()
		legs[i] = tokenLeg{}
	}
	toks := c.toks
	c.ahead.close()
	c.lk.trim()
	x.lookups.Put(c.lk)
	*c = tokenScan{legs: legs[:0], toks: toks[:0]}
	x.tokCursors.Put(c)
}

// UndoBit applies the rollback of an IDXBIT undo record (format §13.3,
// §15.5): it clears the bit the record names in LABEL_INDEX or
// RELTYPE_INDEX, logging the leaf change through lg — the CLR logger of the
// rollback, whose WAL credits are taken after the stripe and before any
// latch ([undo.CreditTaker]) — and
// reports whether the bit was set. A bit already clear changes nothing (a
// repeated rollback after a crash), and so does a no-flip record (an add
// over a set bit), which purge of the rolled-back transaction re-checks
// instead ([Purger], rmp #3739). It takes the stripe of the record's id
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
	noFlip, err := checkBitKey(w0, w1, rec.Bit)
	if err != nil || noFlip {
		return false, err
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

// checkBitKey checks the key words and bit of an IDXBIT undo record against
// the token-index layout and reports whether it is a no-flip record.
func checkBitKey(w0, w1 uint64, bit uint8) (noFlip bool, err error) {
	switch {
	case bit > 63 || w1 > math.MaxUint64>>6:
	case w0&math.MaxUint32 == 0:
		return false, nil
	case w0&math.MaxUint32 == noFlipBitMark:
		return true, nil
	}
	return false, corrupt("IDXBIT undo record key out of the token-index layout")
}

// treeGone reports whether err says that the tree of an index was dropped, and
// possibly released since: its entries are gone with it.
func treeGone(err error) bool {
	return errors.Is(err, btree.ErrTreeDropped) || errors.Is(err, btree.ErrTreeNotFound)
}

// UndoInsert applies the rollback of an IDXINS undo record (format §13.3,
// §15.5). No other version needs an entry that a writer of versions had to add: entries are
// there from the write of a version on, and a build, which adds them later, does not
// rely on one that may go ([Writer.Build]). An entry that a build added may be needed: a writer
// of the same value finds it and adds none. The build looks at each entity of a batch that was
// rolled back once more, when those writers have ended (graph/lpg/paged entryBatch, rmp #4160).
// So it deletes the entry the record names
// from its property-index tree, logging the leaf change through lg — the CLR logger of the rollback, whose
// WAL credits are taken after the stripe and before any latch
// ([undo.CreditTaker]) — and reports whether
// the entry was present. An absent entry, or a tree dropped since, changes
// nothing, and so does a no-flip record (an insert over an existing entry),
// which purge of the rolled-back transaction re-checks instead ([Purger],
// rmp #3739). It takes the stripe of the entry's entity when the index is
// registered.
func (x *Indexes) UndoInsert(ctx context.Context, rec *undo.Record, lg btree.Logger) (bool, error) {
	if rec == nil || rec.Kind != undo.KindIndexInsert {
		return false, ErrInvalidConfig
	}
	if len(rec.Key) < idBytes {
		return false, corrupt("IDXINS undo record key shorter than an entity id")
	}
	if isNoFlipKey(rec.Key) {
		return false, nil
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
		if treeGone(err) {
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
	if treeGone(err) {
		return false, nil
	}
	return found, err
}
