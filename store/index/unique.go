package index

// unique.go — the UNIQUE insert of the paged engine (sprint 382 task 3441;
// docs/storage-format-v1.md §12.6, §15.1; gap analysis §3.3 UNIQUE; decisions
// D9a, D10a, D21).
//
// # Equality
//
// A UNIQUE constraint compares values under openCypher equality, except that every NaN
// equals every NaN: an integer and a float that are the same number are equal (1 = 1.0,
// 0 = −0.0), so are two DateTime, or two Time, of one instant with different offsets or
// zones (rmp #4025), inside lists too, and −0.0 equals +0.0 in points. The §12.6
// encoding maps some equal values to one encoding (−0 normalised, one canonical NaN) and
// keeps the others apart; fold.go holds the form they share, which decides, and the
// search of the entries of all their encodings.
//
// No released version wrote this format with another rule. A development store from before
// rmp #4025 may hold two values of one instant with different offsets: the store check
// reports them, and a write of an equal value finds each of them and is refused.
//
// # Protocol
//
//  1. Holding no latch and no stripe, take the undo reservation and the WAL
//     credits of the IDXINS write (§15.1, 3390 C8).
//  2. Take the value stripe of the value's folded form, so the inserts of equal
//     values serialise, whatever their encodings. A stripe is a mutex taken while no page
//     latch is held; the lock order is value stripe, then entity stripe
//     (doc.go), and purge takes entity stripes only, so no cycle exists. The
//     value stripe is held across the candidates' record reads (page I/O),
//     never across a wait for another transaction.
//  3. Gather the candidates: the entries of every encoding of an equal value
//     (fold.go), and resolve each against its record (classify). A
//     committed holder, or the transaction's own other entity, is a
//     violation; an entity whose newest version is another transaction's
//     in-flight write that holds the value or replaces a committed version
//     that holds it is a blocker. A blocker that is committing
//     (mvcc.CommitStatus.Committing: its owner asked to commit and runs no
//     caller code) is waited for with the value stripe released
//     (mvcc.Claimant.AwaitCommitting), and the value is resolved again: a
//     blocker that committed is then a violation, one that rolled back frees
//     the value (D651; Neo4j's second writer of a value waits on the
//     index-entry lock and then fails with ConstraintValidationFailed). Any
//     other blocker — or a wait that would close a cycle of committers, or
//     that reaches its bound — dooms the transaction with a *mvcc.Conflict
//     (mvcc.Claimant.Doom), and the engine waits it out
//     (mvcc.CommitStatus.MayWait, mvcc.WaitTable) and runs the attempt again,
//     holding nothing; anything else is dead and ignored (D9a).
//  4. Insert the entry with btree.Tree.InsertUnique under the entity stripe:
//     while it holds the leaf latch of the value's run (PostgreSQL REL_18_7
//     _bt_doinsert), the check admits only the entity's own entry and the
//     candidates resolved in step 3. An entry it did not resolve — inserted
//     by a writer that bypassed the value stripe — asks to wait
//     (btree.ErrUniqueWait): the insert releases everything and starts again
//     at step 2.
//
// The candidates are resolved at the present state, not at the writer's
// snapshot: a holder committed after the snapshot is a violation too, as it
// is for the current engine's value-sets, so two snapshot-isolated
// transactions can never both commit a value (write skew on a UNIQUE value is
// not permitted).

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// numEncBytes is the length of the encoding of an Int64 or a Float64: class
// byte and one word.
const numEncBytes = 9

// uqState is the classification of one candidate.
type uqState uint8

const (
	uqFree    uqState = iota // dead or holding another value: ignored
	uqHeld                   // a committed or own holder: a violation
	uqBlocked                // another transaction in flight decides it
)

// uniqueScratch is the goroutine-local memory of a UNIQUE insert or of a
// commit-time check: the recheck lookup, the record buffers, the encodings
// and the candidate lists. [Constraints] pools it.
//
// A uniqueScratch is owned by one goroutine at a time; it is not safe for
// concurrent use.
type uniqueScratch struct {
	lk    lookup
	nb    *record.NodeBuffer
	rb    *record.RelBuffer
	enc   []byte        // the full encoding of the inserted value
	fold  []byte        // the folded form of enc
	ofold []byte        // the folded form of a candidate's value
	next  []byte        // the key where a search goes on
	limit int           // the bytes of a key a search compares
	ch    []choicePoint // of enc
	och   []choicePoint // of a candidate's value
	cands []uint64      // candidate ids, sorted and unique
	ok    []uint64      // candidates resolved as dead, sorted
	self  uint64        // the inserting entity
	check btree.UniqueCheck
}

