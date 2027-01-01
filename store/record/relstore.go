package record

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// RelStoreConfig configures [NewRelStore]. Every field is required.
//
// A RelStoreConfig is a plain value; NewRelStore keeps the pointers.
type RelStoreConfig struct {
	// Pager makes rels.bin pages resident.
	Pager *pagecache.Pager
	// Frames is the frame table the pager latches.
	Frames *pagecache.FrameTable
	// Arena is the frame memory.
	Arena *pagecache.Arena
	// Logger dirties changed frames (BeginChange).
	Logger *pagecache.PageLogger
	// WAL supplies the credits of each WRITE record (§15.1).
	WAL *wal.Writer
	// Dyn holds the relationship bodies that do not fit their slot.
	Dyn *DynStore
	// Weight is the store's weight encoding, as the data files' headers
	// record it (pagefile.DataFiles.Weight, §5.1, §9.2).
	Weight pagefile.WeightEncoding
}

// RelStore reads and writes the relationship records of rels.bin (§9): the
// slot of a relationship id — header, endpoints, type, weight and property
// block — and, when the weight and properties do not fit the slot, the body in
// a dynamic run of props.bin.
//
// A relationship record is addressed by its id (D6b); adjacency entries carry
// (nbr, type, relID) and, under the D18 copy, the weight, so an expansion that
// reads no relationship property reads no relationship record.
//
// Reads are optimistic copies validated against the frames' versions (§1.3);
// they take no latch on the hot path and never block a writer. A write is one
// WRITE record (§14.5) covering the relationship page, the body's dynamic page
// and its space-map page when they change, and the writing transaction's undo
// tail, under the latch order of §15.1. A run body is never rewritten in
// place: a version whose body changes, or any write over a version with a run
// body, places the new body in a new run (or in the slot) and leaves the old
// run to older snapshots, rollback and purge (§10.1).
//
// RelStore writes one record. A change that spans the relationship record and
// its endpoints' adjacency entries in one transaction is [RelWriter]'s.
//
// RelStore is safe for concurrent use by any number of goroutines. It holds
// no lock; per-call memory is the caller's [RelBuffer] or [RelWrite]. A WAL
// failure after a frame changed fail-stops it ([RelStore.Err]).
type RelStore struct {
	io     frameIO
	logger *pagecache.PageLogger
	wal    *wal.Writer
	dyn    *DynStore
	failed atomic.Pointer[relFailure]
	weight pagefile.WeightEncoding
}

// relFailure holds the fail-stop cause.
type relFailure struct{ err error }

// NewRelStore returns the relationship store over cfg. It fails with an error
// wrapping [ErrInvalidConfig] when a field is missing or the weight encoding
// is not one of §9.2.
func NewRelStore(cfg RelStoreConfig) (*RelStore, error) {
	if cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Dyn == nil {
		return nil, fmt.Errorf("%w: relationship store needs a pager, frame table, arena, page logger, WAL writer and dynamic store", ErrInvalidConfig)
	}
	if !cfg.Weight.Valid() {
		return nil, fmt.Errorf("%w: weight encoding %+v", ErrInvalidConfig, cfg.Weight)
	}
	if cfg.Arena.PageSize() != pagefile.PageSize {
		return nil, fmt.Errorf("%w: arena page size %d is not %d", ErrInvalidConfig, cfg.Arena.PageSize(), pagefile.PageSize)
	}
	return &RelStore{
		io:     frameIO{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena},
		logger: cfg.Logger,
		wal:    cfg.WAL,
		dyn:    cfg.Dyn,
		weight: cfg.Weight,
	}, nil
}

// Weight returns the store's weight encoding.
func (s *RelStore) Weight() pagefile.WeightEncoding { return s.weight }

// Err returns nil while the store is healthy and the fail-stop cause after a
// write failed between changing a frame and logging it.
func (s *RelStore) Err() error {
	if f := s.failed.Load(); f != nil {
		return f.err
	}
	return nil
}

// fail records cause as the fail-stop error and returns the store's error.
func (s *RelStore) fail(cause error) error {
	s.failed.CompareAndSwap(nil, &relFailure{err: fmt.Errorf("record: relationship store failed: %w", cause)})
	return s.Err()
}

