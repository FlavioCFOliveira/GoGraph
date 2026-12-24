package index

// unique.go — the UNIQUE insert of the paged engine (sprint 382 task 3441;
// docs/storage-format-v1.md §12.6, §15.1; gap analysis §3.3 UNIQUE; decisions
// D9a, D10a, D21).
//
// # Equality
//
// A UNIQUE constraint compares values under openCypher equality, exactly as
// the current engine's value-sets do (cypher/exec/constraints.go,
// propertyValueToString): an integer and a float that are the same number are
// equal (1 = 1.0, 0 = −0.0), inside lists too; every NaN equals every NaN;
// −0.0 equals +0.0 in points. The §12.6 encoding already maps equal values of
// one kind to one encoding (−0 normalised, one canonical NaN) but keeps
// Int64 and Float64 in separate classes, so the entries a value collides with
// are those of its **twins**: the encodings obtained by replacing any of its
// numbers that has an exact counterpart in the other numeric class (top
// level, or a list element) by that counterpart, which has the same length.
//
// # Protocol
//
//  1. Holding no latch and no stripe, take the undo reservation and the WAL
//     credits of the IDXINS write (§15.1, 3390 C8).
//  2. Take the value stripe of the value's folded encoding (every number that
//     has a twin written in its Int64 form), so the inserts of equal values —
//     twins included — serialise. A stripe is a mutex taken while no page
//     latch is held; the lock order is value stripe, then entity stripe
//     (doc.go), and purge takes entity stripes only, so no cycle exists. The
//     value stripe is held across the candidates' record reads (page I/O),
//     never across a wait for another transaction.
//  3. Gather the candidates: every entry whose key is a twin of the value
//     (the DFS below), and resolve each against its record (classify). A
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
//
// # Candidates (D9a)
//
// The DFS walks the twins in key order. At each number with a twin it tries
// both encodings and descends only when some entry starts with the prefix
// built so far, so it visits at most (twins × candidates) prefixes and never
// the 2^twins variants of a list nobody else holds. An oversize value (D21)
// keeps only the first PrefixBytes of its encoding in the key: twins past
// them do not change the key, and every oversize entry of each prefix is a
// candidate, confirmed on the full value read from its record.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// numEncBytes is the length of the encoding of an Int64 or a Float64: class
// byte and one word.
const numEncBytes = 9

