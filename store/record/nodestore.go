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

// errRetry reports a write attempt that found the record or its run place
// changed under the latch; the write starts again from a fresh read.
var errRetry = errors.New("record: write attempt superseded")

// NodeStoreConfig configures [NewNodeStore]. Every field is required.
//
// A NodeStoreConfig is a plain value; NewNodeStore keeps the pointers.
type NodeStoreConfig struct {
	// Pager makes nodes.bin pages resident.
	Pager *pagecache.Pager
	// Frames is the frame table the pager latches.
	Frames *pagecache.FrameTable
	// Arena is the frame memory.
	Arena *pagecache.Arena
	// Logger dirties changed frames (BeginChange).
	Logger *pagecache.PageLogger
	// WAL supplies the credits of each WRITE record (§15.1).
	WAL *wal.Writer
	// Dyn holds the node bodies that do not fit their slot.
	Dyn *DynStore
	// EntryBytes is the store's inline adjacency entry width
	// ([EntryBytesFor]): 16, or 24 with the D18 weight copy.
	EntryBytes int
}

// NodeStore reads and writes the node records of nodes.bin (§8): the slot of
// a node id, and its body inline or in a dynamic run.
//
// Reads are optimistic copies validated against the frames' versions (§1.3);
// they take no latch on the hot path and never block a writer. A write is one
// WRITE record (§14.5) covering the node page, the body's dynamic page and
// its space-map page when they change, and the writing transaction's undo
// tail, under the latch order of §15.1.
//
// NodeStore is safe for concurrent use by any number of goroutines. It holds
// no lock; per-call memory is the caller's [NodeBuffer] or [NodeWrite]. A WAL
// failure after a frame changed fail-stops it ([NodeStore.Err]).
type NodeStore struct {
	io     frameIO
	logger *pagecache.PageLogger
	wal    *wal.Writer
	dyn    *DynStore
	failed atomic.Pointer[nodeFailure]
	// onRunCopy is a test seam (rmp #3940, export_test.go): when set, every
	// read of a body's dynamic run calls it before and after it copies the
	// run. Nil in production: one atomic load.
	onRunCopy  atomic.Pointer[func(id uint64, copied bool)]
	entryBytes int
}

// nodeFailure holds the fail-stop cause.
type nodeFailure struct{ err error }

// NewNodeStore returns the node store over cfg. It fails with an error
// wrapping [ErrInvalidConfig] when a field is missing or EntryBytes is not an
// inline entry width.
func NewNodeStore(cfg NodeStoreConfig) (*NodeStore, error) {
	if cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Dyn == nil {
		return nil, fmt.Errorf("%w: node store needs a pager, frame table, arena, page logger, WAL writer and dynamic store", ErrInvalidConfig)
	}
	if Threshold(cfg.EntryBytes) == 0 {
		return nil, fmt.Errorf("%w: inline entry width %d", ErrInvalidConfig, cfg.EntryBytes)
	}
	if cfg.Arena.PageSize() != pagefile.PageSize {
		return nil, fmt.Errorf("%w: arena page size %d is not %d", ErrInvalidConfig, cfg.Arena.PageSize(), pagefile.PageSize)
	}
	return &NodeStore{
		io:         frameIO{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena},
		logger:     cfg.Logger,
		wal:        cfg.WAL,
		dyn:        cfg.Dyn,
		entryBytes: cfg.EntryBytes,
	}, nil
}

// EntryBytes returns the store's inline adjacency entry width.
func (s *NodeStore) EntryBytes() int { return s.entryBytes }

// Err returns nil while the store is healthy and the fail-stop cause after a
// write failed between changing a frame and logging it.
func (s *NodeStore) Err() error {
	if f := s.failed.Load(); f != nil {
		return f.err
	}
	return nil
}

// fail records cause as the fail-stop error and returns the store's error.
func (s *NodeStore) fail(cause error) error {
	s.failed.CompareAndSwap(nil, &nodeFailure{err: fmt.Errorf("record: node store failed: %w", cause)})
	return s.Err()
}

// NodeRecord is the newest version of a node as [NodeStore.Read] copied it:
// its slot and its body. Body aliases the [NodeBuffer] it was read into, its slot
// words or its run copy, and stays valid until that buffer's next use. Visibility at a snapshot is
// resolved by the caller through the header and the undo chain (§7.2).
//
// A NodeRecord is a read-only view; it is safe for concurrent reads while its
// buffer is not reused.
type NodeRecord struct {
	// Body is the node body; empty when the slot is free.
	Body []byte
	// ID is the node id.
	ID uint64
	// Slot is the decoded slot: header, descriptor, dynRef.
	Slot NodeSlot
	// RunUnits is the unit count of the body's run (0 for an inline body).
	RunUnits int
	words    [NodeSlotWords]uint64
}

// InUse reports whether the slot holds a node record (live or a delete stamp).
func (r *NodeRecord) InUse() bool { return r.Slot.Header.InUse() }

