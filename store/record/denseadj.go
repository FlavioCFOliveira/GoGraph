package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Adjacency writes over the inline block and the dense tree (§8.5, §8.6,
// §12.10, §13.3).

const (
	// denseRecordCredits is the WAL credit of one dense WRITE record (leaf
	// page and undo tail), taken holding no latch (§15.1, 3390 C8).
	denseRecordCredits = wal.MaxWriteRecordBytes + wal.PagedHeaderSize
	// denseCreateAttempts bounds the sub-tree creations an insert retries
	// when purge drops an empty sub-tree under it.
	denseCreateAttempts = 3
	// adjWriteAttempts bounds the restarts of an adjacency write whose type
	// became dense between the placement read and the node write.
	adjWriteAttempts = 4
	// maxMovedEntries bounds the inline entries one node write moves dense:
	// every entry of a body of MaxNodeBodyBytes.
	maxMovedEntries = MaxNodeBodyBytes / InlineEntryBytes
)

// errBecameDense reports a node write whose plan found the type dense in the
// version it would replace; the adjacency write starts again.
var errBecameDense = errors.New("record: relationship type became dense")

// errAdjAbsent abandons a node write whose entry is not in the inline block.
var errAdjAbsent = errors.New("record: inline adjacency entry absent")

// NodeClaim is the caller's claim and conflict check of a node record write
// (task 3426, first-updater-wins): it rules on the version the write would
// replace and returns an error to abandon the write, which the adjacency
// write returns unchanged. It runs inside a [NodePlan], holding no latch, and
// may run more than once per write; [NodeStore.Write] guarantees that the
// version it saw is the one replaced.
type NodeClaim func(cur *NodeRecord) error

// DegreeDeltas receives the changes of the dense degree counters
// DEGREE(node, type, dir) of the count store (§12.7; task 3442), recorded in
// the transaction's delta log and carried by its COMMIT record. Counters
// exist only for dense groups: a dense insert adds 1, a dense delete stamp
// subtracts 1, a sparse → dense move adds each direction's entry count. A
// rollback discards the transaction's deltas.
//
// Implementations are owned by one transaction and are not required to be
// safe for concurrent use.
type DegreeDeltas interface {
	AddDegree(node uint64, relType uint32, d Dir, delta int64)
}

// denseMove is one inline entry a node write moves to the dense tree.
type denseMove struct {
	e AdjEntry
	t uint32
	d Dir
}

// denseLog is the [btree.Logger] and [btree.ValueFiller] of a dense entry
// write: under the sub-tree leaf's exclusive latch it prepares the UPDATE undo
// record (latching the undo tail after the leaf, §15.1; sprint 382 DECISION
// 543) and stores the entry version's header naming it; then it logs the leaf
// change and the undo record in one WRITE record.
type denseLog struct {
	tx       *undo.Tx
	credits  *wal.Credits
	update   undo.Update
	hdr      Header
	data     [1]pagecache.PageChange
	cid      uint32
	called   bool
	prepared bool
}

// FillValue implements [btree.ValueFiller]: value starts with the entry
// version's record header (§12.10 bytes 24–47), whose undo pointer it sets.
func (l *denseLog) FillValue(ctx context.Context, value []byte) error {
	if len(value) < RecordHeaderBytes {
		return fmt.Errorf("%w: dense value shorter than a record header", ErrInvalidNode)
	}
	ptr, err := l.tx.PrepareUpdate(ctx, &l.update)
	if err != nil {
		return err
	}
	l.prepared = true
	h := l.hdr
	h.UndoPtr = ptr
	hw := h.Words()
	binary.LittleEndian.PutUint64(value[0:], hw[0])
	binary.LittleEndian.PutUint64(value[8:], hw[1])
	binary.LittleEndian.PutUint64(value[16:], hw[2])
	return nil
}

// AbandonFill implements [btree.ValueFiller].
func (l *denseLog) AbandonFill() {
	if l.prepared && !l.called {
		l.tx.Cancel()
		l.prepared = false
	}
}

// HeldCredits implements [btree.CreditHolder]: a split before the leaf change
// yields the record's credits (FINDING 4652 on task 3436).
func (l *denseLog) HeldCredits() *wal.Credits { return l.credits }

// LogLeaf implements [btree.Logger].
func (l *denseLog) LogLeaf(c pagecache.PageChange) error {
	l.called = true
	l.data[0] = c
	_, err := l.tx.LogWrite(l.credits, l.data[:], l.cid)
	l.data[0] = pagecache.PageChange{}
	return err
}

// AdjWrite is the per-transaction working memory of the adjacency writes of
// [DenseStore]: the node write, the moved entries and
// the WAL credits. It is about 120 KiB; a transaction keeps one and reuses it.
//
// An AdjWrite is owned by the goroutine of its transaction; it is not safe for
// concurrent use.
type AdjWrite struct {
	// Tx is the writing transaction's undo side.
	Tx *undo.Tx
	// Claim is the claim check of node record writes; required.
	Claim NodeClaim
	// Degrees receives the dense degree counter changes; required.
	Degrees DegreeDeltas
	// StartTS is the snapshot the transaction reads at, the one Claim rules against.
	StartTS uint64
	// CID is the write sequence of this write inside the transaction; every
	// record of one adjacency write carries it.
	CID uint32
	// Seen is what the transaction has learnt about the nodes it writes to; nil keeps nothing.
	Seen *DenseSeen
	// Bufs lends the buffer a walk of the versions of a node needs; nil allocates one.
	Bufs VisBuffers

	node       NodeWrite
	placed     versionID // see denseHere
	credits    wal.Credits
	log        denseLog
	adjAlt     []byte
	labels     []uint32
	dense      []uint32
	moved      []denseMove
	movedTypes []uint32
	key        [DenseKeyBytes]byte
	val        [DenseValueBytesWeighted]byte
	img        [8]byte
	blockStamp uint64
	newInline  bool
}

// snapshot returns the snapshot of the transaction, with every write of its own.
func (w *AdjWrite) snapshot() mvcc.Snapshot {
	return mvcc.Snapshot{StartTS: w.StartTS, TxID: w.Tx.TxID(), CID: mvcc.AllOwnWrites}
}

// check validates the caller-set fields.
func (w *AdjWrite) check() error {
	if w == nil || w.Tx == nil || w.Claim == nil || w.Degrees == nil {
		return fmt.Errorf("%w: an adjacency write needs the transaction's undo handle, claim check and degree deltas", ErrInvalidConfig)
	}
	w.node.Tx, w.node.CID = w.Tx, w.CID
	return nil
}

// conflict returns the serialization conflict of node when no single
// version blocks the write: the adjacency kept changing form under the
// writer's retries.
func conflict(node uint64) error {
	return fmt.Errorf("%w: node %d", mvcc.ErrSerializationConflict, node)
}

// blockedBy returns the serialization conflict of w's transaction on node
// whose write is refused by the version stamped stamp — another transaction's
// txid while it is in flight. The [*mvcc.Conflict] names that writer
// (HeadTS), so the engine's write loop can wait it out and re-run
// (mvcc.CommitStatus.MayWait; task 3498). Its StartTS is 0: the record layer
// does not know the writer's snapshot.
func blockedBy(w *AdjWrite, node, stamp uint64) error {
	return fmt.Errorf("%w: node %d", mvcc.NewConflict(mvcc.StoreAdjacency, stamp, 0, w.Tx.TxID()), node)
}

// settled reports whether a version stamped stamp is committed or the
// writer's own (own): a commit timestamp, a txid resolving COMMITTED or
// absent, or own. A txid never minted is corruption.
func (s *DenseStore) settled(stamp, own uint64) (bool, error) {
	if stamp < mvcc.TxIDBase || stamp == own {
		return true, nil
	}
	switch st, _ := s.status.Resolve(stamp); st {
	case mvcc.StatusCommitted, mvcc.StatusAbsent:
		return true, nil
	case mvcc.StatusInvalid:
		return false, corrupt("version stamped by a txid never minted")
	}
	return false, nil
}

// copyStamp returns the stamp the entries copied from an inline block stamped
// stamp take: a commit timestamp as is, the writer's own txid as is, a
// committed txid resolved to its commit timestamp (its commit-status slot may
// be recycled once purge passes it, and nothing would rewrite the copies), an
// absent one to FrozenTS. A version of another in-flight writer is a
// conflict.
func (s *DenseStore) copyStamp(node, stamp, own uint64) (uint64, error) {
	if stamp < mvcc.TxIDBase || stamp == own {
		return stamp, nil
	}
	switch st, ts := s.status.Resolve(stamp); st {
	case mvcc.StatusCommitted:
		return ts, nil
	case mvcc.StatusAbsent:
		return mvcc.FrozenTS, nil
	case mvcc.StatusInvalid:
		return 0, corrupt("version stamped by a txid never minted")
	}
	return 0, fmt.Errorf("%w: node %d", mvcc.NewConflict(mvcc.StoreAdjacency, stamp, 0, own), node)
}

// VisBuffers lends version buffers for one walk each. Return takes back what Lend gave. It
// is safe for concurrent use.
type VisBuffers interface {
	Lend() (b *VisBuffer, charged bool)
	Return(b *VisBuffer, charged bool)
}

// DenseSeen is what one transaction has learnt about the dense types it wrote to: for a type
// at a node, the node version down from which the walk of [DenseStore.denseHere] was good. A
// later write walks the versions above it only, so each is read once, however many
// relationships the transaction adds to a node that others keep changing. The zero value is
// empty.
//
// A DenseSeen belongs to its transaction, and is not safe for concurrent use.
type DenseSeen struct {
	// most is the largest number of entries at has held.
	most int
	at   map[denseSeenKey]versionID
}

type denseSeenKey struct {
	node uint64
	t    uint32
}

// versionID names one version of a node newer than the snapshot of the transaction that
// keeps it. The zero value names none.
//
// The undo pointer alone names a version that was committed: the horizon retains its undo
// record until the transaction ends. The undo page of a version that was in flight can be
// used again after its rollback, so its writer's stamp belongs to the name. Txids are never
// used again, and a transaction in flight takes no write back but by its rollback, so it
// never uses an undo pointer twice. Several writes of one statement can share a version and
// its pointer, but never a delete stamp, which has an undo record of its own
// ([NodeStore] merges none).
type versionID struct {
	ptr   undo.Ptr
	stamp uint64 // the raw stamp of a version in flight, 0 for a committed one
}

// is reports whether h is the header of the version v names. A version that was in flight
// and whose stamp was rewritten since is not recognised.
func (v versionID) is(h Header) bool {
	return !v.ptr.IsNull() && h.UndoPtr == v.ptr && (v.stamp == 0 || h.Stamp == v.stamp)
}

const (
	// maxDenseSeen bounds a [DenseSeen], some 150 KiB; past it the transaction forgets and walks again.
	maxDenseSeen = 2048
	// keptDenseSeen is the number of entries, some 4 KiB, up to which Reset keeps the memory.
	keptDenseSeen = 64
)

// Reset empties d for another transaction, and gives back what a large one has used.
func (d *DenseSeen) Reset() {
	if d.most > keptDenseSeen {
		d.at = nil
	}
	clear(d.at)
	d.most = 0
}

func (d *DenseSeen) get(node uint64, t uint32) versionID {
	if d == nil {
		return versionID{}
	}
	return d.at[denseSeenKey{node, t}]
}

func (d *DenseSeen) put(node uint64, t uint32, v versionID) {
	if d == nil || v.ptr.IsNull() {
		return
	}
	if d.at == nil {
		d.at = make(map[denseSeenKey]versionID)
	} else if len(d.at) >= maxDenseSeen {
		clear(d.at)
	}
	d.at[denseSeenKey{node, t}] = v
	d.most = max(d.most, len(d.at))
}

// denseHere reports whether type t of node is dense for w's transaction. It is when the newest
// version of the node, which rec and body are, lists it, the version the transaction's
// snapshot sees lists it too, and no version between the two is a delete stamp.
//
// Dense never reverts to sparse, so what the snapshot sees as dense stays dense under every
// later version, one in flight included. The other two are serialization conflicts, which a
// dense entry would not meet by itself because it claims no node (rmp #4033):
//
//   - A type that became dense after the snapshot. Every other commit to an inline group is
//     a conflict, through the claim of the node record. The transaction would not find its
//     write again: a reader takes the form of the adjacency from the version of its
//     snapshot, which is inline and has no such entry. It happens once in the life of a
//     type at a node.
//   - A node deleted after the snapshot and created again under its key, which keeps its id
//     and its dense types. The entry would belong to the new node.
//
// On a type that is dense at the snapshot, two writers of different relationships never
// conflict, whatever else changed the node record.
//
// The common cases, an inline type and a newest version the snapshot sees, are decided from
// what the caller has read. It leaves in w.placed the version down from which the walk was
// good, as in [DenseSeen], or none ([DenseStore.recheckNode]).
func (s *DenseStore) denseHere(ctx context.Context, w *AdjWrite, rec *NodeRecord, body *NodeBody, t uint32) (bool, error) {
	w.placed = versionID{}
	if !body.IsDenseType(t) {
		return false, nil
	}
	sees, err := s.vis.Sees(rec.Slot.Header, w.snapshot())
	if err != nil {
		return false, err
	}
	if !sees {
		good, from, err := s.unbroken(ctx, w, rec, t, w.Seen.get(rec.ID, t))
		if err != nil {
			return false, err
		}
		if !good {
			return false, refused(w, rec)
		}
		w.Seen.put(rec.ID, t, from)
		w.placed = from
	}
	return true, nil
}

// unbroken walks the versions of the node from its newest, rec, which the snapshot of w does
// not see, down to the one it sees, or to known, which an earlier walk found good. It
// reports whether none of them is a delete stamp and type t is dense in the version the
// snapshot sees, and returns the name of the newest one.
func (s *DenseStore) unbroken(ctx context.Context, w *AdjWrite, rec *NodeRecord, t uint32, known versionID) (good bool, from versionID, err error) {
	vb, charged := (*VisBuffer)(nil), false
	if w.Bufs != nil {
		vb, charged = w.Bufs.Lend()
		defer func() { w.Bufs.Return(vb, charged) }()
	} else {
		vb = new(VisBuffer)
	}
	var (
		deleted   bool
		statusErr error
	)
	node, exists, err := s.vis.nodeVersion(ctx, rec, w.snapshot(), vb, func(h Header) bool {
		if deleted = h.Has(FlagDeleted); deleted {
			return false
		}
		if from.ptr.IsNull() {
			var committed bool
			if committed, statusErr = s.settled(h.Stamp, w.Tx.TxID()); statusErr != nil {
				return false
			}
			if from = (versionID{ptr: h.UndoPtr}); !committed {
				from.stamp = h.Stamp
			}
		}
		return !known.is(h)
	})
	switch {
	case statusErr != nil:
		return false, versionID{}, statusErr
	case errors.Is(err, errVisited):
		return !deleted, from, nil
	case err != nil || !exists:
		return false, versionID{}, err
	}
	seen, err := node.Parse(s.nodes.EntryBytes())
	return err == nil && seen.IsDenseType(t), from, err
}

// refused returns the serialization conflict of w's transaction with the newest version of a
// node, rec, and dooms the transaction ([NodeClaim]).
func refused(w *AdjWrite, rec *NodeRecord) error {
	if err := w.Claim(rec); err != nil {
		return err
	}
	return conflict(rec.ID) // the claim has no snapshot, or the version was rolled back meanwhile
}

// placement reads node's newest version into w.node.cur, returns it for
// [NodeStore.WriteOver], and reports whether
// type t is dense for w's transaction ([DenseStore.denseHere]). forAdd
// refuses a node that is free or delete-stamped (a delete stamp of another
// transaction the snapshot does not see is a conflict).
func (s *DenseStore) placement(ctx context.Context, w *AdjWrite, node uint64, t uint32, forAdd bool) (rec *NodeRecord, dense bool, err error) {
	if rec, err = s.nodes.Read(ctx, node, &w.node.cur); err != nil {
		return nil, false, err
	}
	if !rec.InUse() {
		return nil, false, fmt.Errorf("%w: node %d does not exist", ErrInvalidNode, node)
	}
	if forAdd && rec.Slot.Header.Has(FlagDeleted) {
		// A delete in flight, or committed after the writer's snapshot, is a
		// write-write conflict on a node the snapshot sees; the claim refuses
		// it. Only a delete the claim accepts is a missing endpoint (3476
		// FINDING: CREATE of a relationship to a node a concurrent transaction
		// deleted and committed returned ErrInvalidNode).
		if err := w.Claim(rec); err != nil {
			return nil, false, err
		}
		return nil, false, fmt.Errorf("%w: node %d is deleted", ErrInvalidNode, node)
	}
	body, err := rec.Parse(s.nodes.EntryBytes())
	if err != nil {
		return nil, false, err
	}
	dense, err = s.denseHere(ctx, w, rec, &body, t)
	return rec, dense, err
}

// topUpCredits makes w hold the WAL credits of one dense WRITE record.
func (s *DenseStore) topUpCredits(ctx context.Context, w *AdjWrite) error {
	if need := denseRecordCredits - w.credits.Bytes(); need > 0 {
		return s.wal.AcquireCredits(ctx, &w.credits, need)
	}
	return nil
}

// encodeValue builds the value of a dense entry version in w.val.
func (s *DenseStore) encodeValue(w *AdjWrite, h Header, weight uint64) []byte {
	hw := h.Words()
	binary.LittleEndian.PutUint64(w.val[0:], hw[0])
	binary.LittleEndian.PutUint64(w.val[8:], hw[1])
	binary.LittleEndian.PutUint64(w.val[16:], hw[2])
	if s.weightCopy {
		binary.LittleEndian.PutUint64(w.val[RecordHeaderBytes:], weight)
	}
	return w.val[:denseValueBytes(s.weightCopy)]
}

// insertEntry inserts the entry (k, weight) into node's sub-tree as a version
// stamped stamp that created it (INSERTED), with its UPDATE undo record
// (FlagInserted, no image), as one WRITE record. A missing sub-tree is created
// first (a redo-only SMO). An existing key is [ErrDuplicateEntry].
//
// The UPDATE record is prepared by the leaf's [btree.ValueFiller] while the
// tree holds the leaf's exclusive latch, so the transaction's undo tail is
// latched after the leaf (§15.1; sprint 382 DECISION 543), and the entry's
// header carries the record's pointer.
func (s *DenseStore) insertEntry(ctx context.Context, w *AdjWrite, node uint64, k DenseKey, stamp, weight uint64) error {
	if weight != 0 && !s.weightCopy {
		return fmt.Errorf("%w: weight on a store without weight copies", ErrInvalidNode)
	}
	k.put(&w.key)
	tree := s.forest.Subtree(node)
	for attempt := 0; ; attempt++ {
		// w.credits may be held from an earlier record of this AddAdj: an
		// undo page link yields them (FINDING 4652 on task 3436).
		if err := w.Tx.ReserveHolding(ctx, undo.UpdateBytes(DenseKeyBytes, 0), &w.credits); err != nil {
			return err
		}
		if err := s.topUpCredits(ctx, w); err != nil {
			return err
		}
		h := Header{Stamp: stamp, CID: w.CID, Flags: FlagInUse | FlagInserted}
		w.log = denseLog{tx: w.Tx, credits: &w.credits, cid: w.CID, hdr: h, update: undo.Update{
			Key:        w.key[:],
			TargetID:   node,
			CID:        w.CID,
			TargetKind: undo.TargetDense,
			Flags:      undo.FlagInserted,
		}}
		err := tree.Insert(ctx, btree.Entry{Key: w.key[:], Value: s.encodeValue(w, h, weight)}, &w.log)
		w.log.AbandonFill()
		switch {
		case err == nil:
			return nil
		case errors.Is(err, btree.ErrKeyExists):
			return fmt.Errorf("%w: dense entry of node %d relationship %d", ErrDuplicateEntry, node, k.RelID)
		case errors.Is(err, btree.ErrTreeNotFound) && attempt < denseCreateAttempts:
			// The sub-tree create is an SMO that takes its own credits:
			// hold none meanwhile (FINDING 4652); the next attempt tops up.
			s.wal.ReleaseCredits(&w.credits)
			if cerr := s.createSubtree(ctx, node); cerr != nil {
				return cerr
			}
			continue
		}
		return err
	}
}

// createSubtree creates node's sub-tree unless it exists. The record is
// redo-only, so rollback does not undo it: purge drops a sub-tree that rollback
// left empty ([DensePurger]), and rollback itself one without a logged entry
// ([RollbackRouter]).
func (s *DenseStore) createSubtree(ctx context.Context, node uint64) error {
	switch err := s.forest.Create(ctx, node); {
	case errors.Is(err, btree.ErrTreeExists):
		return nil
	case err != nil:
		return err
	}
	if f := s.onCreateSubtree.Load(); f != nil {
		(*f)(node) // test seam (rmp #3967); nil in production
	}
	return nil
}

// denseUpdate is the change [DenseStore.updateEntry] makes.
type denseUpdate uint8

const (
	// denseDelete writes a delete stamp.
	denseDelete denseUpdate = iota
	// denseReweight replaces the weight copy.
	denseReweight
)

// updateEntry replaces the newest version of node's entry k by a delete stamp
// or a version with weight, with its UPDATE undo record (prevHeader and, with
// the weight copy, the old weight as before-image), as one WRITE record. It
// reports false when the entry is absent or already delete-stamped.
//
// The caller holds the claim of relationship k.RelID, which serialises every
// writer of the entry (an entry changes only when its relationship is deleted
// or reweighted); an entry whose newest version is another transaction's in
// flight is refused as a conflict.
func (s *DenseStore) updateEntry(ctx context.Context, w *AdjWrite, node uint64, k DenseKey, op denseUpdate, weight uint64) (bool, error) {
	cur, found, err := s.Get(ctx, node, k)
	if err != nil || !found {
		return false, err
	}
	own := w.Tx.TxID()
	ok, err := s.settled(cur.Header.Stamp, own)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, blockedBy(w, node, cur.Header.Stamp)
	}
	if cur.Deleted() {
		return false, nil
	}
	var image []byte
	if s.weightCopy {
		binary.LittleEndian.PutUint64(w.img[:], cur.Weight)
		image = w.img[:]
	}
	flags, uflags, nw := FlagInUse, undo.Flags(0), cur.Weight
	if op == denseDelete {
		flags |= FlagDeleted
		uflags = undo.FlagDelete | undo.FlagPurgeAction
	} else {
		nw = weight
	}
	k.put(&w.key)
	if err := w.Tx.ReserveHolding(ctx, undo.UpdateBytes(DenseKeyBytes, len(image)), &w.credits); err != nil {
		return false, err
	}
	if err := s.topUpCredits(ctx, w); err != nil {
		return false, err
	}
	h := Header{Stamp: own, CID: w.CID, Flags: flags}
	w.log = denseLog{tx: w.Tx, credits: &w.credits, cid: w.CID, hdr: h, update: undo.Update{
		Key:        w.key[:],
		Image:      image,
		PrevHeader: cur.Header.Words(),
		TargetID:   node,
		CID:        w.CID,
		TargetKind: undo.TargetDense,
		Flags:      uflags,
	}}
	tree := s.forest.Subtree(node)
	err = tree.Update(ctx, btree.Entry{Key: w.key[:], Value: s.encodeValue(w, h, nw)}, &w.log)
	w.log.AbandonFill()
	if errors.Is(err, btree.ErrKeyNotFound) || errors.Is(err, btree.ErrTreeNotFound) {
		return false, nil
	}
	return err == nil, err
}