// newUniqueScratch returns a scratch whose check is bound once, so a UNIQUE
// insert allocates no closure.
func newUniqueScratch() *uniqueScratch {
	sc := new(uniqueScratch)
	sc.check = sc.verdict
	return sc
}

// nodeBuf returns the scratch's node buffer, allocating it on first use.
func (sc *uniqueScratch) nodeBuf() *record.NodeBuffer {
	if sc.nb == nil {
		sc.nb = new(record.NodeBuffer)
	}
	return sc.nb
}

// relBuf returns the scratch's relationship buffer, allocating it on first
// use.
func (sc *uniqueScratch) relBuf() *record.RelBuffer {
	if sc.rb == nil {
		sc.rb = new(record.RelBuffer)
	}
	return sc.rb
}

// verdict is the btree.UniqueCheck of step 4: the entity's own entry and the
// candidates resolved as dead pass; any other entry of the run asks to wait.
// It reads only the scratch: no latch, no I/O, no allocation.
func (sc *uniqueScratch) verdict(e btree.Entry) btree.UniqueVerdict {
	_, id, ok := splitEntryKey(e.Key, e.Flags)
	if !ok {
		return btree.UniqueWait // re-resolved, and reported as corruption by the scan
	}
	if id == sc.self {
		return btree.UniqueOK
	}
	if _, found := slices.BinarySearch(sc.ok, id); found {
		return btree.UniqueOK
	}
	return btree.UniqueWait
}

// getScratch takes a pooled scratch.
func (c *Constraints) getScratch() *uniqueScratch {
	sc, _ := c.scratch.Get().(*uniqueScratch)
	if sc == nil {
		sc = newUniqueScratch()
	}
	return sc
}

// putScratch returns sc to the pool, dropping the buffers that grew past
// maxRetainedBytes so a pooled scratch does not pin one huge value.
func (c *Constraints) putScratch(sc *uniqueScratch) {
	sc.lk.trim()
	for _, b := range []*[]byte{&sc.enc, &sc.fold, &sc.ofold, &sc.next} {
		if cap(*b) > maxRetainedBytes {
			*b = nil
		}
	}
	const maxIDs = maxRetainedBytes / 8
	if cap(sc.cands) > maxIDs {
		sc.cands = nil
	}
	if cap(sc.ok) > maxIDs {
		sc.ok = nil
	}
	for _, ch := range []*[]choicePoint{&sc.ch, &sc.och} {
		if cap(*ch) > maxRetainedBytes/40 {
			*ch = nil
		}
	}
	sc.self = 0
	c.scratch.Put(sc)
}

// InsertUnique adds the entry (v, id) to the backing index of UNIQUE
// constraint k as part of the transaction of w and cl, unless another entity
// holds a value equal to v (see the file comment). A null v is not
// constrained and writes nothing.
//
// The caller has written the record version of entity id that holds v (the
// write-before-index protocol, doc.go), so cl has its txid, and holds no
// page latch and no stripe. It returns nil when the entry is present
// afterwards; a *[ConstraintError] with ReasonDuplicate when a committed
// entity, or another entity of the same transaction, holds an equal value;
// the *mvcc.Conflict that dooms the transaction (cl.Doom, wrapping
// mvcc.ErrSerializationConflict) when another transaction in flight decides
// it and is not committing (a committing one is waited for first, then the
// value is resolved again) — the engine waits for it when
// mvcc.CommitStatus.MayWait(conflict.HeadTS) allows, and runs the attempt
// again; cl's error when the transaction is
// already doomed; an error wrapping ErrInvalidConfig for a constraint that is
// not UNIQUE or a transaction without a txid; an error wrapping
// record.ErrInvalidValue for a value the property store refuses; and the
// errors of the stores, the undo handle, the tree, the WAL and ctx.
//
// It waits for the value stripe, page I/O, undo space, WAL credits and a
// committing blocker (bounded by mvcc.DefaultWaitBudget), honouring ctx.
func (c *Constraints) InsertUnique(ctx context.Context, k *Constraint, w *Writer, cl *mvcc.Claimant, v value.PropertyValue, id uint64) error {
	if k == nil || k.Kind != ConstraintUnique || k.Index == nil || w == nil || cl == nil {
		return fmt.Errorf("%w: a UNIQUE insert needs a UNIQUE constraint, the writer and the claimant", ErrInvalidConfig)
	}
	if v.Kind() == 0 {
		return nil // null is not constrained by UNIQUE
	}
	if err := cl.Err(); err != nil {
		return err
	}
	txID := cl.TxID()
	if txID == 0 {
		return fmt.Errorf("%w: a UNIQUE insert follows the transaction's record write, which binds its txid", ErrInvalidConfig)
	}
	sc := c.getScratch()
	defer c.putScratch(sc)
	enc, err := AppendKey(sc.enc[:0], v)
	sc.enc = enc
	if err != nil {
		return err
	}
	if sc.ch, err = appendChoices(sc.ch[:0], enc); err != nil {
		return err
	}
	sc.fold = appendFolded(sc.fold[:0], enc, sc.ch)
	key, flags := appendKeyForm(w.key[:0], enc)
	key = binary.BigEndian.AppendUint64(key, id)
	w.key = key
	if cap(w.key) > maxRetainedBytes {
		defer func() { w.key = nil }()
	}
	ins := uniqueInsert{k: k, w: w, sc: sc, v: v, key: key, flags: flags, id: id, lock: c.values[maphash.Bytes(c.seed, sc.fold)&c.vmask]}
	if err := w.begin(ctx, insertReserve(len(key))); err != nil {
		return err
	}
	defer w.end(c.x)
	me := mvcc.Snapshot{StartTS: mvcc.TxIDBase - 1, TxID: txID, CID: mvcc.AllOwnWrites}
	sc.self = id
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		head, err := c.tryInsertUnique(ctx, &ins, me)
		if head != 0 {
			// Blocked by another transaction in flight. One that is
			// committing (or has ended, or is rolling back since) is waited
			// for, holding no stripe, latch or credit, and the value
			// resolved again (D651); any other dooms.
			ended, err := cl.AwaitCommitting(ctx, head)
			if err != nil {
				return err
			}
			if ended {
				continue
			}
			return cl.Doom(mvcc.NewConflict(uniqueStore(k), head, cl.StartTS(), cl.TxID()))
		}
		switch {
		case err == nil:
			return nil
		case errors.Is(err, btree.ErrUniqueWait):
			// An entry no resolution covered: resolve again.
		default:
			return err
		}
	}
}