// Parse validates and returns the body view for entries of entryBytes
// ([NodeStore.EntryBytes]).
func (r *NodeRecord) Parse(entryBytes int) (NodeBody, error) {
	return ParseNodeBody(r.Slot.Desc, r.Body, entryBytes, r.ID)
}

// NodeBuffer is the goroutine-local memory a node is read into: the slot
// words and the run copy, which the body aliases. It is about 16 KiB; callers
// pool it (sync.Pool) and reuse it across reads.
//
// A NodeBuffer is owned by one goroutine at a time; it is not safe for
// concurrent use. The zero value is ready to use.
type NodeBuffer struct {
	rec   NodeRecord
	check [NodeSlotWords]uint64
	head  [dynHeadWords]uint64
	run   [maxRunWords]uint64
}

// slotBody returns the inline body of n bytes that the slot words w hold. It
// aliases w, or b on a big-endian host, where w must keep its values.
func (b *NodeBuffer) slotBody(w *[NodeSlotWords]uint64, n int) []byte {
	body := w[nodeBodyWord:]
	if !hostLittleEndian {
		body = b.run[:copy(b.run[:], body)]
		toLittleEndian(body)
	}
	return bytesOfWords(body, n)
}

// runBody returns the body of n bytes of the run copied into b. It is called
// once for each copy ([toLittleEndian]).
func (b *NodeBuffer) runBody(n int) []byte { return runPayload(b.run[:], n) }

// runPayload returns the payload of n bytes of the run copied into run, aliasing
// it. It is called once for each copy ([toLittleEndian]).
func runPayload(run []uint64, n int) []byte {
	w := run[DynRunHeaderBytes/8 : (DynRunHeaderBytes+n+7)/8]
	toLittleEndian(w)
	return bytesOfWords(w, n)
}

// slotWord returns the index of the first word of slot.
func slotWord(slot int) int { return NodeSlotOffset(slot) / 8 }

// Read copies the newest version of node id into buf and returns it. The slot
// is copied in an optimistic section (shared latch after bounded retries,
// §1.3, 3390 C4); a body in a dynamic run is copied the same way from its
// page, and accepted only when it is proven to be the body of that slot
// version ([NodeStore.runTied]), else Read starts again; after
// optimisticAttempts attempts it copies both under the node page's shared
// latch. A free slot is returned with InUse false. Read waits only on latches
// and page I/O, honouring ctx.
//
// It fails with [ErrInvalidNode] for an id above [MaxNodeID], an error
// wrapping [ErrCorrupt] for a slot that fails a decoder check or a run of that
// slot version that does, ctx's error, and the page cache's errors.
func (s *NodeStore) Read(ctx context.Context, id uint64, buf *NodeBuffer) (*NodeRecord, error) {
	return s.ReadVia(ctx, nil, id, buf)
}

// ReadVia is [NodeStore.Read] with every page fault — the node page and the
// page of a body's dynamic run — taken through ring r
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
func (s *NodeStore) ReadVia(ctx context.Context, r *pagecache.Ring, id uint64, buf *NodeBuffer) (*NodeRecord, error) {
	page, slot, ok := NodeLocation(id)
	if !ok {
		return nil, fmt.Errorf("%w: node id %d above %d", ErrInvalidNode, id, uint64(MaxNodeID))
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
		tied, err := s.runTied(ctx, r, id, sc, rc, &buf.rec.words, &buf.check)
		if err != nil {
			return nil, err
		}
		if !tied {
			continue // the node, or the page of its run, changed meanwhile
		}
		if rerr != nil {
			return nil, rerr
		}
		return &buf.rec, nil
	}
	// The node or its run's page keeps changing. Every change of the run of a
	// newest version is made under its node page's exclusive latch, so the
	// shared latch holds the slot and the run still. The run's page is latched
	// after it, the order of every writer (§15.1).
	f, err := s.io.latchS(ctx, r, pagefile.FileKindNodes, page)
	if err != nil {
		return nil, err
	}
	defer s.io.frames.SharedRelease(f)
	if _, _, rerr, err := s.copyVersion(ctx, r, id, page, slot, buf); err != nil || rerr != nil {
		return nil, errors.Join(err, rerr)
	}
	return &buf.rec, nil
}