// adjBufs returns the two adjacency scratch buffers a plan alternates
// between (a mutator's destination must not alias its source).
func (w *AdjWrite) adjBufs() [2][]byte {
	if w.adjAlt == nil {
		w.adjAlt = make([]byte, 0, MaxNodeBodyBytes)
	}
	return [2][]byte{w.node.AdjBuffer(), w.adjAlt[:0]}
}

// encodeBody re-encodes body with adjacency blk and the types in w.movedTypes
// added to the dense list (DENSE_ALL when the list would exceed
// [MaxDenseTypes]) into the node write's body buffer.
func (w *AdjWrite) encodeBody(body *NodeBody, blk AdjBlock) ([]byte, NodeDescriptor, error) {
	if w.labels == nil {
		w.labels = make([]uint32, 0, MaxInlineLabels)
		w.dense = make([]uint32, 0, 2*MaxDenseTypes)
	}
	spec := body.Spec(w.labels[:0], w.dense[:0])
	if spec.Labels != nil {
		w.labels = spec.Labels[:0]
	}
	if !spec.DenseAll {
		for _, mt := range w.movedTypes {
			spec.DenseTypes = insertSortedID(spec.DenseTypes, mt)
		}
		if len(spec.DenseTypes) > MaxDenseTypes {
			spec.DenseAll, spec.DenseTypes = true, nil
		}
	}
	if spec.DenseTypes != nil {
		w.dense = spec.DenseTypes[:0]
	}
	spec.Adjacency = blk
	return AppendNodeBody(w.node.BodyBuffer(), &spec)
}