// RelRecord is a version of a relationship as [RelStore.Read] or
// [RelStore.ReadVersion] copied it. Weight and Props alias the record's own
// slot copy or the [RelBuffer] it was read into, and stay valid until that
// buffer's next use. Visibility at a snapshot is resolved by the caller
// through the header and the undo chain (§7.2).
//
// A RelRecord is a read-only view; it is safe for concurrent reads while its
// buffer is not reused.
type RelRecord struct {
	// Weight is the encoded weight: Width bytes for a fixed encoding, the
	// codec bytes, or empty for a weightless store. Empty for a free slot.
	Weight []byte
	// Props is the property block (§8.4); read it with [PropIter],
	// [FindProp] or [DecodeProps]. Empty for a free slot and for a block
	// stored in a chain (PropsChain; [RelRecord.PropBlock] reads either).
	Props []byte
	// PropsChain references the property block when it is stored whole in
	// an overflow chain (PROPS_CHAIN, DECISION 542); its Ptr is 0 otherwise.
	PropsChain ChainRef
	// ID is the relationship id.
	ID uint64
	// Slot is the decoded slot.
	Slot RelSlot
	// RunUnits is the unit count of the body's run (0 for a record held in
	// its slot).
	RunUnits int
	words    [RelSlotWords]uint64
}

// InUse reports whether the slot holds a relationship record (live or a
// delete stamp).
func (r *RelRecord) InUse() bool { return r.Slot.Header.InUse() }

// PropBlock returns the version's property block: Props when it is held in
// the record, else the chain PropsChain read through cl and appended to dst.
// A chained block is owned by the relationship id (its chain pages carry it).
func (r *RelRecord) PropBlock(ctx context.Context, cl ChainLoader, dst []byte) ([]byte, error) {
	if r.PropsChain.Ptr.IsNull() {
		return r.Props, nil
	}
	if cl == nil {
		return nil, ErrNoChainStore
	}
	return cl.ReadChain(ctx, r.PropsChain, r.ID, dst)
}

// Deleted reports whether the version is a delete stamp.
func (r *RelRecord) Deleted() bool { return r.Slot.Header.Flags&FlagDeleted != 0 }

// RelBuffer is the goroutine-local memory a relationship is read into: the
// slot words and the run copy, which the body aliases. It is about 16 KiB;
// callers pool it (sync.Pool) and reuse it across reads. A record held in its
// slot uses only the record part.
//
// A RelBuffer is owned by one goroutine at a time; it is not safe for
// concurrent use. The zero value is ready to use.
type RelBuffer struct {
	rec   RelRecord
	check [RelSlotWords]uint64
	head  [dynHeadWords]uint64
	run   [maxRunWords]uint64
}

// ReadSlot copies the newest slot of relationship id into w and returns it
// decoded, without its body: one optimistic copy of the slot words validated
// against the frame's version (§1.3), the first step of [RelStore.Read]. A
// body in a dynamic run is neither read nor validated, so ReadSlot faults only
// the relationship page. It is the read of a test that needs the slot alone,
// such as the relationship type ([Visibility.RelType]).
//
// It fails with [ErrInvalidRel] for an id above [MaxRelID], an error wrapping
// [ErrCorrupt] for a slot that fails [DecodeRelSlot], ctx's error, and the
// page cache's errors.
func (s *RelStore) ReadSlot(ctx context.Context, id uint64, w *[RelSlotWords]uint64) (RelSlot, error) {
	page, slot, ok := RelLocation(id)
	if !ok {
		return RelSlot{}, fmt.Errorf("%w: relationship id %d above %d", ErrInvalidRel, id, uint64(MaxRelID))
	}
	if err := ctx.Err(); err != nil {
		return RelSlot{}, err
	}
	if err := s.io.copyWordsVia(ctx, nil, pagefile.FileKindRels, page, nil, relSlotWord(slot), w[:]); err != nil {
		return RelSlot{}, err
	}
	return DecodeRelSlot(w, s.weight)
}

// Read copies the newest version of relationship id into buf and returns it.
// The slot is copied in an optimistic section (shared latch after bounded
// retries, §1.3, 3390 C4); a body in a dynamic run is copied the same way from
// its page, and accepted only when it is proven to be the body of that slot
// version ([RelStore.runTied]), else Read starts again; after
// optimisticAttempts attempts it copies both under the relationship page's
// shared latch. A free slot is returned with InUse false. Read waits only on
// latches and page I/O, honouring ctx.
//
// It fails with [ErrInvalidRel] for an id above [MaxRelID], an error wrapping
// [ErrCorrupt] for a slot that fails a decoder check or a run of that slot
// version that does, ctx's error, and the page cache's errors.
func (s *RelStore) Read(ctx context.Context, id uint64, buf *RelBuffer) (*RelRecord, error) {
	return s.ReadVia(ctx, nil, id, buf)
}