// copyVersion copies the slot of node id, then the body its version names,
// into buf.rec, and returns the sections of the two copies (rc is zero for a
// body held in the slot). Nothing ties a body in a run to the slot yet: a run
// that fails a check is returned as rerr, which means corruption only when the
// caller establishes that the run belongs to the slot ([NodeStore.runTied]).
func (s *NodeStore) copyVersion(ctx context.Context, r *pagecache.Ring, id, page uint64, slot int, buf *NodeBuffer) (sc, rc copySection, rerr, err error) {
	rec := &buf.rec
	sc, err = s.io.copyWordsSection(ctx, r, pagefile.FileKindNodes, page, nil, slotWord(slot), rec.words[:])
	if err != nil {
		return sc, rc, nil, err
	}
	sl, err := DecodeNodeSlot(&rec.words)
	if err != nil {
		return sc, rc, nil, err
	}
	*rec = NodeRecord{ID: id, Slot: sl, words: rec.words}
	if !sl.Header.InUse() {
		return sc, rc, nil, nil
	}
	n := int(sl.Desc.BodyBytes)
	if sl.Header.Flags&FlagHasDyn == 0 {
		rec.Body = buf.slotBody(&rec.words, n)
		return sc, rc, nil, nil
	}
	units, rc, err := s.readRun(ctx, r, id, sl.DynRef, n, n, buf)
	if err != nil {
		if errors.Is(err, ErrCorrupt) || errors.Is(err, pagefile.ErrCorrupt) {
			return sc, rc, err, nil
		}
		return sc, rc, nil, err
	}
	rec.RunUnits = units
	rec.Body = buf.runBody(n)
	return sc, rc, nil, nil
}

// readRun copies the first prefix bytes of the body run ref of node id, whose
// payload is n bytes, into buf ([DynStore.readRunPrefix]).
func (s *NodeStore) readRun(ctx context.Context, r *pagecache.Ring, id uint64, ref PagePtr, n, prefix int, buf *NodeBuffer) (int, copySection, error) {
	hook := s.onRunCopy.Load()
	if hook != nil {
		(*hook)(id, false)
	}
	units, rc, err := s.dyn.readRunPrefix(ctx, r, ref, id, OwnerNode, n, prefix, &buf.head, buf.run[:])
	if hook != nil {
		(*hook)(id, true)
	}
	return units, rc, err
}

// runTied reports whether the run of node id copied in section rc, after its
// slot words w were copied in section sc, is the body of the version w.
//
// Equal slot words before and after the run copy do not establish it: a write
// may rewrite the run in place, and its rollback restores the slot bit for bit
// ([NodeStore.Restore]), so a run copied between the two holds the body of a
// rolled-back write under an unchanged slot (rmp #3940). Every change of the
// run holds the node page's exclusive latch from before the run's page is
// latched until after it is released. The run therefore belongs to w when
//
//   - the node page has not changed since sc; or
//   - the slot, copied again, still holds w, and the run's page has not changed
//     since rc: the run is then as copied at an instant the slot held w.
func (s *NodeStore) runTied(ctx context.Context, r *pagecache.Ring, id uint64, sc, rc copySection, w, check *[NodeSlotWords]uint64) (bool, error) {
	if s.io.unchangedSince(sc) {
		return true, nil
	}
	same, err := s.slotUnchanged(ctx, r, id, w, check)
	return same && s.io.unchangedSince(rc), err
}

// ReadSlot copies the newest slot of node id into w and returns it decoded,
// without its body: one optimistic copy of the slot words validated against
// the frame's version (§1.3), the first step of [NodeStore.Read]. The body,
// inline or in a dynamic run, is neither read nor validated, so ReadSlot
// faults only the node page. It is the read of a test that needs the header
// alone, such as node existence ([Visibility.NodeExists]).
//
// It fails with [ErrInvalidNode] for an id above [MaxNodeID], an error
// wrapping [ErrCorrupt] for a slot that fails [DecodeNodeSlot], ctx's error,
// and the page cache's errors. ctx is checked by the page fault, before any
// page is read.
func (s *NodeStore) ReadSlot(ctx context.Context, id uint64, w *[NodeSlotWords]uint64) (NodeSlot, error) {
	var sl NodeSlot
	if err := s.readSlotTo(ctx, id, w, &sl); err != nil {
		return NodeSlot{}, err
	}
	return sl, nil
}

// readSlotTo is [NodeStore.ReadSlot] decoding into *sl
// ([decodeNodeSlotTo]). It has no ctx.Err check of its own: the page fault
// checks ctx before it reads (task 3604).
func (s *NodeStore) readSlotTo(ctx context.Context, id uint64, w *[NodeSlotWords]uint64, sl *NodeSlot) error {
	_, err := s.readSlotSection(ctx, nil, id, w, sl)
	return err
}

// readSlotSection is [NodeStore.readSlotTo], through ring r when r is not nil,
// returning the optimistic section of the copy, for [NodeStore.runTied].
func (s *NodeStore) readSlotSection(ctx context.Context, r *pagecache.Ring, id uint64, w *[NodeSlotWords]uint64, sl *NodeSlot) (copySection, error) {
	page, slot, ok := NodeLocation(id)
	if !ok {
		return copySection{}, fmt.Errorf("%w: node id %d above %d", ErrInvalidNode, id, uint64(MaxNodeID))
	}
	sc, err := s.io.copyWordsSection(ctx, r, pagefile.FileKindNodes, page, nil, slotWord(slot), w[:])
	if err != nil {
		return copySection{}, err
	}
	return sc, decodeNodeSlotTo(w, sl)
}