// insertSortedID inserts v into the strictly ascending ids, keeping them
// strictly ascending (v absent).
func insertSortedID(ids []uint32, v uint32) []uint32 {
	i := len(ids)
	for i > 0 && ids[i-1] > v {
		i--
	}
	if i > 0 && ids[i-1] == v {
		return ids
	}
	ids = append(ids, 0)
	copy(ids[i+1:], ids[i:])
	ids[i] = v
	return ids
}

// moveGroup records the entries of group g of blk for the dense tree —
// skipping the entry being added (t, d, e) while it is pending inline, which
// then goes to the dense tree as a new entry — and builds in dst blk without
// the group.
func (w *AdjWrite) moveGroup(dst []byte, blk AdjBlock, g, t uint32, d Dir, e AdjEntry) (AdjBlock, error) {
	grp, ok := blk.Group(g)
	if !ok {
		return blk, corrupt("adjacency group to move is absent")
	}
	for gd := DirOut; gd <= DirIn; gd++ {
		for i := range grp.Len(gd) {
			ent := grp.Entry(gd, i)
			if w.newInline && g == t && gd == d && ent.Nbr == e.Nbr && ent.RelID == e.RelID {
				w.newInline = false
				continue
			}
			if len(w.moved) >= maxMovedEntries {
				return blk, corrupt("moved adjacency entries above the body capacity")
			}
			w.moved = append(w.moved, denseMove{e: ent, t: g, d: gd})
		}
	}
	w.movedTypes = append(w.movedTypes, g)
	nb, _, err := RemoveAdjGroup(dst, blk, g)
	return nb, err
}