// TypeInSlot returns the type in the slot of relationship id, 0 for a free slot, from one word of its page: some
// third of the work of [RelStore.Read]. The type of a relationship never changes, and a slot is given to
// another one only when no snapshot can see the first, so a relationship that a snapshot sees has this type.
// It does not tell that a snapshot sees one. Errors are those of [RelStore.Read].
func (s *RelStore) TypeInSlot(ctx context.Context, id uint64) (uint32, error) {
	page, slot, ok := RelLocation(id)
	if !ok {
		return 0, fmt.Errorf("%w: relationship id %d above %d", ErrInvalidRel, id, uint64(MaxRelID))
	}
	var info [1]uint64
	if _, err := s.io.copyWordsSection(ctx, nil, pagefile.FileKindRels, page, nil, relSlotWord(slot)+relInfoWord, info[:]); err != nil {
		return 0, err
	}
	return uint32(info[0]), nil //nolint:gosec // G115: bits 0–31 by definition (§9.1)
}

// ReadVia is [RelStore.Read] with every page fault — the relationship page
// and the page of a body's dynamic run — taken through ring r
// ([pagecache.Ring.Fault]) when r is not nil, else through the pager's
// default strategy as Read does. It is the read of a large sequential
// operation (a scan, task 3403): a page the operation brings in fills a frame
// the ring recycles, and the many slot reads of one page raise its frame's
// usage to 1 at most, so the scan does not make its pages look hot to CLOCK
// eviction. The read itself is unchanged: the same optimistic copies,
// validation, retries and errors as Read, plus [pagecache.ErrClosed] for a
// closed ring.
//
// r must be a ring over the [pagecache.Pager] the store was built with, and
// is used only by the goroutine that owns it ([pagecache.Ring]).
func (s *RelStore) ReadVia(ctx context.Context, r *pagecache.Ring, id uint64, buf *RelBuffer) (*RelRecord, error) {
	page, slot, ok := RelLocation(id)
	if !ok {
		return nil, fmt.Errorf("%w: relationship id %d above %d", ErrInvalidRel, id, uint64(MaxRelID))
	}
	for range optimisticAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sc, rc, rerr, err := s.copyVersion(ctx, r, id, page, slot, buf)
		if err != nil {
			return nil, err
		}
		if buf.rec.Slot.Header.Flags&FlagHasDyn == 0 {
			return &buf.rec, nil
		}
		tied, err := s.runTied(ctx, r, page, slot, sc, rc, buf)
		if err != nil {
			return nil, err
		}
		if !tied {
			continue // the relationship, or the page of its run, changed meanwhile
		}
		if rerr != nil {
			return nil, rerr
		}
		return &buf.rec, nil
	}
	// The relationship or its run's page keeps changing. The run of a newest
	// version is written, and freed by a rollback, under its relationship page's
	// exclusive latch, so the shared latch holds the slot and the run still. The
	// run's page is latched after it, the order of every writer (§15.1).
	f, err := s.io.latchS(ctx, r, pagefile.FileKindRels, page)
	if err != nil {
		return nil, err
	}
	defer s.io.frames.SharedRelease(f)
	if _, _, rerr, err := s.copyVersion(ctx, r, id, page, slot, buf); err != nil || rerr != nil {
		return nil, errors.Join(err, rerr)
	}
	return &buf.rec, nil
}

// copyVersion copies the slot of relationship id, then the body its version
// names, into buf.rec, and returns the sections of the two copies (rc is zero
// for a record held in its slot). Nothing ties a body in a run to the slot yet:
// a run or body that fails a check is returned as rerr, which means corruption
// only when the caller establishes that the run belongs to the slot
// ([RelStore.runTied]).
func (s *RelStore) copyVersion(ctx context.Context, r *pagecache.Ring, id, page uint64, slot int, buf *RelBuffer) (sc, rc copySection, rerr, err error) {
	rec := &buf.rec
	sc, err = s.io.copyWordsSection(ctx, r, pagefile.FileKindRels, page, nil, relSlotWord(slot), rec.words[:])
	if err != nil {
		return sc, rc, nil, err
	}
	sl, err := DecodeRelSlot(&rec.words, s.weight)
	if err != nil {
		return sc, rc, nil, err
	}
	*rec = RelRecord{ID: id, Slot: sl, words: rec.words}
	if !sl.Header.InUse() {
		return sc, rc, nil, nil
	}
	if sl.Header.Flags&FlagHasDyn == 0 {
		rec.Weight, rec.Props, rec.PropsChain, err = relSplit(&rec.Slot, nil, s.weight)
		return sc, rc, nil, err
	}
	body, units, rc, err := s.readBody(ctx, r, sl.DynRef, id, buf)
	if err == nil {
		rec.RunUnits = units
		rec.Weight, rec.Props, rec.PropsChain, err = relSplit(&rec.Slot, body, s.weight)
	}
	if err != nil && !errors.Is(err, ErrCorrupt) && !errors.Is(err, pagefile.ErrCorrupt) {
		return sc, rc, nil, err
	}
	return sc, rc, err, nil
}