// headStampedBy reports whether the newest version of node id is still a
// version of the uncommitted transaction whose stamp is stamp.
//
// It is the check of a read of the committed version V that such a transaction
// T replaced. Rollback undoes T's records newest first, so V is the newest
// version again only when every version T wrote of the node is undone, and no
// later version carries T's stamp: a txid is never used again. While the head
// has T's stamp, V has therefore not been the head since T replaced it, and
// nothing has rewritten V's run in place. New versions written by T do not
// matter (rmp #3944). A stamp rewritten to a commit timestamp (§7.4) answers
// false; the caller walks again and finds T committed.
func (s *NodeStore) headStampedBy(ctx context.Context, id, stamp uint64) (bool, error) {
	page, slot, ok := NodeLocation(id)
	if !ok {
		return false, fmt.Errorf("%w: node id %d above %d", ErrInvalidNode, id, uint64(MaxNodeID))
	}
	return s.io.stampedBy(ctx, pagefile.FileKindNodes, page, slotWord(slot), stamp)
}

// slotUnchanged reports whether the slot of node id still holds the words w:
// one optimistic copy into check, through ring r when r is not nil, compared
// with w. The slot may have changed and been restored since w was copied: a
// write and its rollback leave the slot equal.
func (s *NodeStore) slotUnchanged(ctx context.Context, r *pagecache.Ring, id uint64, w, check *[NodeSlotWords]uint64) (bool, error) {
	page, slot, ok := NodeLocation(id)
	if !ok {
		return false, fmt.Errorf("%w: node id %d above %d", ErrInvalidNode, id, uint64(MaxNodeID))
	}
	if err := s.io.copyWordsVia(ctx, r, pagefile.FileKindNodes, page, nil, slotWord(slot), check[:]); err != nil {
		return false, err
	}
	return *check == *w, nil
}

// noLabels reports whether a body of descriptor d has an empty inline label
// list, which the descriptor alone establishes (§8.2 labelCount).
func noLabels(d NodeDescriptor) bool {
	return d.LabelCount == 0 && d.Flags&BodyLabelsChain == 0
}

// VersionBody returns the body of the older node version described by the
// before-image img (an UPDATE record's image decoded with [DecodeNodeImage])
// of node id: the image's own copy when it carries one, else the run its
// dynRef names, which a write that moved the body leaves untouched until purge
// (§10.1). The run is copied into buf as [NodeStore.Read] copies it; the
// returned bytes alias img or buf.
//
// The run holds the version's body only while the write that replaced the
// version stands: once that write is rolled back the version is the newest
// again, and a later write may rewrite the run in place. A caller that has not
// established that the replacing write is committed must check afterwards that
// the node's newest version is still one of that write's transaction
// ([NodeStore.headStampedBy]), and walk again when it is not, whatever
// VersionBody returned (rmp #3940).
func (s *NodeStore) VersionBody(ctx context.Context, id uint64, img *NodeImage, buf *NodeBuffer) ([]byte, error) {
	if img.HasBody || !img.Slot.Header.InUse() {
		return img.Body, nil
	}
	n := int(img.Slot.Desc.BodyBytes)
	if _, _, err := s.readRun(ctx, nil, id, img.Slot.DynRef, n, n, buf); err != nil {
		return nil, err
	}
	return buf.runBody(n), nil
}

// NodeUpdate is the new version of a node that a [NodePlan] describes. The
// stamp, cid and undo pointer of the new header are set by [NodeStore.Write];
// FlagInUse, FlagInserted and FlagHasDyn are derived.
//
// A NodeUpdate is a plain value owned by its [NodeWrite]; it is not safe for
// concurrent use.
type NodeUpdate struct {
	// Body is the new body ([AppendNodeBody]); it must not alias the current
	// record's body.
	Body []byte
	// Desc is the descriptor [AppendNodeBody] returned with Body.
	Desc NodeDescriptor
	// Flags are the new version's FlagDeleted and FlagHasDense.
	Flags Flags
	// Epoch is the epoch of a record created in a free slot
	// ([NextEpoch] of the free slot's epoch, §7.5); an existing record keeps
	// its epoch.
	Epoch uint32
	// UndoFlags adds [undo.FlagPurgeAction] when purge has work beyond what
	// the write derives (an index entry or an overflow chain made stale).
	UndoFlags undo.Flags
}

// NodePlan computes the new version of a node from its current version cur
// (a free slot when cur.InUse() is false) and stores it in next. It runs
// holding no latch, and runs again when the node changed before its page was
// latched, so it must not have effects that a second run would repeat. It
// returns an error to abandon the write (for example a write conflict, task
// 3426); [NodeStore.Write] then returns that error unchanged.
//
// The record the plan sees is exactly the record the write replaces: Write
// latches the page and checks that the slot is unchanged since the copy it
// gave the plan, so a claim or conflict check made in the plan holds under the
// latch.
type NodePlan func(cur *NodeRecord, next *NodeUpdate) error