// firstGroupType returns the type of the first group of a non-empty blk.
func firstGroupType(blk AdjBlock) uint32 {
	for g := range blk.Groups() {
		return g.Type()
	}
	return 0
}

// planAdd is the node plan of an inline insert of (t, d, e) into node cur:
// claim, insert into the group of t, move group t to the dense tree when it is
// full (§8.6 T(t)), move every group when the dense list overflows to
// DENSE_ALL, and move the largest groups while the body does not fit its
// record image (§8.6 page-fit guard).
func (s *DenseStore) planAdd(w *AdjWrite, cur *NodeRecord, next *NodeUpdate, t uint32, d Dir, e AdjEntry) error {
	w.moved, w.movedTypes, w.newInline = w.moved[:0], w.movedTypes[:0], false
	if !cur.InUse() {
		return fmt.Errorf("%w: node %d does not exist or is deleted", ErrInvalidNode, cur.ID)
	}
	// The claim rules first, the delete stamp included (see placement).
	if err := w.Claim(cur); err != nil {
		return err
	}
	if cur.Slot.Header.Has(FlagDeleted) {
		return fmt.Errorf("%w: node %d does not exist or is deleted", ErrInvalidNode, cur.ID)
	}
	body, err := cur.Parse(s.nodes.EntryBytes())
	if err != nil {
		return err
	}
	if body.IsDenseType(t) {
		return errBecameDense
	}
	stamp, err := s.copyStamp(cur.ID, cur.Slot.Header.Stamp, w.Tx.TxID())
	if err != nil {
		return err
	}
	w.blockStamp = stamp
	bufs, bi := w.adjBufs(), 0
	blk := body.Adjacency()
	nb, err := InsertAdjEntry(bufs[bi], blk, cur.ID, t, d, e)
	switch {
	case err == nil:
		blk, bi, w.newInline = nb, bi^1, true
	case errors.Is(err, ErrGroupFull):
		if blk, err = w.moveGroup(bufs[bi], blk, t, t, d, e); err != nil {
			return err
		}
		bi ^= 1
	default:
		return err
	}
	for range body.adj.groups + 1 {
		if !body.DenseAll() && body.DenseTypeCount()+len(w.movedTypes) > MaxDenseTypes {
			// The dense list overflows to DENSE_ALL, under which every type
			// is looked up dense: no group may stay inline.
			for blk.GroupCount() > 0 {
				if blk, err = w.moveGroup(bufs[bi], blk, firstGroupType(blk), t, d, e); err != nil {
					return err
				}
				bi ^= 1
			}
		}
		out, desc, err := w.encodeBody(&body, blk)
		if err == nil {
			next.Body, next.Desc = out, desc
			next.Flags = cur.Slot.Header.Flags & FlagHasDense
			if len(w.movedTypes) > 0 {
				next.Flags |= FlagHasDense
			}
			return nil
		}
		if !errors.Is(err, ErrBodyTooLarge) {
			return err
		}
		g, _, ok := blk.LargestGroup()
		if !ok {
			return err
		}
		if blk, err = w.moveGroup(bufs[bi], blk, g, t, d, e); err != nil {
			return err
		}
		bi ^= 1
	}
	return ErrBodyTooLarge
}