// runTied reports whether the run copied in section rc, after the slot words
// buf.rec.words were copied in section sc, is the body of that slot version: the
// rule of [NodeStore.runTied], which holds here for the same reason, although no
// write rewrites a relationship's run in place. The slot is slot slot of page.
func (s *RelStore) runTied(ctx context.Context, r *pagecache.Ring, page uint64, slot int, sc, rc copySection, buf *RelBuffer) (bool, error) {
	if s.io.unchangedSince(sc) {
		return true, nil
	}
	if err := s.io.copyWordsVia(ctx, r, pagefile.FileKindRels, page, nil, relSlotWord(slot), buf.check[:]); err != nil {
		return false, err
	}
	return buf.check == buf.rec.words && s.io.unchangedSince(rc), nil
}

// readBody copies the body run ref of relationship id into buf and returns the
// body, which aliases buf, the run's unit count and the section the run was
// copied in ([DynStore.readRunUnsized]: the slot does not record the length).
// The page is faulted through ring r when r is not nil.
func (s *RelStore) readBody(ctx context.Context, r *pagecache.Ring, ref PagePtr, id uint64, buf *RelBuffer) ([]byte, int, copySection, error) {
	s.dyn.at(stepRelRun, id)
	h, rc, err := s.dyn.readRunUnsized(ctx, r, ref, id, OwnerRel, &buf.head, &buf.run)
	s.dyn.at(stepRelRunCopied, id)
	if err != nil {
		return nil, 0, rc, err
	}
	return runPayload(buf.run[:], h.payload), h.units, rc, nil
}

// ReadVersion returns the older version of relationship id described by the
// before-image img of an UPDATE undo record whose prevHeader is prev: the slot
// the image holds and, for a body in a run, that run, which a write never
// rewrites in place and purge frees only after the version is unreachable
// (§10.1). The run is copied into buf as [RelStore.Read] copies it; the
// returned record aliases buf. A free version is returned with InUse false.
func (s *RelStore) ReadVersion(ctx context.Context, id uint64, prev Header, img []byte, buf *RelBuffer) (*RelRecord, error) {
	im, err := DecodeRelImage(prev, img, s.weight)
	if err != nil {
		return nil, err
	}
	rec := &buf.rec
	*rec = RelRecord{ID: id, Slot: im.Slot}
	if !prev.InUse() {
		return rec, nil
	}
	var body []byte
	if prev.Flags&FlagHasDyn != 0 {
		if body, rec.RunUnits, _, err = s.readBody(ctx, nil, im.Slot.DynRef, id, buf); err != nil {
			return nil, err
		}
	}
	rec.Weight, rec.Props, rec.PropsChain, err = relSplit(&rec.Slot, body, s.weight)
	return rec, err
}

// RelUpdate is the new version of a relationship that a [RelPlan] describes.
// The stamp, cid and undo pointer of the new header are set by
// [RelStore.Write]; FlagInUse, FlagInserted and FlagHasDyn are derived. Weight
// and Props may alias the current record: the write encodes them before it
// reuses any buffer.
//
// A RelUpdate is a plain value owned by its [RelWrite]; it is not safe for
// concurrent use.
type RelUpdate struct {
	// Weight is the encoded weight ([RelRecord.Weight] form).
	Weight []byte
	// Props is the property block ([EncodeProps]), at most
	// [PropBlockMaxBytes]; empty when PropsChain is set.
	Props []byte
	// PropsChain references a property block longer than
	// [PropBlockMaxBytes] that the caller stored whole in a chain owned by
	// the relationship id ([ChainStore.WriteChain], PROPS_CHAIN); its Ptr is
	// 0 for a block held in the record. A chain is immutable: a new version
	// may keep its predecessor's chain.
	PropsChain ChainRef
	// Src and Dst are the endpoints; an existing record keeps its own.
	Src, Dst uint64
	// Type is the relationship type token id; an existing record keeps its
	// own.
	Type uint32
	// Epoch is the epoch of a record created in a free slot: it must be
	// [NextEpoch] of the free slot's epoch (§7.5), else the write fails with
	// [ErrInvalidRel]; an existing record keeps its epoch.
	Epoch uint32
	// Flags are the new version's FlagDeleted.
	Flags Flags
	// UndoFlags adds [undo.FlagPurgeAction] when purge has work beyond what
	// the write derives (an index entry or an overflow chain made stale).
	UndoFlags undo.Flags
}