// uqTwin is one number of a value's encoding that has an exact counterpart in
// the other numeric class: its offset in the encoding and the counterpart's
// encoding.
type uqTwin struct {
	off int
	alt [numEncBytes]byte
}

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
	lk     lookup
	nb     *record.NodeBuffer
	rb     *record.RelBuffer
	enc    []byte   // the full encoding of the inserted value
	fold   []byte   // the folded encoding (value stripe hash)
	elem   []byte   // one list element's encoding
	pre    []byte   // the DFS prefix
	succ   []byte   // a prefix successor
	tw     []uqTwin // the twins of enc
	choice []uint8  // the DFS choice per twin
	cands  []uint64 // candidate ids, sorted and unique
	ok     []uint64 // candidates resolved as dead, sorted
	self   uint64   // the inserting entity
	check  btree.UniqueCheck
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
	for _, b := range []*[]byte{&sc.enc, &sc.fold, &sc.elem, &sc.pre, &sc.succ} {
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
	if cap(sc.tw) > maxRetainedBytes/numEncBytes {
		sc.tw = nil
	}
	if cap(sc.choice) > maxRetainedBytes {
		sc.choice = nil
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
	if sc.tw, err = appendTwins(sc.tw[:0], v, enc, &sc.elem); err != nil {
		return err
	}
	key, flags := appendKeyForm(w.key[:0], enc)
	key = binary.BigEndian.AppendUint64(key, id)
	w.key = key
	if cap(w.key) > maxRetainedBytes {
		defer func() { w.key = nil }()
	}
	ins := uniqueInsert{k: k, w: w, sc: sc, v: v, key: key, flags: flags, id: id, vmu: &c.values[c.valueHash(sc)&c.vmask].mu}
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

// uniqueInsert is one insert of [Constraints.InsertUnique]: the entry key of v
// for entity id and the value stripe it is decided under.
type uniqueInsert struct {
	k     *Constraint
	w     *Writer
	sc    *uniqueScratch
	vmu   *sync.Mutex
	key   []byte
	v     value.PropertyValue
	id    uint64
	flags btree.EntryFlags
}

// tryInsertUnique resolves the value of in and, when nothing holds it, inserts
// its entry, all under the value stripe. head is the stamp of a transaction in
// flight that blocks the insert (then nothing was inserted and err is nil). It
// returns btree.ErrUniqueWait when an entry no resolution covered was met. The
// stripes and the credits are given back on every return, a panic included: the
// host's code runs under them, through ctx (rmp #3969).
func (c *Constraints) tryInsertUnique(ctx context.Context, in *uniqueInsert, me mvcc.Snapshot) (head uint64, err error) {
	p, w := in.k.Index, in.w
	in.vmu.Lock()
	defer in.vmu.Unlock()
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
		err = w.logNoFlipInsert(ctx, p.def.TreeID, in.key)
	}
	return 0, err
}

// valueHash returns the value-stripe hash of sc.enc: the hash of its folded
// encoding, in which every number that has a twin is written in its Int64
// form, so equal values (twins included) share a stripe.
func (c *Constraints) valueHash(sc *uniqueScratch) uint64 {
	sc.fold = append(sc.fold[:0], sc.enc...)
	for i := range sc.tw {
		t := &sc.tw[i]
		if sc.fold[t.off] == classFloat {
			copy(sc.fold[t.off:], t.alt[:])
		}
	}
	return maphash.Bytes(c.seed, sc.fold)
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
		if now == h {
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
// and holds a value equal to the inserted one (sc.enc, its twins included).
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
	return twinEqual(l.enc, sc.enc, sc.tw), nil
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
	return twinEqual(l.enc, sc.enc, sc.tw), nil
}

// twinEqual reports whether a, a full encoding, is enc or one of its twins:
// the same bytes except that each twin's number may be either encoding.
func twinEqual(a, enc []byte, tw []uqTwin) bool {
	if len(a) != len(enc) {
		return false
	}
	prev := 0
	for i := range tw {
		t := &tw[i]
		if !bytes.Equal(a[prev:t.off], enc[prev:t.off]) {
			return false
		}
		seg := a[t.off : t.off+numEncBytes]
		if !bytes.Equal(seg, enc[t.off:t.off+numEncBytes]) && !bytes.Equal(seg, t.alt[:]) {
			return false
		}
		prev = t.off + numEncBytes
	}
	return bytes.Equal(a[prev:], enc[prev:])
}

// numericTwin returns the encoding of the number in the other numeric class
// equal to v, when v is a number that has one: an integer exactly
// representable as a float, or a float that is an integer in the int64 range
// (−0.0 included). NaN and infinities have none.
func numericTwin(v value.PropertyValue) ([numEncBytes]byte, bool) {
	var alt [numEncBytes]byte
	switch v.Kind() {
	case value.PropInt64:
		i, _ := v.Int64()
		f := float64(i)
		if f >= -twoTo63 && f < twoTo63 && int64(f) == i {
			alt[0] = classFloat
			binary.BigEndian.PutUint64(alt[1:], floatKey(f))
			return alt, true
		}
	case value.PropFloat64:
		f, _ := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < -twoTo63 || f >= twoTo63 {
			break
		}
		if i := int64(f); float64(i) == f {
			alt[0] = classInt
			binary.BigEndian.PutUint64(alt[1:], uint64(i)^signBit64) //nolint:gosec // G115: two's-complement reinterpretation by design (§12.6)
			return alt, true
		}
	}
	return alt, false
}

// appendTwins appends to dst the twins of enc, the full encoding of v, in
// ascending offset order: the number at offset 0 of a numeric v, or the
// numbers of a list that have a twin, located by encoding each element
// (§12.6: a list is its class byte, each element's encoding, then 0x00). An
// element layout that does not account for enc exactly is corruption of the
// encoder's invariant and fails stop.
func appendTwins(dst []uqTwin, v value.PropertyValue, enc []byte, elem *[]byte) ([]uqTwin, error) {
	switch v.Kind() {
	case value.PropInt64, value.PropFloat64:
		if alt, ok := numericTwin(v); ok {
			dst = append(dst, uqTwin{off: 0, alt: alt})
		}
		return dst, nil
	case value.PropList:
	default:
		return dst, nil
	}
	elems, _ := v.List()
	hasTwin := false
	for _, e := range elems {
		if _, ok := numericTwin(e); ok {
			hasTwin = true
			break
		}
	}
	if !hasTwin {
		return dst, nil
	}
	off := 1
	for _, e := range elems {
		n := numEncBytes
		if alt, ok := numericTwin(e); ok {
			dst = append(dst, uqTwin{off: off, alt: alt})
		} else if k := e.Kind(); k != value.PropInt64 && k != value.PropFloat64 {
			b, err := AppendKey((*elem)[:0], e)
			*elem = b
			if err != nil {
				return dst, err
			}
			n = len(b)
		}
		off += n
	}
	if off+1 != len(enc) || enc[off] != 0x00 {
		return dst, corrupt("list encoding does not match its elements' encodings")
	}
	return dst, nil
}

// gather fills sc.cands with the ids of the entries of p whose key is a twin
// of sc.enc (an inline value), or whose oversize key starts with a twin's
// first PrefixBytes (an oversize value), sorted and without duplicates.
func (c *Constraints) gather(ctx context.Context, p *PropIndex, sc *uniqueScratch) error {
	sc.cands = sc.cands[:0]
	enc := sc.enc
	oversize := len(enc) > MaxInlineValueBytes
	limit := len(enc)
	tw := sc.tw
	if oversize {
		limit = PrefixBytes
		n := 0
		for n < len(tw) && tw[n].off < PrefixBytes {
			n++
		}
		tw = tw[:n]
	}
	if len(tw) == 0 {
		if err := c.scanRun(ctx, p, sc, enc[:limit], len(enc), oversize); err != nil {
			return err
		}
	} else if err := c.walkTwins(ctx, p, sc, tw, limit, oversize); err != nil {
		return err
	}
	slices.Sort(sc.cands)
	sc.cands = slices.Compact(sc.cands)
	return nil
}

// walkTwins is the DFS over the twins tw of sc.enc (see the file comment),
// iterative so a long list cannot deepen the stack: level d holds the prefix
// up to tw[d]'s offset, tries the original encoding (choice 0) then the twin
// (choice 1), and descends only when an entry starts with the prefix up to
// the next twin. At the last level the variant — truncated to limit — is a
// run whose entries are candidates.
func (c *Constraints) walkTwins(ctx context.Context, p *PropIndex, sc *uniqueScratch, tw []uqTwin, limit int, oversize bool) error {
	enc := sc.enc
	k := len(tw)
	sc.choice = slices.Grow(sc.choice[:0], k)[:k]
	clear(sc.choice)
	sc.pre = append(sc.pre[:0], enc[:tw[0].off]...)
	buf := sc.pre
	defer func() { sc.pre = buf[:0] }()
	for d := 0; d >= 0; {
		if sc.choice[d] == 2 {
			sc.choice[d] = 0
			d--
			if d >= 0 {
				sc.choice[d]++
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		t := &tw[d]
		buf = buf[:t.off]
		if sc.choice[d] == 0 {
			buf = append(buf, enc[t.off:t.off+numEncBytes]...)
		} else {
			buf = append(buf, t.alt[:]...)
		}
		end := limit
		if d+1 < k {
			end = tw[d+1].off
		}
		if t.off+numEncBytes < end {
			buf = append(buf, enc[t.off+numEncBytes:end]...)
		}
		if len(buf) > limit {
			buf = buf[:limit]
		}
		if d+1 == k {
			if err := c.scanRun(ctx, p, sc, buf, len(enc), oversize); err != nil {
				return err
			}
			sc.choice[d]++
			continue
		}
		has, err := c.probe(ctx, p, sc, buf)
		if err != nil {
			return err
		}
		if !has {
			sc.choice[d]++
			continue
		}
		d++
	}
	return nil
}

// probe reports whether some entry of p has a key starting with prefix.
func (c *Constraints) probe(ctx context.Context, p *PropIndex, sc *uniqueScratch, prefix []byte) (bool, error) {
	hi, ok := prefixSuccessor(sc.succ[:0], prefix)
	sc.succ = hi
	if !ok {
		hi = nil
	}
	cur := p.tree.Seek(ctx, prefix, hi)
	has := cur.Next()
	err := cur.Err()
	cur.Close()
	return has, err
}

// scanRun appends to sc.cands the ids of the entries of p whose key starts
// with prefix: inline entries whose value part is exactly encLen bytes (the
// prefix is then the whole encoding, which no other encoding extends), or,
// for an oversize value, oversize entries.
func (c *Constraints) scanRun(ctx context.Context, p *PropIndex, sc *uniqueScratch, prefix []byte, encLen int, oversize bool) error {
	hi, ok := prefixSuccessor(sc.succ[:0], prefix)
	sc.succ = hi
	if !ok {
		hi = nil
	}
	cur := p.tree.Seek(ctx, prefix, hi)
	defer cur.Close()
	for cur.Next() {
		f := cur.Flags()
		part, id, ok := splitEntryKey(cur.Key(), f)
		if !ok {
			return corrupt("property-index entry key of the wrong shape")
		}
		if over := f&btree.FlagOversize != 0; over != oversize || (!over && len(part) != encLen) {
			continue
		}
		sc.cands = append(sc.cands, id)
	}
	return cur.Err()
}