// AddAdj adds the adjacency entry (t, d, e) — relationship e.RelID of type t
// to neighbour e.Nbr in direction code d, with its weight copy — to node, for
// w's transaction. A self-loop is one LOOP entry whose nbr is node.
//
// When t is dense for the transaction (see below) the entry goes to node's
// sub-tree as an INSERTED version stamped with the txid, without claiming the
// node header, and DEGREE(node, t, d) is incremented. Otherwise it is one
// [NodeStore.Write] of node under w.Claim that inserts the entry into the
// inline group of t; when the group already holds T(t) entries, or the body
// would exceed its record image, the group of t (or the largest groups; every
// group when the dense list overflows to DENSE_ALL) moves to the dense tree in
// the same node write (§8.6): the node version lists the
// type dense and has FlagHasDense, then each moved entry is inserted into the
// sub-tree (created when absent) with the stamp of the block it left, resolved
// to a commit timestamp, and the new entry with the txid. Readers at earlier
// snapshots read the inline block from the node's undo before-image.
//
// t is dense for the transaction when the newest node version lists it and so does
// the version its snapshot sees; a type that became dense after the snapshot, or is
// dense only in another in-flight version, is a conflict
// ([mvcc.ErrSerializationConflict]), and so is a node deleted and created again after it.
//
// It fails with w.Claim's error unchanged, [ErrInvalidNode] for a free or
// deleted node or a bad entry, [ErrDuplicateEntry], a conflict, and the
// errors of the stores it writes. An error after the node write of a move is
// wrapped in [ErrAdjIncomplete]: the transaction must roll back.
func (s *DenseStore) AddAdj(ctx context.Context, w *AdjWrite, node uint64, t uint32, d Dir, e AdjEntry) error {
	if err := w.check(); err != nil {
		return err
	}
	if !d.Valid() || (d == DirLoop && e.Nbr != node) {
		return fmt.Errorf("%w: direction code %d to node %d", ErrInvalidNode, d, e.Nbr)
	}
	if e.Weight != 0 && !s.weightCopy {
		return fmt.Errorf("%w: weight on a store without weight copies", ErrInvalidNode)
	}
	defer s.wal.ReleaseCredits(&w.credits)
	for range adjWriteAttempts {
		rec, dense, err := s.placement(ctx, w, node, t, true)
		if err != nil {
			return err
		}
		k := DenseKey{Nbr: e.Nbr, RelID: e.RelID, Type: t, Dir: d}
		if dense {
			if err := s.insertEntry(ctx, w, node, k, w.Tx.TxID(), e.Weight); err != nil {
				return err
			}
			w.Degrees.AddDegree(node, t, d, 1)
			// The dense insert does not claim the node header: re-read it
			// after the entry is in, so a node delete and this insert are
			// write-then-check on both sides (3426 FINDING 4614).
			return s.recheckNode(ctx, w, node, t)
		}
		_, err = s.nodes.WriteOver(ctx, &w.node, node, rec, func(cur *NodeRecord, next *NodeUpdate) error {
			return s.planAdd(w, cur, next, t, d, e)
		})
		if errors.Is(err, errBecameDense) {
			continue
		}
		if err != nil {
			return err
		}
		if len(w.movedTypes) == 0 {
			return nil
		}
		if err := s.finishMove(ctx, w, node, k, e.Weight); err != nil {
			return fmt.Errorf("%w: node %d: %w", ErrAdjIncomplete, node, err)
		}
		return nil
	}
	return conflict(node)
}