// RelPlan computes the new version of a relationship from its current version
// cur (a free slot when cur.InUse() is false) and stores it in next. It runs
// holding no latch, and runs again when the record changed before its page was
// latched, so it must not have effects that a second run would repeat. It
// returns an error to abandon the write (for example a write conflict, task
// 3426); [RelStore.Write] then returns that error unchanged.
//
// The record the plan sees is exactly the record the write replaces: Write
// latches the page and checks that the slot is unchanged since the copy it
// gave the plan, so a claim or conflict check made in the plan holds under the
// latch. A plan runs on the writing transaction's goroutine and need not be
// safe for concurrent use.
type RelPlan func(cur *RelRecord, next *RelUpdate) error

// RelWrite is the per-transaction working memory of [RelStore.Write]: the copy
// of the current version, the encoded new version, the run and op buffers and
// the WAL credits. It is about 70 KiB; a transaction keeps one and reuses it.
//
// A RelWrite is owned by the goroutine of its transaction; it is not safe for
// concurrent use.
type RelWrite struct {
	// Tx is the writing transaction's undo side (its stream and txid).
	Tx *undo.Tx
	// CID is the write sequence of this write inside the transaction.
	CID uint32

	cur       RelBuffer
	next      RelUpdate
	enc       relEncoded
	space     runSpace
	run       runScratch
	credits   wal.Credits
	bodyBuf   []byte
	img       [relImageBytes]byte
	slot      [RelSlotWords]uint64
	slotBytes [RelSlotBytes]byte
	ops       [3]wal.OpBuffer
	changes   [3]pagecache.PageChange
	pin       heldPin
}

// relLayout is the decided shape of one relationship write.
type relLayout struct {
	flags undo.Flags
	epoch uint32
	// coalesce: the write rewrites, in place and with no new undo record, a
	// version its transaction wrote in the same statement (D570).
	coalesce bool
}

// coalescible reports whether the write w encoded over cur may rewrite cur in
// place with no new undo record (sprint decision D570; the node store's
// coalescible states the rule): cur is a live version w.Tx wrote with w.CID,
// both versions are held in the slot (no run) and name no overflow chain (the
// rollback of a new chain would free it before it undoes the version, rmp #3972),
// and the plan reports no purge work and no delete.
func relCoalescible(w *RelWrite, cur *RelRecord) (bool, error) {
	h := cur.Slot.Header
	switch {
	case !cur.InUse(), h.Has(FlagDeleted), w.next.Flags&FlagDeleted != 0, w.next.UndoFlags != 0,
		h.Stamp != w.Tx.TxID(), h.CID != w.CID, h.UndoPtr.IsNull(),
		h.Flags&FlagHasDyn != 0, w.enc.inRun, !cur.PropsChain.Ptr.IsNull(), !w.next.PropsChain.Ptr.IsNull():
		return false, nil
	}
	it := NewPropIter(cur.Props)
	for it.Next() {
		if it.Entry().OutOfLine {
			return false, nil
		}
	}
	return true, it.Err()
}

// layout validates next against cur, encodes it into w.enc and decides the
// undo flags.
func (s *RelStore) layout(w *RelWrite, cur *RelRecord) (relLayout, error) {
	next := &w.next
	switch {
	case next.Src > MaxNodeID || next.Dst > MaxNodeID:
		return relLayout{}, fmt.Errorf("%w: endpoints %d, %d above %d", ErrInvalidRel, next.Src, next.Dst, uint64(MaxNodeID))
	case next.Flags&^FlagDeleted != 0:
		return relLayout{}, fmt.Errorf("%w: header flags %#x set by a plan", ErrInvalidRel, uint8(next.Flags))
	case next.UndoFlags&^undo.FlagPurgeAction != 0:
		return relLayout{}, fmt.Errorf("%w: undo flags %#x set by a plan", ErrInvalidRel, uint8(next.UndoFlags))
	case cur.InUse() && cur.Deleted():
		return relLayout{}, fmt.Errorf("%w: relationship %d is delete-stamped", ErrInvalidRel, cur.ID)
	case cur.InUse() && (next.Src != cur.Slot.Src || next.Dst != cur.Slot.Dst || next.Type != cur.Slot.Type):
		return relLayout{}, fmt.Errorf("%w: relationship %d endpoints or type changed", ErrInvalidRel, cur.ID)
	case !cur.InUse() && next.Epoch != NextEpoch(cur.Slot.Header.Epoch):
		return relLayout{}, fmt.Errorf("%w: insert epoch %d is not the next epoch of free slot epoch %d", ErrInvalidRel, next.Epoch, cur.Slot.Header.Epoch)
	}
	if err := checkWeight(s.weight, next.Weight); err != nil {
		return relLayout{}, err
	}
	if w.bodyBuf == nil {
		w.bodyBuf = make([]byte, 0, MaxRelBodyBytes)
	}
	if err := encodeRel(s.weight, next.Type, next.Weight, next.Props, next.PropsChain, w.bodyBuf, &w.enc); err != nil {
		return relLayout{}, err
	}
	l := relLayout{flags: next.UndoFlags, epoch: cur.Slot.Header.Epoch}
	if !cur.InUse() {
		l.flags |= undo.FlagInserted
		l.epoch = next.Epoch
	}
	if next.Flags&FlagDeleted != 0 {
		l.flags |= undo.FlagDelete | undo.FlagPurgeAction
	}
	if w.enc.inRun {
		l.flags |= undo.FlagNewRun
	}
	if cur.InUse() && cur.Slot.Header.Flags&FlagHasDyn != 0 {
		l.flags |= undo.FlagPurgeAction // purge frees the run the body left
	}
	if cur.InUse() && !cur.PropsChain.Ptr.IsNull() && cur.PropsChain != next.PropsChain {
		l.flags |= undo.FlagPurgeAction // purge frees the property chain the version left
	}
	return l, nil
}

