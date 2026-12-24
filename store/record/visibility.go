package record

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Record visibility (sprint 382 task 3425, catalogue need N42;
// docs/storage-format-v1.md §7.2, §7.4, §15.5, §15.7; undo design §1, §2.4,
// §4.3, §5; gap analysis §13.7; decisions D1a, D8b, D9a).
//
// The newest version of every versioned record is in place (D1a); each older
// version is the before-image of the UPDATE undo record its successor's undo
// pointer names. A reader at snapshot s resolves the head's stamp through the
// commit-status table ([mvcc.CommitStatus.StampTS]) and decides with the
// current engine's own predicate ([mvcc.Visible]), plus the statement rule for
// its own writes: an own version is visible iff its cid is below the cid the
// reader captured (§13.7, PostgreSQL CommandId, HeapTupleSatisfiesMVCC). When
// the head is not visible the reader steps to the version the undo record
// holds, and so on, until a visible version, an INSERTED version (its
// predecessor is absent), or a free slot.
//
//   - Node: the slot, its body and therefore its inline adjacency block — both
//     directions, OUT, LOOP and IN — are one version (D8b).
//   - Dense entry: each entry of a dense sub-tree is a record with its own
//     header; whether a (node, type) is dense at s is read from the node
//     version visible at s, never from the tree (a sparse → dense move keeps
//     the copied entries' stamps and marks them INSERTED).
//   - Relationship: the slot and its body.
//   - Properties live in the node or relationship body and share its version;
//     schema records and user keys resolve through [Visibility.Resolve].
//
// Deletions are delete stamps (FlagDeleted) until purge: a visible delete
// stamp means the record does not exist at s, while a reader that cannot see
// it steps to the live version before it.
//
// # Chain order (termination and corruption)
//
// Writers overwrite only versions visible to them (first-updater-wins), so
// along a chain the versions descend by (commit ts, cid): a version's
// predecessor is an earlier write of the same transaction (smaller or equal
// cid) or a committed version with a smaller commit timestamp. Equal
// (commit ts, cid) is an earlier write of the same statement: a statement may
// write one record several times, and every write stamps the statement's cid.
// Such versions are ordered by the position of their UPDATE undo records in
// the transaction's undo stream, (page sequence, offset)
// ([undo.Record.PageSeq]), which strictly increases in append order; the raw
// undo pointer does not, because purged undo pages are reused at lower page
// numbers (task 3503, decision 5105). The walk checks both orders at every
// step; a violation is [ErrCorrupt]. Every chain therefore ends after finitely
// many steps without an arbitrary cap, and a stale or cyclic pointer fails
// stop instead of looping or answering with a wrong version.
//
// The walk follows an undo pointer only while the purge horizon protects it:
// a version a registered snapshot cannot see was written by a transaction not
// yet purged (undo design §4.3).

// Target names the record a version chain belongs to, as its UPDATE undo
// records name it (§13.3): the target kind, the target id (node or
// relationship id; the owning node for a dense entry; 0 otherwise) and the
// key (dense, schema and user-key records).
//
// Target is a plain value; Key must not be modified while it is in use.
type Target struct {
	// Key is the record key; nil for node and relationship records.
	Key []byte
	// ID is the target id.
	ID uint64
	// Kind is the undo target kind.
	Kind undo.TargetKind
}

// Version is the version of a record visible at a snapshot, as
// [Visibility.Resolve] found it.
//
// A Version is a read-only view; Image aliases the [VisBuffer] it was
// resolved with and stays valid until that buffer's next use.
type Version struct {
	// Image is the before-image of the visible version when it is older than
	// the newest (Older): the UPDATE record's image, laid out per target kind
	// (§13.3). Empty otherwise.
	Image []byte
	// Header is the visible version's header; zero when no version is visible.
	Header Header
	// Older reports that the visible version is not the newest one: Header is
	// the prevHeader of the UPDATE record whose Image holds the version.
	Older bool
	// Exists reports that the record exists at the snapshot: a visible
	// version that is in use and not a delete stamp.
	Exists bool
	// revertibleBy is the stamp of the write that replaced this older version
	// when that write was not seen committed, else 0: its rollback would make
	// this version the newest again ([NodeStore.VersionBody]).
	revertibleBy uint64
}

// VisibilityConfig configures [NewVisibility].
//
// A VisibilityConfig is a plain value; NewVisibility keeps the pointers.
type VisibilityConfig struct {
	// Status is the commit-status table; required.
	Status *mvcc.CommitStatus
	// Undo is the undo store; required.
	Undo *undo.Store
	// Horizon is the reader horizon. When set, a chain walk of a snapshot
	// bound to a reader ([mvcc.Snapshot.WithSlot]) that fails after the reader
	// was revoked returns mvcc.ErrSnapshotTooOld instead of a corruption
	// error, and leaves the undo store healthy (task 3560). Nil disables the
	// check.
	Horizon *mvcc.Horizon
	// Nodes is the node store; nil refuses node reads with ErrInvalidConfig.
	Nodes *NodeStore
	// Rels is the relationship store; nil refuses relationship reads.
	Rels *RelStore
	// Dense is the dense adjacency store; nil refuses dense-entry reads.
	Dense *DenseStore
	// Chains reads chained node and relationship property blocks for index
	// rechecks; nil refuses them with ErrNoChainStore.
	Chains *ChainStore
}

// Visibility resolves record versions at a reader's snapshot.
//
// Visibility holds no mutable state and is safe for concurrent use by any
// number of goroutines; each goroutine passes its own [VisBuffer].
type Visibility struct {
	status  *mvcc.CommitStatus
	undo    *undo.Store
	horizon *mvcc.Horizon
	nodes   *NodeStore
	rels    *RelStore
	dense   *DenseStore
	chains  *ChainStore
	// beforeUndoRead is a test seam (task 3560, export_test.go): when set, a
	// chain step calls it with the step's target after it resolved the stamp
	// and before it reads the undo record. Nil in production: one atomic load.
	beforeUndoRead atomic.Pointer[func(Target)]
}

// NewVisibility returns the visibility resolver over cfg. It fails with an
// error wrapping [ErrInvalidConfig] when Status or Undo is missing.
func NewVisibility(cfg VisibilityConfig) (*Visibility, error) {
	if cfg.Status == nil || cfg.Undo == nil {
		return nil, fmt.Errorf("%w: visibility needs the commit-status table and the undo store", ErrInvalidConfig)
	}
	return &Visibility{status: cfg.Status, undo: cfg.Undo, horizon: cfg.Horizon, nodes: cfg.Nodes, rels: cfg.Rels, dense: cfg.Dense, chains: cfg.Chains}, nil
}

// VisBuffer is the goroutine-local memory of visibility resolution: the undo
// record copy (about 32 KiB) and, allocated on first use and kept afterwards,
// a node buffer, a relationship buffer and a chained property block. Callers
// pool it (sync.Pool) and reuse it across reads, which keeps the steady state
// free of allocations.
//
// A VisBuffer is owned by one goroutine at a time; it is not safe for
// concurrent use. The zero value is ready to use.
type VisBuffer struct {
	undo  undo.ReadBuffer
	rec   undo.Record
	node  *NodeBuffer
	rel   *RelBuffer
	view  NodeView
	props []byte
	slot  [NodeSlotWords]uint64 // the slot copy of [Visibility.NodeExists] and [Visibility.NodeLabels]
	rslot [RelSlotWords]uint64  // the slot copy of [Visibility.RelType]
	key   [DenseKeyBytes]byte   // the record key of [Visibility.DenseVersion]
	walks *walkMemo             // where long chain walks ended; nil until the first one
}

// nodeBuf returns b's node buffer, allocating it on first use.
func (b *VisBuffer) nodeBuf() *NodeBuffer {
	if b.node == nil {
		b.node = new(NodeBuffer)
	}
	return b.node
}

// relBuf returns b's relationship buffer, allocating it on first use.
func (b *VisBuffer) relBuf() *RelBuffer {
	if b.rel == nil {
		b.rel = new(RelBuffer)
	}
	return b.rel
}

// walkMemo remembers where the chain walks of one [VisBuffer] ended, so that a
// record many transactions changed after a snapshot is not walked again for every
// row that reads it (rmp #4003). It holds node and relationship versions only.
//
// An entry never becomes stale. It is kept only when the version that replaced
// the remembered one is committed and invisible to the snapshot: versions are
// added at the head of a chain and a committed one is never removed from between
// two others while a reader needs the older, so every later walk at an equal
// snapshot ends at the same version. A snapshot is equal in every field, its
// transaction, its write sequence and its reader's horizon slot included.
//
// Bounds: a walk shorter than walkMemoMinSteps is not remembered, so a record
// with few newer versions costs nothing more; one entry per slot, chosen by id,
// the later walk replacing the earlier one; an image is at most one undo record,
// under a page.
//
// A walkMemo belongs to its VisBuffer and is not safe for concurrent use.
type walkMemo [walkMemoSlots]walkEnd

const (
	walkMemoSlots    = 16
	walkMemoMinSteps = 4
)

// walkEnd is one remembered walk: the version of record (kind, id) visible at
// snap. A zero kind marks an unused entry.
type walkEnd struct {
	image  []byte // the entry's own copy
	header Header
	snap   mvcc.Snapshot
	id     uint64
	kind   undo.TargetKind
}

// recall returns the version a walk of t at s ended at, when b remembers one.
func (b *VisBuffer) recall(t Target, s mvcc.Snapshot) (Version, bool) {
	if b.walks == nil || t.Key != nil {
		return Version{}, false
	}
	e := &b.walks[t.ID%walkMemoSlots]
	if e.kind != t.Kind || e.id != t.ID || e.snap != s {
		return Version{}, false
	}
	return Version{Image: e.image, Header: e.header, Older: true, Exists: true}, true
}

// remember records that a walk of t at s ended at ver, an older version that
// exists; it copies the image, which aliases b's undo record.
func (b *VisBuffer) remember(t Target, s mvcc.Snapshot, ver *Version) {
	if b.walks == nil {
		b.walks = new(walkMemo)
	}
	e := &b.walks[t.ID%walkMemoSlots]
	e.image = append(e.image[:0], ver.Image...)
	e.header, e.snap, e.id, e.kind = ver.Header, s, t.ID, t.Kind
}

// NodeView is the version of a node visible at a snapshot: its slot and its
// body. Body aliases the [VisBuffer] (or the [NodeBuffer] of the record it was
// resolved from) and stays valid until that buffer's next use.
//
// A NodeView is a read-only view; it is safe for concurrent reads while its
// buffer is not reused.
type NodeView struct {
	// Body is the node body.
	Body []byte
	// ID is the node id.
	ID uint64
	// Slot is the version's slot: header, descriptor and dynRef.
	Slot NodeSlot
}

// Parse validates and returns the body view for entries of entryBytes
// ([NodeStore.EntryBytes]).
func (n *NodeView) Parse(entryBytes int) (NodeBody, error) {
	return ParseNodeBody(n.Slot.Desc, n.Body, entryBytes, n.ID)
}

// Sees reports whether the version with header h is visible to s by its
// header alone: the stamp resolved through the commit-status table, own
// versions by cid. A free slot is never visible. A stamp naming a txid never
// minted returns an error wrapping [ErrCorrupt].
func (v *Visibility) Sees(h Header, s mvcc.Snapshot) (bool, error) {
	if !h.InUse() {
		return false, nil
	}
	ts, err := v.status.StampTS(h.Stamp, s.TxID)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	return s.SeesTS(ts, h.CID), nil
}

// Resolve walks the version chain of target t whose newest version has header
// h and returns the version visible to s (see visibility.go). It reads undo
// records into b; the returned Image aliases b. Every pointer it follows is
// checked against the version that names it — undo record kind, owner (the
// stamp's txid, or the txid the commit-ts index names for a rewritten stamp),
// target, key and cid — and every predecessor against the chain order; a
// mismatch returns an error wrapping [ErrCorrupt] (the undo store fail-stops
// on its own checks). Resolve waits only on latches and page I/O, honouring
// ctx; it allocates nothing on the hot path. The end of a long walk is
// remembered in b, and a later walk of the same record at an equal snapshot ends
// there without reading the chain again ([walkMemo]).
//
// A reader that has been revoked no longer holds the purge horizon, so purge
// may forget a writer and free and reuse its undo page between the step that
// resolved the writer's stamp and the read of its undo record. When s is bound
// to a reader ([mvcc.Snapshot.WithSlot]) and that reader is revoked, a failed
// walk therefore returns mvcc.ErrSnapshotTooOld, and the undo store does not
// fail (task 3560); ctx's errors and an already failed undo store are returned
// as they are.
func (v *Visibility) Resolve(ctx context.Context, h Header, t Target, s mvcc.Snapshot, b *VisBuffer) (Version, error) {
	return v.resolveVisit(ctx, h, t, s, b, nil)
}

// errVisited ends a walk whose visitor has seen enough.
var errVisited = errors.New("record: version walk ended by its visitor")

// resolveVisit is [Visibility.Resolve] that calls visit, when it is not nil, with the header
// of each version newer than the visible one, the newest first. The walk ends with
// errVisited when visit returns false. A walk with a visitor reads every version: it
// neither uses nor changes the memo of b.
func (v *Visibility) resolveVisit(ctx context.Context, h Header, t Target, s mvcc.Snapshot, b *VisBuffer, visit func(Header) bool) (Version, error) {
	ver, err := v.resolve(ctx, h, t, s, b, visit)
	if err != nil && v.horizon != nil && !errors.Is(err, mvcc.ErrSnapshotTooOld) && !errors.Is(err, undo.ErrFailed) &&
		ctx.Err() == nil && v.horizon.SnapshotRevoked(s) {
		return Version{}, mvcc.ErrSnapshotTooOld
	}
	return ver, err
}

// resolve is [Visibility.Resolve] without the revoked-reader translation.
func (v *Visibility) resolve(ctx context.Context, h Header, t Target, s mvcc.Snapshot, b *VisBuffer, visit func(Header) bool) (Version, error) {
	var (
		older        bool
		prevTS       uint64
		prevCID      uint32
		prevAssigned bool
		// sameStmt reports that h has the (commit ts, cid) of its successor;
		// prevSeq and prevOff locate the successor's UPDATE undo record.
		sameStmt bool
		prevSeq  uint64
		prevOff  uint16
		// prevStamp is the successor's raw stamp; prevOwn reports that it
		// named a transaction (it was not a commit timestamp).
		prevStamp uint64
		prevOwn   bool
		steps     int // undo records read
	)
	for {
		if !h.InUse() {
			return Version{Older: older}, nil
		}
		ts, err := v.status.StampTS(h.Stamp, s.TxID)
		if err != nil {
			return Version{}, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if prevAssigned {
			if prevOwn && h.Uncommitted() && mvcc.SameTx(prevStamp, h.Stamp) {
				// Two versions written by one transaction. Its status may move
				// on between the two StampTS calls — ABORTING to ABORTED while
				// its rollback runs, ACTIVE to COMMITTED — so the mapped
				// timestamps can differ; within one writer the order is the
				// write sequence alone.
				if h.CID > prevCID {
					return Version{}, corrupt("version chain out of order: an older version of one writer has a later cid")
				}
				sameStmt = h.CID == prevCID
			} else {
				if err := chainOrder(prevTS, prevCID, ts, h.CID); err != nil {
					return Version{}, err
				}
				sameStmt = ts == prevTS && h.CID == prevCID
			}
		}
		if s.SeesTS(ts, h.CID) {
			ver := Version{Header: h, Older: older, Exists: !h.Has(FlagDeleted)}
			if older {
				ver.Image = b.rec.Image
				if prevTS >= mvcc.TxIDBase {
					ver.revertibleBy = prevStamp
				} else if steps >= walkMemoMinSteps && ver.Exists && t.Key == nil && visit == nil {
					b.remember(t, s, &ver)
				}
			}
			return ver, nil
		}
		if visit != nil && !visit(h) {
			return Version{}, errVisited
		}
		if h.Has(FlagInserted) {
			return Version{Older: older}, nil // the predecessor is absent
		}
		if h.UndoPtr.IsNull() {
			return Version{}, corrupt("version invisible to a snapshot has no older version")
		}
		if err := ctx.Err(); err != nil {
			return Version{}, err
		}
		if steps == 0 && visit == nil {
			if ver, ok := b.recall(t, s); ok {
				if v.horizon != nil && v.horizon.SnapshotRevoked(s) {
					return Version{}, mvcc.ErrSnapshotTooOld // as the walk would report it
				}
				return ver, nil
			}
		}
		steps++
		if f := v.beforeUndoRead.Load(); f != nil {
			(*f)(t)
		}
		want := undo.Expect{Kind: undo.KindUpdate, TargetKind: t.Kind, TargetID: t.ID, Horizon: v.horizon, Reader: s}
		if h.Uncommitted() {
			want.TxID = h.Stamp
		}
		rec, err := v.undo.Read(ctx, h.UndoPtr, want, &b.undo)
		if err != nil {
			return Version{}, err
		}
		if sameStmt {
			if err := undoOrder(prevSeq, prevOff, rec.PageSeq, rec.Ptr.Offset()); err != nil {
				return Version{}, err
			}
		}
		if !h.Uncommitted() {
			// A rewritten stamp (§7.4): the owner is checked through the
			// commit-ts index while the writer's entry is unpurged.
			if txid, ok := v.status.TxIDOf(h.Stamp); ok && !mvcc.SameTx(txid, rec.TxID) {
				return Version{}, corrupt("undo record owner does not match the rewritten stamp")
			}
		}
		switch {
		case rec.CID != h.CID:
			return Version{}, corrupt("undo record cid does not match the version that names it")
		case rec.Flags&undo.FlagInserted != 0:
			return Version{}, corrupt("insert undo record named by a version that is not INSERTED")
		case t.Key != nil && !bytes.Equal(rec.Key, t.Key):
			return Version{}, corrupt("undo record key does not match the chain link")
		}
		b.rec = rec
		prevTS, prevCID, prevAssigned = ts, h.CID, true
		prevStamp, prevOwn = h.Stamp, h.Uncommitted()
		prevSeq, prevOff = rec.PageSeq, rec.Ptr.Offset()
		h = HeaderFromWords(rec.PrevHeader)
		if err := h.Validate(); err != nil {
			return Version{}, err
		}
		older = true
	}
}

// chainOrder checks that the version (ts, cid) may precede the version
// (prevTS, prevCID) in a chain: both mapped by [mvcc.CommitStatus.StampTS].
// Equal (ts, cid) is accepted here; [undoOrder] then orders the two versions.
func chainOrder(prevTS uint64, prevCID uint32, ts uint64, cid uint32) error {
	switch {
	case ts == prevTS:
		if cid <= prevCID {
			return nil
		}
	case prevTS >= mvcc.TxIDBase:
		// In flight, own or aborted: its writer overwrote a committed version.
		if ts < mvcc.TxIDBase {
			return nil
		}
	case ts < prevTS:
		return nil
	}
	return corrupt("version chain out of order")
}

// undoOrder checks that the UPDATE undo record at (seq, off) — page sequence
// and offset in its stream — was appended before the one at (prevSeq,
// prevOff): the order of two versions written by one statement.
func undoOrder(prevSeq uint64, prevOff uint16, seq uint64, off uint16) error {
	if seq < prevSeq || (seq == prevSeq && off < prevOff) {
		return nil
	}
	return corrupt("version chain out of order: same-statement undo record not older than its successor's")
}

// Node returns the version of node id visible to s and true, or false when
// the node does not exist at s (absent, or a visible delete stamp). It reads
// the newest version into b and walks its chain ([Visibility.NodeVersion]).
// The returned view aliases b.
func (v *Visibility) Node(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer) (*NodeView, bool, error) {
	if v.nodes == nil {
		return nil, false, fmt.Errorf("%w: visibility has no node store", ErrInvalidConfig)
	}
	rec, err := v.nodes.Read(ctx, id, b.nodeBuf())
	if err != nil {
		return nil, false, err
	}
	return v.NodeVersion(ctx, rec, s, b)
}

// NodeVersion returns the version visible to s of the node whose newest
// version rec holds ([NodeStore.Read]) and true, or false when the node does
// not exist at s. When rec itself is visible the view aliases rec's buffer;
// an older version's body is the image's copy or the run its dynRef names
// ([NodeStore.VersionBody]), read into b. When the write that replaced that
// version may have been rolled back while its run was read, NodeVersion reads
// the node's newest version into b and walks again.
func (v *Visibility) NodeVersion(ctx context.Context, rec *NodeRecord, s mvcc.Snapshot, b *VisBuffer) (*NodeView, bool, error) {
	return v.nodeVersion(ctx, rec, s, b, nil)
}

// nodeVersion is [Visibility.NodeVersion] with a visitor ([Visibility.resolveVisit]), which
// sees the versions again when the walk begins again.
func (v *Visibility) nodeVersion(ctx context.Context, rec *NodeRecord, s mvcc.Snapshot, b *VisBuffer, visit func(Header) bool) (*NodeView, bool, error) {
	if v.nodes == nil {
		return nil, false, fmt.Errorf("%w: visibility has no node store", ErrInvalidConfig)
	}
	view := &b.view
	for {
		ver, err := v.resolveVisit(ctx, rec.Slot.Header, Target{Kind: undo.TargetNode, ID: rec.ID}, s, b, visit)
		if err != nil || !ver.Exists {
			return nil, false, err
		}
		if !ver.Older {
			*view = NodeView{Body: rec.Body, ID: rec.ID, Slot: rec.Slot}
			return view, true, nil
		}
		img, err := DecodeNodeImage(ver.Header, ver.Image)
		if err != nil {
			return nil, false, err
		}
		buf := b.nodeBuf()
		body, berr := v.nodes.VersionBody(ctx, rec.ID, &img, buf)
		if ver.revertibleBy != 0 && !img.HasBody {
			stands, err := v.nodes.headStampedBy(ctx, rec.ID, ver.revertibleBy)
			if err != nil {
				return nil, false, err
			}
			if !stands {
				if rec, err = v.nodes.Read(ctx, rec.ID, buf); err != nil {
					return nil, false, err
				}
				continue
			}
		}
		if berr != nil {
			return nil, false, berr
		}
		*view = NodeView{Body: body, ID: rec.ID, Slot: img.Slot}
		return view, true, nil
	}
}

// NodeExists reports whether node id exists at s: whether [Visibility.Node]
// would return true, decided from the header chain alone. It copies the newest
// slot ([NodeStore.ReadSlot]) and walks its chain ([Visibility.Resolve]) with
// the same rules as [Visibility.NodeVersion] — own versions by cid, a visible
// delete stamp as absence, a revoked reader as mvcc.ErrSnapshotTooOld — and
// validates an older version's undo image ([DecodeNodeImage]), but reads no
// body: neither the newest version's dynamic run nor an older version's. A
// corrupt body is therefore reported by the node's first body read, not here.
//
// It fails as NodeVersion does, and with [ErrInvalidNode] for an id above
// [MaxNodeID].
func (v *Visibility) NodeExists(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer) (bool, error) {
	if v.nodes == nil {
		return false, fmt.Errorf("%w: visibility has no node store", ErrInvalidConfig)
	}
	var sl NodeSlot
	if err := v.nodes.readSlotTo(ctx, id, &b.slot, &sl); err != nil {
		return false, err
	}
	if exists, decided := v.newestVisibility(sl.Header, s); decided {
		return exists, nil
	}
	ver, err := v.Resolve(ctx, sl.Header, Target{Kind: undo.TargetNode, ID: id}, s, b)
	if err != nil || !ver.Exists {
		return false, err
	}
	if ver.Older {
		if _, err := DecodeNodeImage(ver.Header, ver.Image); err != nil {
			return false, err
		}
	}
	return true, nil
}

// NodeExistsNewest is the part of [Visibility.NodeExists] that needs no
// version walk: it copies the newest slot of node id into w
// ([NodeStore.ReadSlot]) and decides from its header alone when it can — a
// free slot does not exist; a version visible to s exists unless its delete
// stamp is set — with exactly the outcome NodeExists returns for that slot.
// decided is false when the newest version is invisible to s or its stamp does
// not resolve: only [Visibility.Resolve] can answer then, and the caller asks
// NodeExists, which reads the slot again and walks the chain with its buffer.
// It needs no [VisBuffer], so a caller can probe with a stack-allocated w.
//
// It fails as NodeExists does when reading the slot.
func (v *Visibility) NodeExistsNewest(ctx context.Context, id uint64, s mvcc.Snapshot, w *[NodeSlotWords]uint64) (exists, decided bool, err error) {
	if v.nodes == nil {
		return false, false, fmt.Errorf("%w: visibility has no node store", ErrInvalidConfig)
	}
	var sl NodeSlot
	if _, err := v.nodes.readSlotSection(ctx, id, w, &sl); err != nil {
		return false, false, err
	}
	exists, decided = v.newestVisibility(sl.Header, s)
	return exists, decided, nil
}

// newestVisibility decides, from the header h of a record's newest version
// alone, what [Visibility.Resolve] returns for it when its first step decides:
// a free slot is absent; a version visible to s (by [mvcc.Snapshot.SeesTS] on
// its resolved stamp) is the visible version, existing unless [FlagDeleted]
// is set. decided is false otherwise — the version is invisible to s, or its
// stamp does not resolve — and the caller runs Resolve, which then returns the
// same result, error or revoked-reader translation it always has: this step
// adds no rule of its own (task 3604).
func (v *Visibility) newestVisibility(h Header, s mvcc.Snapshot) (exists, decided bool) {
	if !h.InUse() {
		return false, true
	}
	ts, err := v.status.StampTS(h.Stamp, s.TxID)
	if err != nil || !s.SeesTS(ts, h.CID) {
		return false, false
	}
	return !h.Has(FlagDeleted), true
}

// NodeLabels returns the label list of the version of node id visible to s
// and true, or false when the node does not exist at s: the labels
// [Visibility.Node] followed by [NodeView.Parse] would yield, without reading
// the rest of the body. It copies the newest slot ([NodeStore.ReadSlot]) and
// walks its chain ([Visibility.Resolve]) with the rules of
// [Visibility.NodeVersion]; the labels are then read from the version's body
// prefix only:
//
//   - newest version without labels (labelCount 0, no chain): from the
//     descriptor alone;
//   - newest version, inline body: from the slot words just copied;
//   - newest version, body in a dynamic run: the run's label prefix, then the
//     slot is checked again and the read restarts when it changed (the rule
//     that ties a run to its slot version in [NodeStore.Read]); the check
//     copies nothing when the node page's optimistic version still validates;
//   - older version: the undo image's body copy, else the label prefix of the
//     run its dynRef names, which a write that moved the body leaves
//     untouched until purge ([NodeStore.VersionBody]).
//
// The slot and the label section are validated as [ParseNodeBody] validates
// them; the dense types, properties and adjacency are neither read nor
// validated, so a corrupt later section is reported by the node's first read
// of it, not here. A chained label list (LABELS_CHAIN) is returned as its
// reference: the caller reads the chain. The labels alias b and stay valid
// until b's next use.
//
// It fails as NodeVersion does, and with [ErrInvalidNode] for an id above
// [MaxNodeID].
func (v *Visibility) NodeLabels(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer) (NodeLabels, bool, error) {
	if v.nodes == nil {
		return NodeLabels{}, false, fmt.Errorf("%w: visibility has no node store", ErrInvalidConfig)
	}
	buf := b.nodeBuf()
	var sl NodeSlot
	for range optimisticAttempts {
		sc, err := v.nodes.readSlotSection(ctx, id, &b.slot, &sl)
		if err != nil {
			return NodeLabels{}, false, err
		}
		exists, decided := v.newestVisibility(sl.Header, s)
		if !decided {
			ver, err := v.Resolve(ctx, sl.Header, Target{Kind: undo.TargetNode, ID: id}, s, b)
			if err != nil || !ver.Exists {
				return NodeLabels{}, false, err
			}
			if ver.Older {
				img, err := DecodeNodeImage(ver.Header, ver.Image)
				if err != nil {
					return NodeLabels{}, false, err
				}
				l, _, lerr := v.nodes.versionLabels(ctx, id, img.Slot, img.Body, !img.HasBody, buf)
				if ver.revertibleBy != 0 && !img.HasBody {
					stands, err := v.nodes.headStampedBy(ctx, id, ver.revertibleBy)
					if err != nil {
						return NodeLabels{}, false, err
					}
					if !stands {
						continue // the replacing write may have been rolled back
					}
				}
				if lerr != nil {
					return NodeLabels{}, false, lerr
				}
				return l, true, nil
			}
		} else if !exists {
			return NodeLabels{}, false, nil
		}
		if noLabels(sl.Desc) {
			return NodeLabels{}, true, nil // an empty inline list: the slot says so
		}
		if sl.Header.Flags&FlagHasDyn == 0 {
			body := wordsToBytes(buf.body[:0], b.slot[nodeBodyWord:], int(sl.Desc.BodyBytes))
			l, _, err := v.nodes.versionLabels(ctx, id, sl, body, false, buf)
			if err != nil {
				return NodeLabels{}, false, err
			}
			return l, true, nil
		}
		l, rc, rerr := v.nodes.versionLabels(ctx, id, sl, nil, true, buf)
		if rerr != nil && !errors.Is(rerr, ErrCorrupt) && !errors.Is(rerr, pagefile.ErrCorrupt) {
			return NodeLabels{}, false, rerr
		}
		tied, err := v.nodes.runTied(ctx, nil, id, sc, rc, &b.slot, &buf.check)
		if err != nil {
			return NodeLabels{}, false, err
		}
		if !tied {
			continue // the node, or the page of its run, changed meanwhile
		}
		if rerr != nil {
			return NodeLabels{}, false, rerr
		}
		return l, true, nil
	}
	// The node keeps changing: read its whole body, a read whose attempts are
	// bounded by the node page's shared latch.
	view, ok, err := v.Node(ctx, id, s, b)
	if err != nil || !ok {
		return NodeLabels{}, false, err
	}
	l, _, err := labelSection(view.Slot.Desc, view.Body)
	return l, err == nil, err
}

// RelType returns the type of the version of relationship id visible to s and
// true, or false when the relationship does not exist at s: the type
// [Visibility.Rel] would return, from the slot alone. It copies the newest
// slot ([RelStore.ReadSlot]) and walks its chain ([Visibility.Resolve]) with
// the rules of [Visibility.RelVersion]; an older version's type is decoded
// from its undo image ([DecodeRelImage], in memory). The body — weight and
// properties in a dynamic run — is neither read nor validated.
//
// It fails as RelVersion does, and with [ErrInvalidRel] for an id above
// [MaxRelID].
func (v *Visibility) RelType(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer) (uint32, bool, error) {
	if v.rels == nil {
		return 0, false, fmt.Errorf("%w: visibility has no relationship store", ErrInvalidConfig)
	}
	sl, err := v.rels.ReadSlot(ctx, id, &b.rslot)
	if err != nil {
		return 0, false, err
	}
	ver, err := v.Resolve(ctx, sl.Header, Target{Kind: undo.TargetRel, ID: id}, s, b)
	if err != nil || !ver.Exists {
		return 0, false, err
	}
	if !ver.Older {
		return sl.Type, true, nil
	}
	im, err := DecodeRelImage(ver.Header, ver.Image, v.rels.weight)
	if err != nil {
		return 0, false, err
	}
	return im.Slot.Type, true, nil
}

// Rel returns the version of relationship id visible to s and true, or false
// when the relationship does not exist at s. The returned record aliases b.
func (v *Visibility) Rel(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer) (*RelRecord, bool, error) {
	if v.rels == nil {
		return nil, false, fmt.Errorf("%w: visibility has no relationship store", ErrInvalidConfig)
	}
	rec, err := v.rels.Read(ctx, id, b.relBuf())
	if err != nil {
		return nil, false, err
	}
	return v.RelVersion(ctx, rec, s, b)
}

// RelVersion returns the version visible to s of the relationship whose
// newest version rec holds ([RelStore.Read]) and true, or false when the
// relationship does not exist at s. When rec itself is visible it is
// returned; an older version is read into b ([RelStore.ReadVersion]).
func (v *Visibility) RelVersion(ctx context.Context, rec *RelRecord, s mvcc.Snapshot, b *VisBuffer) (*RelRecord, bool, error) {
	if v.rels == nil {
		return nil, false, fmt.Errorf("%w: visibility has no relationship store", ErrInvalidConfig)
	}
	id := rec.ID
	ver, err := v.Resolve(ctx, rec.Slot.Header, Target{Kind: undo.TargetRel, ID: id}, s, b)
	if err != nil || !ver.Exists {
		return nil, false, err
	}
	if !ver.Older {
		return rec, true, nil
	}
	old, err := v.rels.ReadVersion(ctx, id, ver.Header, ver.Image, b.relBuf())
	if err != nil {
		return nil, false, err
	}
	return old, true, nil
}

// DenseEntryAt returns the version visible to s of node's dense entry k and
// true, or false when the entry does not exist at s. See
// [Visibility.DenseVersion].
func (v *Visibility) DenseEntryAt(ctx context.Context, node uint64, k DenseKey, s mvcc.Snapshot, b *VisBuffer) (DenseEntry, bool, error) {
	if v.dense == nil {
		return DenseEntry{}, false, fmt.Errorf("%w: visibility has no dense store", ErrInvalidConfig)
	}
	e, found, err := v.dense.Get(ctx, node, k)
	if err != nil || !found {
		return DenseEntry{}, false, err
	}
	return v.DenseVersion(ctx, node, e, s, b)
}

// DenseVersion returns the version visible to s of the dense entry of node
// whose newest version is e ([DenseStore.Get], [DenseCursor.Entry]) and true,
// or false when the entry does not exist at s. The caller consults the dense
// tree for a (node, type) only when that type is dense in the node version
// visible at s.
func (v *Visibility) DenseVersion(ctx context.Context, node uint64, e DenseEntry, s mvcc.Snapshot, b *VisBuffer) (DenseEntry, bool, error) {
	if v.dense == nil {
		return DenseEntry{}, false, fmt.Errorf("%w: visibility has no dense store", ErrInvalidConfig)
	}
	// The key is b's, not a local: a local escapes through the Target, one
	// allocation per dense entry read (rmp #3576).
	e.Key.put(&b.key)
	ver, err := v.Resolve(ctx, e.Header, Target{Kind: undo.TargetDense, ID: node, Key: b.key[:]}, s, b)
	if err != nil || !ver.Exists {
		return DenseEntry{}, false, err
	}
	if !ver.Older {
		return e, true, nil
	}
	old, ok, err := v.dense.UndoVersion(&b.rec)
	if err != nil {
		return DenseEntry{}, false, err
	}
	if !ok || old.Header != ver.Header {
		return DenseEntry{}, false, corrupt("dense entry version does not match its undo record")
	}
	return old, true, nil
}

// RecheckNodeProp is the index recheck of D9a for node property indexes: it
// returns the entry of property key in the version of node id visible to s
// and true, or false when the node does not exist at s or that version has no
// such property. The caller compares the entry with the index key (an
// out-of-line value is read with [PropEntry.Value] through the chain store).
// A chained property block is read into b; the entry aliases b.
func (v *Visibility) RecheckNodeProp(ctx context.Context, id uint64, key uint32, s mvcc.Snapshot, b *VisBuffer) (PropEntry, bool, error) {
	view, ok, err := v.Node(ctx, id, s, b)
	if err != nil || !ok {
		return PropEntry{}, false, err
	}
	body, err := view.Parse(v.nodes.EntryBytes())
	if err != nil {
		return PropEntry{}, false, err
	}
	block := body.PropBlock()
	if ref, chained := body.PropsChain(); chained {
		if v.chains == nil {
			return PropEntry{}, false, ErrNoChainStore
		}
		if b.props, err = v.chains.ReadChain(ctx, ref, id, b.props[:0]); err != nil {
			return PropEntry{}, false, err
		}
		block = b.props
	}
	return FindProp(block, key)
}

// RecheckRelProp is the index recheck of D9a for relationship property
// indexes (D10a): the entry of property key in the version of relationship id
// visible to s and true, or false when the relationship does not exist at s
// or has no such property. A chained property block (PROPS_CHAIN) is read
// into b through the chain store; the entry aliases b.
func (v *Visibility) RecheckRelProp(ctx context.Context, id uint64, key uint32, s mvcc.Snapshot, b *VisBuffer) (PropEntry, bool, error) {
	rec, ok, err := v.Rel(ctx, id, s, b)
	if err != nil || !ok {
		return PropEntry{}, false, err
	}
	if rec.PropsChain.Ptr.IsNull() {
		return FindProp(rec.Props, key)
	}
	// Checked here, not in PropBlock: a nil *ChainStore converted to
	// ChainLoader is a non-nil interface.
	if v.chains == nil {
		return PropEntry{}, false, ErrNoChainStore
	}
	if b.props, err = rec.PropBlock(ctx, v.chains, b.props[:0]); err != nil {
		return PropEntry{}, false, err
	}
	return FindProp(b.props, key)
}

// VersionGuard is purge's version guard (undo design §4.2 step 3; format
// §15.6): it reports whether the record whose newest header is h still
// carries the version committed transaction tx wrote with the UPDATE undo
// record at ptr — in use, its undo pointer names ptr, and its stamp is tx's
// txid, tx's commit timestamp or FrozenTS (a stamp rewritten after tx's entry
// was forgotten, §7.4). Undo positions are unique while ptr's page is live,
// so a head naming ptr with any other stamp is corruption. A purger applies
// its work only while the guard holds, which makes a re-run after a crash
// idempotent.
func VersionGuard(h Header, tx undo.PurgeTx, ptr undo.Ptr) (bool, error) {
	if !h.InUse() || h.UndoPtr != ptr {
		return false, nil
	}
	if h.Stamp == tx.TxID || h.Stamp == mvcc.FrozenTS || (tx.CommitTS != 0 && h.Stamp == tx.CommitTS) {
		return true, nil
	}
	return false, corrupt("record head names the purged undo record but carries another stamp")
}

// HintStamp applies the stamp hint of §7.4 (undo design §5) to the record
// header whose stamp is word w of words, a page frame's words (the page-cache
// arena's Words, accessed with sync/atomic only, §1.3). The caller already
// holds the frame's shared or exclusive latch for another purpose (its own write, the write-back copy,
// purge); readers never latch to hint. A txid stamp that resolves COMMITTED is
// rewritten to its commit timestamp, one that resolves absent to FrozenTS, by
// an 8-byte compare-and-swap; ABORTING, ABORTED and ACTIVE stamps are left as
// they are. Both stamp forms resolve to the same answer for every snapshot,
// so the hint is never WAL-logged, never dirties a clean frame and does not
// bump the frame version: the caller changes nothing else. HintStamp reports
// whether it rewrote the stamp; it allocates nothing.
func HintStamp(status *mvcc.CommitStatus, words []uint64, w int) bool {
	p := &words[w]
	stamp := atomic.LoadUint64(p)
	if stamp < mvcc.TxIDBase {
		return false
	}
	switch st, ts := status.Resolve(stamp); st {
	case mvcc.StatusCommitted:
		return atomic.CompareAndSwapUint64(p, stamp, ts)
	case mvcc.StatusAbsent:
		return atomic.CompareAndSwapUint64(p, stamp, mvcc.FrozenTS)
	}
	return false
}