// finishMove inserts the entries a node write moved dense (w.moved, stamped
// w.blockStamp) and, when it did not stay inline, the new entry k, then
// records the degree deltas.
func (s *DenseStore) finishMove(ctx context.Context, w *AdjWrite, node uint64, k DenseKey, weight uint64) error {
	s.wal.ReleaseCredits(&w.credits) // the create SMO takes its own (FINDING 4652)
	if err := s.createSubtree(ctx, node); err != nil {
		return err
	}
	for i := range w.moved {
		m := &w.moved[i]
		mk := DenseKey{Nbr: m.e.Nbr, RelID: m.e.RelID, Type: m.t, Dir: m.d}
		if err := s.insertEntry(ctx, w, node, mk, w.blockStamp, m.e.Weight); err != nil {
			return err
		}
	}
	if !w.newInline {
		if err := s.insertEntry(ctx, w, node, k, w.Tx.TxID(), weight); err != nil {
			return err
		}
	}
	// w.moved holds whole groups in (dir, nbr, relID) order: one delta per
	// (type, dir) run.
	for i := 0; i < len(w.moved); {
		j := i + 1
		for j < len(w.moved) && w.moved[j].t == w.moved[i].t && w.moved[j].d == w.moved[i].d {
			j++
		}
		w.Degrees.AddDegree(node, w.moved[i].t, w.moved[i].d, int64(j-i))
		i = j
	}
	if !w.newInline {
		w.Degrees.AddDegree(node, k.Type, k.Dir, 1)
		return s.recheckNode(ctx, w, node, k.Type)
	}
	return nil
}