// Write replaces the newest version of relationship id with the version plan
// computes, for the transaction w.Tx, and returns the LSN of its WRITE record.
// One call is one record change (§13.3 UPDATE with a 40-byte before-image,
// §14.5 WRITE):
//
//  1. holding no latch: copy the current version ([RelStore.Read]), run plan,
//     encode the new version (in the slot, or a body in a new run), reserve
//     the undo record ([undo.Tx.Reserve]), the place of a new run (the
//     stream's home page, an adopted OPEN page, or a fresh page) and the WAL
//     credits (§15.1, 3390 C8);
//  2. latch the relationship page exclusively and check that the slot is
//     unchanged (else start again at 1); latch the new run's dynamic page —
//     always after the relationship page, a fresh page too (format §15.1;
//     FINDING 4650 on task 3436); for a fresh page all of this runs inside
//     [pagefile.Allocator.Alloc];
//  3. prepare the UPDATE undo record, latch the space-map page when the
//     page's space class changes, apply the run, the class and the slot to the
//     frames, and log one WRITE record through [undo.Tx.LogWrite]; release the
//     latches.
//
// The new header is stamped with w.Tx's txid, w.CID and the undo record's
// pointer; FlagInserted is set when the slot was free and FlagHasDyn when the
// body is in a run. A body that leaves a run leaves the run untouched for
// older snapshots and rollback; purge frees it (FlagPurgeAction). A write over
// a version w.Tx wrote with the same cid is coalesced as [NodeStore.Write]
// coalesces it (relCoalescible; sprint decision D570).
//
// It returns plan's error unchanged; [ErrInvalidRel] or [ErrRelBodyTooLarge]
// for an update the format refuses; ctx's error and the errors of the page
// cache, allocator, undo store and WAL while nothing changed; and, when
// logging fails after a frame changed, the fail-stop error ([RelStore.Err]).
func (s *RelStore) Write(ctx context.Context, w *RelWrite, id uint64, plan RelPlan) (int64, error) {
	if err := s.Err(); err != nil {
		return 0, err
	}
	if w.Tx == nil {
		return 0, fmt.Errorf("%w: relationship write without a transaction", ErrInvalidConfig)
	}
	page, slot, ok := RelLocation(id)
	if !ok {
		return 0, fmt.Errorf("%w: relationship id %d above %d", ErrInvalidRel, id, uint64(MaxRelID))
	}
	defer s.endWrite(w)
	for {
		cur, err := s.Read(ctx, id, &w.cur)
		if err != nil {
			return 0, err
		}
		w.next = RelUpdate{}
		if err := plan(cur, &w.next); err != nil {
			return 0, err
		}
		l, err := s.layout(w, cur)
		if err != nil {
			return 0, err
		}
		if l.coalesce, err = relCoalescible(w, cur); err != nil {
			return 0, err
		}
		if err := s.prepare(ctx, w, cur, &l, page); err != nil {
			return 0, err
		}
		var lsn int64
		if w.enc.inRun && w.space.fresh {
			lsn, err = s.writeFresh(ctx, w, cur, &l, page, slot)
		} else {
			lsn, err = s.writeLatched(ctx, w, cur, &l, page, slot, false)
		}
		if errors.Is(err, errRetry) || errors.Is(err, errSpaceLost) {
			continue
		}
		return lsn, err
	}
}

// endWrite drops what a write holds outside its latches.
func (s *RelStore) endWrite(w *RelWrite) {
	s.dyn.unreserve(&w.space)
	w.pin.release(&s.io)
	s.wal.ReleaseCredits(&w.credits)
}