// NodeWrite is the per-transaction working memory of [NodeStore.Write]: the
// copy of the current version, the before-image, the run and op buffers and
// the WAL credits. It is about 50 KiB; a transaction keeps one and reuses it.
//
// A NodeWrite is owned by the goroutine of its transaction; it is not safe for
// concurrent use.
type NodeWrite struct {
	// Tx is the writing transaction's undo side (its stream and txid).
	Tx *undo.Tx
	// CID is the write sequence of this write inside the transaction.
	CID uint32

	cur       NodeBuffer
	next      NodeUpdate
	space     runSpace
	run       runScratch
	credits   wal.Credits
	img       []byte
	bodyBuf   []byte
	adjBuf    []byte
	slot      [NodeSlotWords]uint64
	slotBytes [NodeSlotBytes]byte
	ops       [3]wal.OpBuffer
	changes   [3]pagecache.PageChange
	pins      [2]heldPin
}

// BodyBuffer returns an empty buffer of [MaxNodeBodyBytes] capacity for a
// plan to build the new body in ([AppendNodeBody]); it aliases neither the
// current record nor [NodeWrite.AdjBuffer]. It is allocated once per
// NodeWrite.
func (w *NodeWrite) BodyBuffer() []byte {
	if w.bodyBuf == nil {
		w.bodyBuf = make([]byte, 0, MaxNodeBodyBytes)
	}
	return w.bodyBuf[:0]
}

// AdjBuffer returns an empty buffer of [MaxNodeBodyBytes] capacity for a plan
// to build a changed adjacency section in ([InsertAdjEntry] and the other
// mutators); it aliases neither the current record nor
// [NodeWrite.BodyBuffer]. It is allocated once per NodeWrite.
func (w *NodeWrite) AdjBuffer() []byte {
	if w.adjBuf == nil {
		w.adjBuf = make([]byte, 0, MaxNodeBodyBytes)
	}
	return w.adjBuf[:0]
}

// nodeMode is where a write puts the new body.
type nodeMode uint8

const (
	// modeInline: the body fits the slot.
	modeInline nodeMode = iota
	// modeInPlace: the body is rewritten in the current run.
	modeInPlace
	// modeNewRun: the body goes to a new run.
	modeNewRun
)

// nodeLayout is the decided shape of one write.
type nodeLayout struct {
	flags undo.Flags
	epoch uint32
	mode  nodeMode
	// coalesce: the write rewrites, in place and with no new undo record, a
	// version its transaction wrote in the same statement (D570).
	coalesce bool
}

// coalescible reports whether a write of layout l over cur may rewrite cur in
// place with no new undo record (sprint decision D570): cur is a live version
// the writer wrote in the same statement — same txid and same cid, so the undo
// record cur names already holds the before-image every reader at a later cid,
// statement rollback and transaction rollback need (cid visibility, §13.7) —
// and the rewrite leaves nothing behind that only a dropped intermediate
// version referenced: the body stays inline or in the same run, cur names no
// overflow chain, and the plan reports no purge work (FlagPurgeAction: a stale
// index entry or chain) and no delete. A version of an earlier statement keeps
// its before-image.
func (s *NodeStore) coalescible(w *NodeWrite, cur *NodeRecord, l *nodeLayout) (bool, error) {
	h := cur.Slot.Header
	switch {
	case !cur.InUse(), h.Has(FlagDeleted), w.next.Flags&FlagDeleted != 0, w.next.UndoFlags != 0,
		h.Stamp != w.Tx.TxID(), h.CID != w.CID, h.UndoPtr.IsNull():
		return false, nil
	case l.mode == modeInline && h.Flags&FlagHasDyn != 0, l.mode == modeNewRun:
		return false, nil
	}
	nb, err := cur.Parse(s.entryBytes)
	if err != nil {
		return false, err
	}
	if _, ok := nb.LabelChain(); ok {
		return false, nil
	}
	if _, ok := nb.PropsChain(); ok {
		return false, nil
	}
	it := NewPropIter(nb.PropBlock())
	for it.Next() {
		if it.Entry().OutOfLine {
			return false, nil
		}
	}
	return true, it.Err()
}