// recheckNode re-reads node's newest version after a dense entry of type t of w's
// transaction was inserted (3426 FINDING 4614, NOTE 4615). A delete stamp of
// another transaction — in flight, or committed since the placement read saw
// the node live — is a conflict, also when the node was created again under it
// (rmp #4033): the transaction must roll back, and its
// entry with it. Paired with the node delete's check of the sub-tree made
// after its stamp is written (Claims.CheckDenseDelete), at least one of a
// racing delete and insert sees the other. A delete stamp of w's own
// transaction is [ErrInvalidNode].
func (s *DenseStore) recheckNode(ctx context.Context, w *AdjWrite, node uint64, t uint32) error {
	rec, err := s.nodes.Read(ctx, node, &w.node.cur)
	if err != nil {
		return err
	}
	h := rec.Slot.Header
	if !rec.InUse() {
		return corrupt("node freed under a dense entry of an in-flight insert")
	}
	sees, err := s.vis.Sees(h, w.snapshot())
	if err != nil {
		return err
	}
	if sees {
		if h.Has(FlagDeleted) {
			return fmt.Errorf("%w: node %d is deleted", ErrInvalidNode, node)
		}
		return nil
	}
	if !h.Has(FlagDeleted) {
		if w.placed.is(h) {
			return nil // as the placement read it
		}
		good, _, err := s.unbroken(ctx, w, rec, t, w.placed)
		if err != nil || good {
			return err
		}
	}
	return refused(w, rec)
}

// planInline is the node plan of a change of one inline entry: claim, then
// change builds the new adjacency block in dst from the current one and
// reports whether the entry exists.
func (s *DenseStore) planInline(w *AdjWrite, cur *NodeRecord, next *NodeUpdate, t uint32,
	change func(dst []byte, blk AdjBlock) (AdjBlock, bool, error),
) error {
	w.moved, w.movedTypes = w.moved[:0], w.movedTypes[:0]
	if !cur.InUse() {
		return fmt.Errorf("%w: node %d does not exist", ErrInvalidNode, cur.ID)
	}
	if err := w.Claim(cur); err != nil {
		return err
	}
	body, err := cur.Parse(s.nodes.EntryBytes())
	if err != nil {
		return err
	}
	if body.IsDenseType(t) {
		return errBecameDense
	}
	bufs := w.adjBufs()
	nb, found, err := change(bufs[0], body.Adjacency())
	if err != nil {
		return err
	}
	if !found {
		return errAdjAbsent
	}
	out, desc, err := w.encodeBody(&body, nb)
	if err != nil {
		return err
	}
	next.Body, next.Desc = out, desc
	next.Flags = cur.Slot.Header.Flags & (FlagDeleted | FlagHasDense)
	return nil
}