// prepare runs step 1 after the plan: undo reservation, pin, run place and
// WAL credits. It holds no latch.
func (s *RelStore) prepare(ctx context.Context, w *RelWrite, cur *RelRecord, l *relLayout, page uint64) error {
	blocks := int64(2) // relationship page, undo tail
	if l.coalesce {
		blocks = 1 // no undo record (D570)
	} else if err := w.Tx.ReserveHolding(ctx, undo.UpdateBytes(0, RelImageBytes(cur.Slot.Header)), &w.credits); err != nil {
		// w.credits may be held from an earlier attempt of this write: an
		// undo page link yields them (FINDING 4652 on task 3436).
		return err
	}
	w.pin.release(&s.io)
	f, held, err := s.io.pin(ctx, pagefile.FileKindRels, page)
	if err != nil {
		return err
	}
	w.pin = heldPin{frame: f, held: held}
	if w.enc.inRun {
		if err := s.dyn.reserve(ctx, uint32(w.Tx.Stream()), RunUnits(len(w.enc.body)), &w.space); err != nil { //nolint:gosec // G115: stream < MaxUndoStreams
			return err
		}
		blocks += 2 // dynamic page, space map
	} else {
		s.dyn.unreserve(&w.space)
	}
	need := blocks*creditBlockBytes + 64 + wal.PagedHeaderSize - w.credits.Bytes()
	if need > 0 {
		return s.wal.AcquireCredits(ctx, &w.credits, need)
	}
	return nil
}