// NewestSeenAt reports whether the newest version of entity id is visible to snapshot s: what an insert
// found of it was there at s then. A version whose transaction is in flight is not.
func (c *Constraints) NewestSeenAt(ctx context.Context, e Entity, id uint64, s mvcc.Snapshot) (bool, error) {
	h, err := c.x.header(ctx, e, id)
	if err != nil {
		return false, err
	}
	ts := h.Stamp
	if h.Uncommitted() {
		var st mvcc.TxStatus
		switch st, ts = c.x.status.Resolve(h.Stamp); st {
		case mvcc.StatusCommitted, mvcc.StatusAbsent: // absent: committed before every snapshot, ts says so
		case mvcc.StatusInvalid:
			return false, corrupt("version stamped by a txid never minted")
		default:
			return false, nil
		}
	}
	return ts <= s.StartTS, nil
}

// uniqueInsert is one insert of [Constraints.InsertUnique]: the entry key of v
// for entity id and the value stripe it is decided under.
type uniqueInsert struct {
	k     *Constraint
	w     *Writer
	sc    *uniqueScratch
	lock  valueLock
	key   []byte
	v     value.PropertyValue
	id    uint64
	flags btree.EntryFlags
}

// valueLock is the lock of one value stripe: a channel with one place, so that a wait for it
// ends with its context. The holder reads records, which may take long.
type valueLock chan struct{}

// acquire takes l, or returns ctx's error.
func (l valueLock) acquire(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	default:
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l valueLock) release() { <-l }

// tryInsertUnique resolves the value of in and, when nothing holds it, inserts
// its entry, all under the value stripe. head is the stamp of a transaction in
// flight that blocks the insert (then nothing was inserted and err is nil). It
// returns btree.ErrUniqueWait when an entry no resolution covered was met. The
// stripes and the credits are given back on every return, a panic included: the
// host's code runs under them, through ctx (rmp #3969).
func (c *Constraints) tryInsertUnique(ctx context.Context, in *uniqueInsert, me mvcc.Snapshot) (head uint64, err error) {
	p, w := in.k.Index, in.w
	if err := in.lock.acquire(ctx); err != nil {
		return 0, err
	}
	defer in.lock.release()
	head, err = c.resolve(ctx, in.k, in.sc, me, in.v, in.id)
	if err != nil || head != 0 {
		return head, err
	}
	emu := c.x.lockEntity(p.def.Entity, in.id)
	defer emu.Unlock()
	if err := w.takeCredits(ctx, c.x); err != nil {
		return 0, err
	}
	// A retry waits for the value stripe again: hold no credits there.
	defer c.x.wal.ReleaseCredits(&w.credits)
	w.log = writeLog{tx: w.Tx, credits: &w.credits, treeID: p.def.TreeID, cid: w.CID, kind: writeInsert, key: in.key}
	err = p.tree.InsertUnique(ctx, btree.Entry{Key: in.key, Flags: in.flags}, len(in.key)-idBytes, in.sc.check, &w.log)
	w.log.AbandonFill()
	if errors.Is(err, btree.ErrKeyExists) {
		// The entry is present: log the no-flip IDXINS record under the
		// stripes and credits (Insert, rmp #3739).
		err = w.present(ctx, p, in.id, in.key)
	}
	return 0, err
}