// layout validates next against cur and decides the body placement, the
// before-image form and the undo flags.
func layout(cur *NodeRecord, next *NodeUpdate) (nodeLayout, error) {
	n := len(next.Body)
	switch {
	case n != int(next.Desc.BodyBytes) || n < NodeBodyHeaderBytes || n > MaxNodeBodyBytes:
		return nodeLayout{}, fmt.Errorf("%w: new body of %d bytes, descriptor %d", ErrInvalidNode, n, next.Desc.BodyBytes)
	case next.Desc.Flags&^bodyFlagsKnown != 0:
		return nodeLayout{}, fmt.Errorf("%w: body flags %#x", ErrInvalidNode, uint16(next.Desc.Flags))
	case next.Flags&^(FlagDeleted|FlagHasDense) != 0:
		return nodeLayout{}, fmt.Errorf("%w: header flags %#x set by a plan", ErrInvalidNode, uint8(next.Flags))
	case next.UndoFlags&^undo.FlagPurgeAction != 0:
		return nodeLayout{}, fmt.Errorf("%w: undo flags %#x set by a plan", ErrInvalidNode, uint8(next.UndoFlags))
	case !cur.InUse() && next.Epoch != NextEpoch(cur.Slot.Header.Epoch):
		// §7.5: a free slot keeps its epoch; the record created in it takes
		// the next one, so caches keyed on (id, epoch) see the reuse.
		return nodeLayout{}, fmt.Errorf("%w: epoch %d in a free slot of epoch %d", ErrInvalidNode, next.Epoch, cur.Slot.Header.Epoch)
	}
	l := nodeLayout{flags: next.UndoFlags, epoch: cur.Slot.Header.Epoch}
	curDyn := cur.Slot.Header.Flags&FlagHasDyn != 0
	switch {
	case n <= NodeInlineBodyBytes:
		l.mode = modeInline
	case curDyn && RunUnits(n) <= cur.RunUnits &&
		NodeImageBytes(cur.Slot.Desc, cur.Slot.Header.Flags, true) <= undo.MaxImageBytes:
		l.mode = modeInPlace
	default:
		l.mode = modeNewRun
	}
	if !cur.InUse() {
		l.flags |= undo.FlagInserted
		l.epoch = next.Epoch
	}
	if next.Flags&FlagDeleted != 0 && cur.Slot.Header.Flags&FlagDeleted == 0 {
		l.flags |= undo.FlagDelete | undo.FlagPurgeAction
	}
	if l.mode == modeNewRun {
		l.flags |= undo.FlagNewRun
	}
	if curDyn && l.mode != modeInPlace {
		l.flags |= undo.FlagPurgeAction // purge frees the run the body left
	}
	return l, nil
}

// creditBlockBytes bounds one block of a WRITE record: its 24-byte reference
// and either a full-page image or an op stream no longer than a page (§14.2).
const creditBlockBytes = pagefile.PageSize + 64

// Write replaces the newest version of node id with the version plan computes,
// for the transaction w.Tx, and returns the LSN of its WRITE record. One call
// is one record change (§13.3 UPDATE, §14.5 WRITE):
//
//  1. holding no latch: copy the current version ([NodeStore.Read]; the caller's
//     copy with [NodeStore.WriteOver]), run plan,
//     decide where the body goes (inline; rewritten in its run; a new run),
//     reserve the undo record ([undo.Tx.Reserve]), the place of a new run
//     (the stream's home page, an adopted OPEN page, or a fresh page) and the
//     WAL credits (§15.1, 3390 C8);
//  2. latch the node page exclusively and check that the slot is unchanged
//     (else start again at 1); latch the body's dynamic page — always after
//     the node page, a fresh page too (format §15.1 data → dynamic; FINDING
//     4650 on task 3436: a stale run reservation can still reach a page the
//     allocator hands out as fresh); for a fresh page all of this runs inside
//     [pagefile.Allocator.Alloc];
//  3. prepare the UPDATE undo record with the before-image ([AppendNodeImage]),
//     latch the space-map page when the page's space class changes, apply the
//     run, the class and the slot to the frames, and log one WRITE record
//     through [undo.Tx.LogWrite]; release the latches.
//
// The new header is stamped with w.Tx's txid, w.CID and the undo record's
// pointer; FlagInserted is set when the slot was free and FlagHasDyn when the
// body is in a run. A body that moves (to a new run or inline) leaves its old
// run untouched for older snapshots and rollback; purge frees it
// (FlagPurgeAction).
//
// A write over a version w.Tx wrote with the same cid (an earlier write of the
// same statement) is coalesced when nothing but the slot and its run would
// change (see coalescible; sprint decision D570): step 3 prepares no undo
// record, the header keeps the undo pointer and FlagInserted of the version it
// replaces, and the WRITE record carries no undo block
// ([undo.Tx.LogOverwrite]). The undo record of the statement's first write
// keeps the before-image.
//
// It returns plan's error unchanged; [ErrInvalidNode] for an update the format
// refuses; ctx's error and the errors of the page cache, allocator, undo store
// and WAL while nothing changed; and, when logging fails after a frame
// changed, the fail-stop error ([NodeStore.Err]).
func (s *NodeStore) Write(ctx context.Context, w *NodeWrite, id uint64, plan NodePlan) (int64, error) {
	return s.WriteOver(ctx, w, id, nil, plan)
}