// writeFresh runs the latched part of a write whose body goes to a fresh
// dynamic page inside the allocator's apply step, so the page's INIT, its
// space-map MAP_SET and the relationship change are one WRITE record (§6,
// §14.5). writeLatched binds the fresh page after it latched the relationship
// page.
func (s *RelStore) writeFresh(ctx context.Context, w *RelWrite, cur *RelRecord, l *relLayout, page uint64, slot int) (int64, error) {
	var lsn int64
	stream := uint32(w.Tx.Stream()) //nolint:gosec // G115: stream < MaxUndoStreams
	dynPage, err := s.dyn.alloc.Alloc(ctx, stream, func(al pagefile.Allocation) error {
		// Make the space-map page resident while holding nothing (§15.1).
		if _, err := s.dyn.io.pager.Fault(ctx, pagefile.FileKindProps, al.MapPage); err != nil {
			return err
		}
		w.space.page, w.space.mapPage, w.space.first = al.Page, al.MapPage, 0
		var err error
		lsn, err = s.writeLatched(ctx, w, cur, l, page, slot, true)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.dyn.adoptFresh(stream, dynPage)
	return lsn, nil
}

// writeLatched runs steps 2 and 3 of [RelStore.Write]. fresh reports a body
// that goes to the fresh dynamic page w.space.page (writeFresh): it is bound
// with pagecache.Pager.NewPage after the relationship page is latched, the
// one order every path follows (§15.1; FINDING 4650 on task 3436). Every
// latch is released on every path.
func (s *RelStore) writeLatched(ctx context.Context, w *RelWrite, cur *RelRecord, l *relLayout,
	page uint64, slot int, fresh bool,
) (int64, error) {
	frames := s.io.frames
	df, mf := pagecache.UnmappedFrame, pagecache.UnmappedFrame
	release := func() {
		// Deferred, so that a panic of ctx leaves no latch behind either (rmp
		// #3969). Cancel does nothing once the undo record is logged.
		w.Tx.Cancel()
		if mf != pagecache.UnmappedFrame {
			frames.ExclusiveRelease(mf)
		}
		if df != pagecache.UnmappedFrame {
			frames.ExclusiveRelease(df)
		}
	}
	rf, err := s.io.latchX(ctx, pagefile.FileKindRels, page)
	if err != nil {
		return 0, err
	}
	defer frames.ExclusiveRelease(rf)
	defer release()
	var now [RelSlotWords]uint64
	s.io.arena.CopyWords(rf, relSlotWord(slot), now[:])
	if now != cur.words {
		return 0, errRetry
	}
	var hw [4]uint64
	s.io.arena.CopyWords(rf, 0, hw[:])
	if pagefile.HeaderFromWords(hw).Type != pagefile.PageTypeRelRecords {
		return 0, &pagefile.CorruptError{File: pagefile.FileKindRels, Page: page, Reason: "relationship page has another page type"}
	}

	// The new run's dynamic page, latched after the relationship page
	// (§15.1).
	var dh dynHead
	var want pagefile.SpaceCode
	needMap := false
	if w.enc.inRun {
		if fresh {
			df, err = s.dyn.io.pager.NewPage(ctx, pagefile.FileKindProps, w.space.page)
			if err != nil {
				df = pagecache.UnmappedFrame // nothing to release
				return 0, err
			}
		} else {
			df, dh, err = s.dyn.latchPlace(ctx, &w.space)
			if err != nil {
				return 0, err
			}
		}
		// The space class after the new run, read as a hint before the
		// undo record; SetSpaceClass re-reads it under the map page's
		// latch.
		free := DynUnitsPerPage - RunUnits(len(w.enc.body))
		if !fresh {
			free = dh.bm.freeUnits() - RunUnits(len(w.enc.body))
		}
		want = SpaceClass(free)
		needMap = fresh
		if !fresh {
			c, err := s.dyn.classOf(ctx, w.space.page)
			if err != nil {
				return 0, err
			}
			needMap = c != want
		}
	}

	tx := w.Tx
	// A coalesced rewrite keeps the undo record cur names (D570).
	ptr := cur.Slot.Header.UndoPtr
	if !l.coalesce {
		var img []byte
		if cur.InUse() {
			img = AppendRelImage(w.img[:0], &cur.words)
		}
		ptr, err = tx.PrepareUpdate(ctx, &undo.Update{
			TargetKind: undo.TargetRel,
			TargetID:   cur.ID,
			PrevHeader: cur.Slot.Header.Words(),
			Image:      img,
			CID:        w.CID,
			Flags:      l.flags,
		})
		if err != nil {
			return 0, err
		}
	}
	for i := range w.ops {
		s.logger.ResetOps(&w.ops[i])
	}
	if needMap {
		var changed bool
		mf, changed, err = s.dyn.SetSpaceClass(ctx, w.space.page, want, fresh, &w.ops[2])
		if err != nil {
			mf = pagecache.UnmappedFrame
			return 0, err
		}
		if !changed {
			mf = pagecache.UnmappedFrame
		}
	}

	// Apply: run, slot. Nothing below can fail before the record is logged.
	h := Header{
		Stamp:   tx.TxID(),
		UndoPtr: ptr,
		CID:     w.CID,
		Epoch:   l.epoch,
		Flags:   FlagInUse | w.next.Flags,
	}
	if !cur.InUse() || l.coalesce && cur.Slot.Header.Has(FlagInserted) {
		h.Flags |= FlagInserted
	}
	tail := w.enc.tail
	if w.enc.inRun {
		s.logger.BeginChange(df)
		ref, _ := s.dyn.applyNewRun(df, w.space.page, &dh, fresh, w.space.first, cur.ID, OwnerRel, w.enc.body, &w.run, &w.ops[1])
		tail[0] = uint64(ref)
		h.Flags |= FlagHasDyn
	}
	hdr := h.Words()
	copy(w.slot[:RecordHeaderWords], hdr[:])
	w.slot[relSrcWord], w.slot[relDstWord] = w.next.Src, w.next.Dst
	w.slot[relInfoWord] = w.enc.info
	w.slot[relTailWord], w.slot[relTailWord+1] = tail[0], tail[1]
	s.logger.BeginChange(rf)
	s.io.arena.StoreWords(rf, relSlotWord(slot), w.slot[:])
	sb := wordsToBytes(w.slotBytes[:0], w.slot[:], RelSlotBytes)
	w.ops[0].Put(uint16(RelSlotOffset(slot)), sb) //nolint:gosec // G115: slot offset < PageSize

	changes := w.changes[:0]
	relOps, oerr := w.ops[0].Bytes()
	changes = append(changes, pagecache.PageChange{Frame: rf, Ops: relOps})
	if df != pagecache.UnmappedFrame {
		dynOps, err := w.ops[1].Bytes()
		oerr = errors.Join(oerr, err)
		changes = append(changes, pagecache.PageChange{Frame: df, Ops: dynOps, WillInit: fresh})
	}
	if mf != pagecache.UnmappedFrame {
		mapOps, err := w.ops[2].Bytes()
		oerr = errors.Join(oerr, err)
		changes = append(changes, pagecache.PageChange{Frame: mf, Ops: mapOps})
	}
	if oerr != nil {
		// An op the encoder refused: the frames changed and the record
		// cannot be logged. The undo record was only prepared; it is
		// abandoned, and the store fail-stops.
		return 0, s.fail(oerr)
	}
	var lsn int64
	if l.coalesce {
		lsn, err = tx.LogOverwrite(&w.credits, changes, w.CID)
	} else {
		lsn, err = tx.LogWrite(&w.credits, changes, w.CID)
	}
	if err != nil {
		return 0, s.fail(err)
	}
	return lsn, nil
}