// uniqueStore is the conflict store a UNIQUE refusal on k is attributed to.
func uniqueStore(k *Constraint) string {
	if k.Entity == EntityRel {
		return mvcc.StoreAdjacency
	}
	return mvcc.StoreNodeConstraint
}

// resolve gathers the candidates of sc.enc in k's index and classifies each
// at the present state seen by me: it returns the violation of a holder, the
// mapped stamp of the first blocker (head, non-zero; the caller waits for it
// or dooms), or zero and nil with sc.ok holding the dead candidates.
func (c *Constraints) resolve(ctx context.Context, k *Constraint, sc *uniqueScratch, me mvcc.Snapshot, v value.PropertyValue, id uint64) (head uint64, err error) {
	if err := c.gather(ctx, k.Index, sc); err != nil {
		return 0, err
	}
	sc.ok = sc.ok[:0]
	blocked := false
	for _, cand := range sc.cands {
		if cand == id {
			continue
		}
		st, ts, err := c.classify(ctx, k, sc, cand, me)
		if err != nil {
			return 0, err
		}
		switch st {
		case uqHeld:
			return 0, &ConstraintError{Constraint: k, Value: v, EntityID: id, Holder: cand, Reason: ReasonDuplicate}
		case uqBlocked:
			if !blocked {
				blocked, head = true, ts
			}
		default:
			sc.ok = append(sc.ok, cand)
		}
	}
	return head, nil
}

// classify resolves candidate id of k at the present state: its newest
// version's stamp decides whose word is final.
//
//   - own or committed newest version: the version me sees is that version;
//     it holding the value is a violation (uqHeld);
//   - another transaction in flight, or a version being rolled back: the
//     outcome depends on that transaction, so the candidate blocks when the
//     in-flight version holds the value or the newest committed version
//     (the one me sees) holds it (uqBlocked, with the mapped stamp);
//   - anything else is dead (uqFree).
//
// The in-flight version's label list, property block and value may lie in
// overflow chains, which the rollback of its transaction frees. A failed read
// is therefore the candidate's corruption only while its newest version is the
// one that was read; otherwise classify starts again (rmp #3946). Each new
// start follows a step of a rollback or another write of the candidate.
//
// The rollback of a write that changed a version in place frees the chains of
// that write while the newest version still names them. A failed read of a
// version that is being rolled back is therefore no corruption either: the
// candidate blocks until the rollback has ended (rmp #4076).
func (c *Constraints) classify(ctx context.Context, k *Constraint, sc *uniqueScratch, id uint64, me mvcc.Snapshot) (uqState, uint64, error) {
	for {
		st, ts, h, err := c.classifyOnce(ctx, k, sc, id, me)
		if err == nil || !h.Uncommitted() {
			return st, ts, err
		}
		now, herr := c.x.header(ctx, k.Entity, id)
		if herr != nil {
			return uqFree, 0, herr
		}
		if now != h {
			continue
		}
		switch st, _ := c.status.Resolve(h.Stamp); st {
		case mvcc.StatusAborting:
			ts, _, serr := c.stamp(h, me)
			return uqBlocked, ts, serr
		case mvcc.StatusAborted: // ended since: the newest version is another one
		default:
			return uqFree, 0, err
		}
	}
}