// WriteOver is [NodeStore.Write] for a caller that has read the newest version of the node: cur is what
// [NodeStore.Read] returned for id, unchanged. The first attempt gives cur to plan and does not read the
// node again (rmp #4225). The slot is compared with cur under the page's exclusive latch, as with
// a copy that Write has made itself, so a version written since cur was read is never replaced unseen:
// Write then reads the node and runs plan again. A nil cur is Write.
//
// cur, its body included, stays valid until WriteOver returns, and is not changed by it, except that a cur in
// the memory of w itself is overwritten by a second read.
func (s *NodeStore) WriteOver(ctx context.Context, w *NodeWrite, id uint64, cur *NodeRecord, plan NodePlan) (int64, error) {
	if err := s.Err(); err != nil {
		return 0, err
	}
	if w.Tx == nil {
		return 0, fmt.Errorf("%w: node write without a transaction", ErrInvalidConfig)
	}
	page, slot, ok := NodeLocation(id)
	if !ok {
		return 0, fmt.Errorf("%w: node id %d above %d", ErrInvalidNode, id, uint64(MaxNodeID))
	}
	if cur != nil && cur.ID != id {
		return 0, fmt.Errorf("%w: a write to node %d over a version of node %d", ErrInvalidNode, id, cur.ID)
	}
	defer s.endWrite(w)
	for ; ; cur = nil {
		if cur == nil {
			var err error
			if cur, err = s.Read(ctx, id, &w.cur); err != nil {
				return 0, err
			}
		}
		w.next = NodeUpdate{}
		if err := plan(cur, &w.next); err != nil {
			return 0, err
		}
		l, err := layout(cur, &w.next)
		if err != nil {
			return 0, err
		}
		if l.coalesce, err = s.coalescible(w, cur, &l); err != nil {
			return 0, err
		}
		if err := s.prepare(ctx, w, cur, &l, page); err != nil {
			return 0, err
		}
		var lsn int64
		if l.mode == modeNewRun && w.space.fresh {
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
func (s *NodeStore) endWrite(w *NodeWrite) {
	s.dyn.unreserve(&w.space)
	for i := range w.pins {
		w.pins[i].release(&s.io)
	}
	s.wal.ReleaseCredits(&w.credits)
}

// prepare runs step 1 after the plan: before-image, undo reservation, pins,
// run place and WAL credits. It holds no latch.
func (s *NodeStore) prepare(ctx context.Context, w *NodeWrite, cur *NodeRecord, l *nodeLayout, page uint64) error {
	w.img = w.img[:0]
	blocks := int64(2) // node page, undo tail
	if l.coalesce {
		blocks = 1 // no undo record (D570)
	} else {
		if cur.InUse() {
			w.img = AppendNodeImage(w.img, cur.Slot, cur.Body, l.mode == modeInPlace)
		}
		// w.credits may be held from an earlier attempt of this write: an
		// undo page link yields them (FINDING 4652 on task 3436).
		if err := w.Tx.ReserveHolding(ctx, undo.UpdateBytes(0, len(w.img)), &w.credits); err != nil {
			return err
		}
	}
	for i := range w.pins {
		w.pins[i].release(&s.io)
	}
	f, held, err := s.io.pin(ctx, pagefile.FileKindNodes, page)
	if err != nil {
		return err
	}
	w.pins[0] = heldPin{frame: f, held: held}
	switch l.mode {
	case modeInPlace:
		runPage, _, _ := runLocation(cur.Slot.DynRef)
		f, held, err := s.io.pin(ctx, pagefile.FileKindProps, runPage)
		if err != nil {
			return err
		}
		w.pins[1] = heldPin{frame: f, held: held}
		blocks++
	case modeNewRun:
		if err := s.dyn.reserve(ctx, uint32(w.Tx.Stream()), RunUnits(len(w.next.Body)), &w.space); err != nil { //nolint:gosec // G115: stream < MaxUndoStreams
			return err
		}
		blocks += 2 // dynamic page, space map
	}
	need := blocks*creditBlockBytes + 64 + wal.PagedHeaderSize - w.credits.Bytes()
	if need > 0 {
		return s.wal.AcquireCredits(ctx, &w.credits, need)
	}
	return nil
}

// logSlot records in w.ops[0] the PUT ops that turn the words old, which slot held under the page's exclusive
// latch, into w.slot: one for each stretch of words that differ, as [DynStore.storeChangedRun] does (rmp #4230).
//
// Redo applies them to the page as the record met it, so it finds the words left out there already. One word can
// differ in a page without a record: a stamp, rewritten from a txid to its commit timestamp (format §7.4). It is
// never left out by mistake, because the new stamp is the txid of the writer: old holds that only in a version the
// writer wrote and logged itself, and no stamp of a transaction in flight is rewritten.
func (w *NodeWrite) logSlot(slot int, old *[NodeSlotWords]uint64) {
	sb := wordsToBytes(w.slotBytes[:0], w.slot[:], NodeSlotBytes)
	for i := 0; i < NodeSlotWords; i++ {
		from := i
		for i < NodeSlotWords && old[i] != w.slot[i] {
			i++
		}
		if i > from {
			w.ops[0].Put(uint16(NodeSlotOffset(slot)+8*from), sb[8*from:8*i]) //nolint:gosec // G115: slot offset < PageSize
		}
	}
}

// writeFresh runs the latched part of a write whose body goes to a fresh
// dynamic page inside the allocator's apply step, so the page's INIT, its
// space-map MAP_SET and the node change are one WRITE record (§6, §14.5).
// writeLatched binds the fresh page after it latched the node page.
func (s *NodeStore) writeFresh(ctx context.Context, w *NodeWrite, cur *NodeRecord, l *nodeLayout, page uint64, slot int) (int64, error) {
	var lsn int64
	stream := uint32(w.Tx.Stream()) //nolint:gosec // G115: stream < MaxUndoStreams
	dynPage, err := s.dyn.alloc.Alloc(ctx, stream, func(al pagefile.Allocation) error {
		// Make the space-map page resident while holding nothing (§15.1).
		if _, err := s.io.pager.Fault(ctx, pagefile.FileKindProps, al.MapPage); err != nil {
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

// writeLatched runs steps 2 and 3 of [NodeStore.Write]. fresh reports a body
// that goes to the fresh dynamic page w.space.page (writeFresh, inside its
// allocation): writeLatched binds it with pagecache.Pager.NewPage after it
// latched the node page, the one order every path follows (§15.1: data page,
// then dynamic page; FINDING 4650 on task 3436). The NewPage wait for a frame
// happens under the node latch, as the fault of an existing dynamic page
// does. Every latch is released on every path.
func (s *NodeStore) writeLatched(ctx context.Context, w *NodeWrite, cur *NodeRecord, l *nodeLayout,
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
	nf, err := s.io.latchX(ctx, pagefile.FileKindNodes, page)
	if err != nil {
		return 0, err
	}
	defer frames.ExclusiveRelease(nf)
	defer release()
	var now [NodeSlotWords]uint64
	s.io.arena.CopyWords(nf, slotWord(slot), now[:])
	if now != cur.words {
		return 0, errRetry
	}
	var hw [4]uint64
	s.io.arena.CopyWords(nf, 0, hw[:])
	if pagefile.HeaderFromWords(hw).Type != pagefile.PageTypeNodeRecords {
		return 0, &pagefile.CorruptError{File: pagefile.FileKindNodes, Page: page, Reason: "node page has another page type"}
	}

	// The body's dynamic page, latched after the node page (§15.1).
	body := w.next.Body
	var dh dynHead
	var rh runHeader
	var runUnit int
	switch l.mode {
	case modeNewRun:
		if fresh {
			df, err = s.io.pager.NewPage(ctx, pagefile.FileKindProps, w.space.page)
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
	case modeInPlace:
		df, dh, rh, err = s.dyn.latchRun(ctx, cur.Slot.DynRef, cur.ID, OwnerNode)
		if err != nil {
			df = pagecache.UnmappedFrame
			return 0, err
		}
		_, runUnit, _ = runLocation(cur.Slot.DynRef)
	}

	// The space class after a new run, read as a hint before the undo
	// record; SetSpaceClass re-reads it under the map page's latch.
	var want pagefile.SpaceCode
	needMap := false
	if l.mode == modeNewRun {
		free := DynUnitsPerPage - RunUnits(len(body))
		if !fresh {
			free = dh.bm.freeUnits() - RunUnits(len(body))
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
		ptr, err = tx.PrepareUpdate(ctx, &undo.Update{
			TargetKind: undo.TargetNode,
			TargetID:   cur.ID,
			PrevHeader: cur.Slot.Header.Words(),
			Image:      w.img,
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
	changes := w.changes[:0]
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
	var ref PagePtr
	switch l.mode {
	case modeNewRun:
		s.logger.BeginChange(df)
		ref, _ = s.dyn.applyNewRun(df, w.space.page, &dh, fresh, w.space.first, cur.ID, OwnerNode, body, &w.run, &w.ops[1])
		h.Flags |= FlagHasDyn
	case modeInPlace:
		s.logger.BeginChange(df)
		s.dyn.applyRewrite(df, runUnit, rh, body, &w.run, &w.ops[1])
		ref = cur.Slot.DynRef
		h.Flags |= FlagHasDyn
	}
	encodeNodeSlot(&w.slot, h, w.next.Desc, body, ref)
	s.logger.BeginChange(nf)
	s.io.arena.StoreWords(nf, slotWord(slot), w.slot[:])
	w.logSlot(slot, &now)

	nodeOps, oerr := w.ops[0].Bytes()
	changes = append(changes, pagecache.PageChange{Frame: nf, Ops: nodeOps})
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