// RemoveAdj removes the adjacency entry (t, d, nbr, relID) of node for w's
// transaction and reports whether it existed: a delete stamp on the dense
// entry (DEGREE(node, t, d) decremented; purge removes it past the horizon),
// or a [NodeStore.Write] under w.Claim that removes it from the inline block.
// The caller holds the claim of relationship relID. Placement and errors are
// those of [DenseStore.AddAdj], except that a delete-stamped node is accepted.
func (s *DenseStore) RemoveAdj(ctx context.Context, w *AdjWrite, node uint64, t uint32, d Dir, nbr, relID uint64) (bool, error) {
	if err := w.check(); err != nil {
		return false, err
	}
	if !d.Valid() {
		return false, fmt.Errorf("%w: direction code %d", ErrInvalidNode, d)
	}
	defer s.wal.ReleaseCredits(&w.credits)
	k := DenseKey{Nbr: nbr, RelID: relID, Type: t, Dir: d}
	for range adjWriteAttempts {
		rec, dense, err := s.placement(ctx, w, node, t, false)
		if err != nil {
			return false, err
		}
		if dense {
			found, err := s.updateEntry(ctx, w, node, k, denseDelete, 0)
			if found && err == nil {
				w.Degrees.AddDegree(node, t, d, -1)
			}
			return found, err
		}
		_, err = s.nodes.WriteOver(ctx, &w.node, node, rec, func(cur *NodeRecord, next *NodeUpdate) error {
			return s.planInline(w, cur, next, t, func(dst []byte, blk AdjBlock) (AdjBlock, bool, error) {
				return RemoveAdjEntry(dst, blk, t, d, nbr, relID)
			})
		})
		switch {
		case errors.Is(err, errBecameDense):
			continue
		case errors.Is(err, errAdjAbsent):
			return false, nil
		case err != nil:
			return false, err
		}
		return true, nil
	}
	return false, conflict(node)
}

// UpdateAdjWeight replaces the weight copy of node's adjacency entry
// (t, d, nbr, relID) with weight for w's transaction (a weight change rewrites
// both endpoints' entries, §9.2) and reports whether the entry exists: a new
// version of the dense entry, or a [NodeStore.Write] under w.Claim of the
// inline block. It fails with [ErrInvalidNode] on a store without weight
// copies. The caller holds the claim of relationship relID. Placement and
// errors are those of [DenseStore.RemoveAdj].
func (s *DenseStore) UpdateAdjWeight(ctx context.Context, w *AdjWrite, node uint64, t uint32, d Dir, nbr, relID, weight uint64) (bool, error) {
	if err := w.check(); err != nil {
		return false, err
	}
	if !s.weightCopy {
		return false, fmt.Errorf("%w: weight on a store without weight copies", ErrInvalidNode)
	}
	if !d.Valid() {
		return false, fmt.Errorf("%w: direction code %d", ErrInvalidNode, d)
	}
	defer s.wal.ReleaseCredits(&w.credits)
	k := DenseKey{Nbr: nbr, RelID: relID, Type: t, Dir: d}
	for range adjWriteAttempts {
		rec, dense, err := s.placement(ctx, w, node, t, false)
		if err != nil {
			return false, err
		}
		if dense {
			return s.updateEntry(ctx, w, node, k, denseReweight, weight)
		}
		_, err = s.nodes.WriteOver(ctx, &w.node, node, rec, func(cur *NodeRecord, next *NodeUpdate) error {
			return s.planInline(w, cur, next, t, func(dst []byte, blk AdjBlock) (AdjBlock, bool, error) {
				return SetAdjWeight(dst, blk, t, d, nbr, relID, weight)
			})
		})
		switch {
		case errors.Is(err, errBecameDense):
			continue
		case errors.Is(err, errAdjAbsent):
			return false, nil
		case err != nil:
			return false, err
		}
		return true, nil
	}
	return false, conflict(node)
}

// Restore undoes the dense entry write recorded by rec, an UPDATE undo record
// of target kind DENSE read by rollback or recovery (§15.5): an entry the
// write created (FlagInserted) is deleted from the sub-tree, any other version
// is replaced by the one rec holds (prevHeader and the before-image weight).
// The leaf change is logged through lg, which the caller builds to log the CLR
// record (§14.5). The entry's newest version must be the one rec's write
// produced — its undo pointer is rec.Ptr, and for a non-inserted version its
// stamp is rec.TxID (an entry copied by a sparse → dense move keeps its
// block's stamp) — anything else is corruption. Restore never writes undo and
// never changes degree counters (rollback discards the transaction's deltas).
func (s *DenseStore) Restore(ctx context.Context, rec *undo.Record, lg btree.Logger) error {
	k, err := checkDenseUndo(rec)
	if err != nil {
		return err
	}
	node := rec.TargetID
	cur, found, err := s.Get(ctx, node, k)
	if err != nil {
		return err
	}
	if !found || cur.Header.UndoPtr != rec.Ptr {
		return corrupt("dense entry to restore is not the one its undo record produced")
	}
	tree := s.forest.Subtree(node)
	if rec.Flags&undo.FlagInserted != 0 {
		if !cur.Header.Has(FlagInserted) {
			return corrupt("dense entry to remove is not an inserted version")
		}
		if _, err := tree.Delete(ctx, rec.Key, lg); err != nil {
			return err
		}
		return nil
	}
	if cur.Header.Stamp != rec.TxID {
		return corrupt("dense entry to restore is stamped by another transaction")
	}
	prev, _, err := s.prevVersion(rec, k)
	if err != nil {
		return err
	}
	var key [DenseKeyBytes]byte
	k.put(&key)
	val := prev.AppendValue(make([]byte, 0, DenseValueBytesWeighted), s.weightCopy)
	return tree.Update(ctx, btree.Entry{Key: key[:], Value: val}, lg)
}