// classifyOnce is one attempt of [Constraints.classify]. It also returns the
// header of the newest version it read, zero when that read failed.
func (c *Constraints) classifyOnce(ctx context.Context, k *Constraint, sc *uniqueScratch, id uint64, me mvcc.Snapshot) (_ uqState, _ uint64, h record.Header, _ error) {
	x, l := c.x, &sc.lk
	var headHold, visHold bool
	if k.Entity == EntityRel {
		rec, err := x.rels.Read(ctx, id, sc.relBuf())
		if err != nil || !rec.InUse() {
			return uqFree, 0, h, err
		}
		h = rec.Slot.Header
		ts, other, err := c.stamp(h, me)
		if err != nil {
			return uqFree, 0, h, err
		}
		if other && ts != mvcc.AbortedTS && !rec.Deleted() {
			if headHold, err = c.relHolds(ctx, k, sc, rec); err != nil {
				return uqFree, 0, h, err
			}
		}
		ver, ok, err := x.vis.RelVersion(ctx, rec, me, &l.vb)
		if err != nil {
			return uqFree, 0, h, err
		}
		if ok {
			if visHold, err = c.relHolds(ctx, k, sc, ver); err != nil {
				return uqFree, 0, h, err
			}
		}
		return uqVerdict(other, headHold, visHold), ts, h, nil
	}
	rec, err := x.nodes.Read(ctx, id, sc.nodeBuf())
	if err != nil || !rec.InUse() {
		return uqFree, 0, h, err
	}
	h = rec.Slot.Header
	ts, other, err := c.stamp(h, me)
	if err != nil {
		return uqFree, 0, h, err
	}
	if other && ts != mvcc.AbortedTS && !h.Has(record.FlagDeleted) {
		body, err := rec.Parse(x.nodes.EntryBytes())
		if err != nil {
			return uqFree, 0, h, err
		}
		if headHold, err = c.nodeHolds(ctx, k, sc, &body, id); err != nil {
			return uqFree, 0, h, err
		}
	}
	// NodeVersion reads an older body into the visibility buffer's own node
	// buffer, never into rec's, which the head check above has finished with.
	view, ok, err := x.vis.NodeVersion(ctx, rec, me, &l.vb)
	if err != nil {
		return uqFree, 0, h, err
	}
	if ok {
		body, err := view.Parse(x.nodes.EntryBytes())
		if err != nil {
			return uqFree, 0, h, err
		}
		if visHold, err = c.nodeHolds(ctx, k, sc, &body, id); err != nil {
			return uqFree, 0, h, err
		}
	}
	return uqVerdict(other, headHold, visHold), ts, h, nil
}

// uqVerdict combines a candidate's evidence (see classify).
func uqVerdict(other, headHold, visHold bool) uqState {
	switch {
	case !other && visHold:
		return uqHeld
	case other && (headHold || visHold):
		return uqBlocked
	}
	return uqFree
}

// stamp maps header h's stamp for me and reports whether it is another
// transaction's in-flight or rolled-back write (other).
func (c *Constraints) stamp(h record.Header, me mvcc.Snapshot) (uint64, bool, error) {
	ts, err := c.status.StampTS(h.Stamp, me.TxID)
	if err != nil {
		return 0, false, fmt.Errorf("%w: %w", record.ErrCorrupt, err)
	}
	return ts, ts >= mvcc.TxIDBase && !me.Own(ts), nil
}

// nodeHolds reports whether body, a version of node id, carries k's label
// and holds a value equal to the inserted one (whatever its encoding).
func (c *Constraints) nodeHolds(ctx context.Context, k *Constraint, sc *uniqueScratch, body *record.NodeBody, id uint64) (bool, error) {
	x, l := c.x, &sc.lk
	labels := body.Labels()
	has, err := nodeHasLabel(ctx, x.chains, &labels, id, k.Token, &l.chain)
	if err != nil || !has {
		return false, err
	}
	block, err := nodePropBlock(ctx, x.chains, body, id, &l.props)
	if err != nil {
		return false, err
	}
	found, err := propEnc(ctx, x.chains, block, id, k.PropKey, &l.val, &l.enc)
	if err != nil || !found {
		return false, err
	}
	return sc.folds(l.enc)
}

// relHolds reports whether rec, a version of a relationship, has k's type and
// holds a value equal to the inserted one.
func (c *Constraints) relHolds(ctx context.Context, k *Constraint, sc *uniqueScratch, rec *record.RelRecord) (bool, error) {
	if rec.Slot.Type != k.Token {
		return false, nil
	}
	x, l := c.x, &sc.lk
	block, err := relPropBlock(ctx, x.chains, rec, &l.props)
	if err != nil {
		return false, err
	}
	found, err := propEnc(ctx, x.chains, block, rec.ID, k.PropKey, &l.val, &l.enc)
	if err != nil || !found {
		return false, err
	}
	return sc.folds(l.enc)
}

// folds reports whether enc, a full encoding, is that of a value equal to the inserted
// one: whether they fold to the same bytes.
func (sc *uniqueScratch) folds(enc []byte) (bool, error) {
	ch, err := appendChoices(sc.och[:0], enc)
	sc.och = ch
	if err != nil {
		return false, err
	}
	sc.ofold = appendFolded(sc.ofold[:0], enc, ch)
	return bytes.Equal(sc.ofold, sc.fold), nil
}
