package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Dense adjacency (docs/storage-format-v1.md §12.10; decisions D12a, D8b,
// D18; spike 3391 DECISION 4246).
//
// A node whose relationships of a type outgrow the inline group (§8.6) keeps
// them in its own sub-tree of the dense.bin multi-root B+tree ([btree.Forest]).
// An entry is a record with its own stamp (D8b):
//
//	key    w0 = type << 2 | dir (OUT 0, LOOP 1, IN 2), w1 = nbr, w2 = relID
//	value  record header (§7.1, 24 B) [, weight copy 8 B]
//
// Keys compare as unsigned little-endian words, so a sub-tree emits entries in
// the canonical order (type, dir, nbr, relID) of the inline block (§8.5).
// Prior art: Neo4j MultiRootDenseRelationshipStore (dense/DenseKey.java),
// insight only (GPLv3; docs/research/sprint-382/phase1-neo4j.md §3.2).

// Dense entry layout (§2.1, §12.10).
const (
	// DenseKeyBytes is the size of a dense key: three words.
	DenseKeyBytes = 24
	// DenseValueBytes is the size of a dense value without a weight copy:
	// the record header.
	DenseValueBytes = RecordHeaderBytes
	// DenseValueBytesWeighted is the size of a dense value with the D18
	// weight copy.
	DenseValueBytesWeighted = RecordHeaderBytes + 8
	// DenseEntryBytes is the size of a dense leaf entry without a weight
	// copy (§2.1).
	DenseEntryBytes = DenseKeyBytes + DenseValueBytes
	// DenseEntryBytesWeighted is the size of a dense leaf entry with the
	// weight copy (§2.1).
	DenseEntryBytesWeighted = DenseKeyBytes + DenseValueBytesWeighted

	denseDirMask  = 3
	denseTypeBits = 32
	// denseFlagsKnown are the header flags a dense entry may carry; it is
	// never dynamic and never dense itself.
	denseFlagsKnown = FlagInUse | FlagDeleted | FlagInserted
)

// The undo store fixes the dense key size of an UPDATE record (§13.3); the
// format fixes the entry widths (§2.1).
var (
	_ = [1]struct{}{}[undo.DenseKeyBytes-DenseKeyBytes]
	_ = [1]struct{}{}[DenseEntryBytes-48]
	_ = [1]struct{}{}[DenseEntryBytesWeighted-56]
)

// ErrAdjIncomplete reports an adjacency write that failed after it changed
// the node record and before every dense entry of its sparse → dense move
// was inserted (§8.6). The transaction holds a partial change and must be
// rolled back; the wrapped error is the cause.
var ErrAdjIncomplete = errors.New("record: adjacency write incomplete; the transaction must roll back")

// DenseKey is the key of a dense entry (§12.10).
//
// DenseKey is a plain value and safe for concurrent use.
type DenseKey struct {
	// Nbr is the other endpoint; the owning node for a LOOP entry.
	Nbr uint64
	// RelID is the relationship id.
	RelID uint64
	// Type is the relationship type id.
	Type uint32
	// Dir is the direction code.
	Dir Dir
}

// Words returns the key as its three words.
func (k DenseKey) Words() [3]uint64 {
	return [3]uint64{uint64(k.Type)<<2 | uint64(k.Dir), k.Nbr, k.RelID}
}

// put encodes k into b as three little-endian words.
func (k DenseKey) put(b *[DenseKeyBytes]byte) {
	w := k.Words()
	binary.LittleEndian.PutUint64(b[0:], w[0])
	binary.LittleEndian.PutUint64(b[8:], w[1])
	binary.LittleEndian.PutUint64(b[16:], w[2])
}

// AppendKey appends the 24-byte encoding of k to dst.
func (k DenseKey) AppendKey(dst []byte) []byte {
	w := k.Words()
	dst = binary.LittleEndian.AppendUint64(dst, w[0])
	dst = binary.LittleEndian.AppendUint64(dst, w[1])
	return binary.LittleEndian.AppendUint64(dst, w[2])
}

// DecodeDenseKey decodes and validates a dense key: exactly 24 bytes, a
// direction code other than 3 and a type id within 32 bits. A failed check
// returns an error wrapping [ErrCorrupt].
func DecodeDenseKey(b []byte) (DenseKey, error) {
	if len(b) != DenseKeyBytes {
		return DenseKey{}, corrupt("dense key length")
	}
	w0 := binary.LittleEndian.Uint64(b)
	d := Dir(w0 & denseDirMask)
	if !d.Valid() {
		return DenseKey{}, corrupt("dense key reserved direction code")
	}
	if w0>>(2+denseTypeBits) != 0 {
		return DenseKey{}, corrupt("dense key type above 32 bits")
	}
	return DenseKey{
		Type:  uint32(w0 >> 2),
		Dir:   d,
		Nbr:   binary.LittleEndian.Uint64(b[8:]),
		RelID: binary.LittleEndian.Uint64(b[16:]),
	}, nil
}

// DenseEntry is one decoded dense entry: its key, its record header and its
// weight copy.
//
// DenseEntry is a plain value and safe for concurrent use.
type DenseEntry struct {
	// Header is the entry version's record header.
	Header Header
	// Key is the entry key.
	Key DenseKey
	// Weight is the weight copy word (the fixed-width encoding zero-padded to
	// 8 bytes); 0 when the store does not copy weights.
	Weight uint64
}

// Adj returns the entry as an inline-adjacency entry (nbr, relID, weight).
func (e *DenseEntry) Adj() AdjEntry {
	return AdjEntry{Nbr: e.Key.Nbr, RelID: e.Key.RelID, Weight: e.Weight}
}

// Deleted reports whether the version is a delete stamp.
func (e *DenseEntry) Deleted() bool { return e.Header.Flags&FlagDeleted != 0 }

// AppendValue appends the value of e — its header words, then the weight copy
// when weightCopy — to dst.
func (e *DenseEntry) AppendValue(dst []byte, weightCopy bool) []byte {
	w := e.Header.Words()
	for _, v := range w {
		dst = binary.LittleEndian.AppendUint64(dst, v)
	}
	if weightCopy {
		dst = binary.LittleEndian.AppendUint64(dst, e.Weight)
	}
	return dst
}

// denseValueBytes returns the value width of a store's dense entries.
func denseValueBytes(weightCopy bool) int {
	if weightCopy {
		return DenseValueBytesWeighted
	}
	return DenseValueBytes
}

// checkDenseHeader validates the header of a dense entry version of owner's
// sub-tree: a valid in-use header (§7.1) with only IN_USE, DELETED and
// INSERTED and epoch 0.
func checkDenseHeader(h Header) error {
	if err := h.Validate(); err != nil {
		return err
	}
	switch {
	case !h.InUse():
		return corrupt("dense entry header not in use")
	case h.Flags&^denseFlagsKnown != 0:
		return corrupt("dense entry header flags")
	case h.Epoch != 0:
		return corrupt("dense entry header epoch")
	}
	return nil
}

// DecodeDenseEntry decodes and validates an entry of node owner's sub-tree
// from its key and value bytes (a private copy, §1.3). weightCopy is the
// store's D18 option. The key is checked by [DecodeDenseKey], the header by
// [Header.Validate] and the dense rules (in use, flags IN_USE, DELETED and
// INSERTED only, epoch 0), and a LOOP entry must name owner. A failed check
// returns an error wrapping [ErrCorrupt]. It does not allocate.
func DecodeDenseEntry(key, value []byte, owner uint64, weightCopy bool) (DenseEntry, error) {
	k, err := DecodeDenseKey(key)
	if err != nil {
		return DenseEntry{}, err
	}
	if len(value) != denseValueBytes(weightCopy) {
		return DenseEntry{}, corrupt("dense value length")
	}
	h := HeaderFromWords([RecordHeaderWords]uint64{
		binary.LittleEndian.Uint64(value),
		binary.LittleEndian.Uint64(value[8:]),
		binary.LittleEndian.Uint64(value[16:]),
	})
	if err := checkDenseHeader(h); err != nil {
		return DenseEntry{}, err
	}
	if k.Dir == DirLoop && k.Nbr != owner {
		return DenseEntry{}, corrupt("dense LOOP entry names another node")
	}
	e := DenseEntry{Header: h, Key: k}
	if weightCopy {
		e.Weight = binary.LittleEndian.Uint64(value[RecordHeaderBytes:])
	}
	return e, nil
}

// denseBound encodes the key bound (w0, w1, w2).
func denseBound(w0, w1, w2 uint64) [DenseKeyBytes]byte {
	var b [DenseKeyBytes]byte
	binary.LittleEndian.PutUint64(b[0:], w0)
	binary.LittleEndian.PutUint64(b[8:], w1)
	binary.LittleEndian.PutUint64(b[16:], w2)
	return b
}

// DenseTypeRange returns the half-open key range [lo, hi) of the entries of
// type t that traversal direction dir reads (§12.10): OUT and LOOP for
// Outgoing, LOOP and IN for Incoming, all three for Both. ok is false for an
// unknown direction.
func DenseTypeRange(t uint32, dir Direction) (lo, hi [DenseKeyBytes]byte, ok bool) {
	first, last, ok := dir.segments()
	if !ok {
		return lo, hi, false
	}
	base := uint64(t) << 2
	return denseBound(base|uint64(first), 0, 0), denseBound(base|uint64(last)+1, 0, 0), true
}

// DenseNbrRange returns the half-open key range [lo, hi) of the entries
// (t, d, nbr, *): the parallel relationships to one neighbour (§12.10 point
// lookup).
func DenseNbrRange(t uint32, d Dir, nbr uint64) (lo, hi [DenseKeyBytes]byte) {
	w0 := uint64(t)<<2 | uint64(d)
	lo = denseBound(w0, nbr, 0)
	if nbr == math.MaxUint64 {
		return lo, denseBound(w0+1, 0, 0)
	}
	return lo, denseBound(w0, nbr+1, 0)
}

// DenseStoreConfig configures [NewDenseStore]. Every field is required.
//
// A DenseStoreConfig is a plain value; NewDenseStore keeps the pointers.
type DenseStoreConfig struct {
	// Forest is the dense.bin multi-root B+tree; its sub-tree shape must be
	// [btree.DenseDescriptor] of the node store's weight option.
	Forest *btree.Forest
	// Nodes is the node store whose records list the dense types.
	Nodes *NodeStore
	// Undo reads the node versions an in-flight writer replaced.
	Undo *undo.Store
	// Status resolves version stamps (commit-status table).
	Status *mvcc.CommitStatus
	// WAL supplies the credits of each WRITE record (§15.1).
	WAL *wal.Writer
}

// DenseStore reads and writes the dense adjacency of nodes (§12.10) and
// moves an inline group to the dense tree when it crosses T(t) or when the
// node body would not fit its page (§8.6).
//
// Reads go through [DenseCursor] and [DenseStore.Get]: optimistic copies of
// the sub-tree leaves (btree), never blocking a writer. A dense insert does
// not claim the node header (no hub contention, gap analysis §13.1): only the
// node record write of a sparse → dense move does. Every entry change is one
// WAL WRITE record with its UPDATE undo record.
//
// DenseStore is safe for concurrent use by any number of goroutines. It holds
// no lock; per-call memory is the caller's [AdjWrite].
type DenseStore struct {
	forest     *btree.Forest
	nodes      *NodeStore
	undo       *undo.Store
	status     *mvcc.CommitStatus
	wal        *wal.Writer
	weightCopy bool

	// vis resolves the node version a writer's snapshot sees ([DenseStore.denseHere]).
	vis *Visibility

	// rolledBack holds, by undo stream, the transaction whose last relationship
	// its rollback has dealt with ([RollbackRouter.dropUnusedSubtrees]). A stream
	// has one transaction at a time; one that shares its place with another only
	// causes a repeated check.
	rolledBack [64]atomic.Uint64

	// onCreateSubtree, when set, runs after a sub-tree was created and before
	// its first entry is inserted. Test-only seam (rmp #3967).
	onCreateSubtree atomic.Pointer[func(node uint64)]
}

// NewDenseStore returns the dense store over cfg. It fails with an error
// wrapping [ErrInvalidConfig] when a field is missing or the forest's
// sub-tree shape does not match the node store's weight option.
func NewDenseStore(cfg DenseStoreConfig) (*DenseStore, error) {
	if cfg.Forest == nil || cfg.Nodes == nil || cfg.Undo == nil || cfg.Status == nil || cfg.WAL == nil {
		return nil, fmt.Errorf("%w: dense store needs a forest, node store, undo store, commit-status table and WAL writer", ErrInvalidConfig)
	}
	wc := cfg.Nodes.EntryBytes() == InlineEntryBytesWeighted
	sub := cfg.Forest.Subtree(0)
	if sub.Descriptor() != btree.DenseDescriptor(wc) {
		return nil, fmt.Errorf("%w: dense sub-tree shape does not match the weight option", ErrInvalidConfig)
	}
	vis, err := NewVisibility(VisibilityConfig{Status: cfg.Status, Undo: cfg.Undo, Nodes: cfg.Nodes})
	if err != nil {
		return nil, err
	}
	return &DenseStore{
		vis:        vis,
		forest:     cfg.Forest,
		nodes:      cfg.Nodes,
		undo:       cfg.Undo,
		status:     cfg.Status,
		wal:        cfg.WAL,
		weightCopy: wc,
	}, nil
}

// WeightCopy reports whether dense entries carry the D18 weight copy.
func (s *DenseStore) WeightCopy() bool { return s.weightCopy }

// DenseCursor iterates the newest versions of the entries of one dense node in
// canonical order (type, dir, nbr, relID). Visibility at a snapshot is the
// caller's (§7.2): each entry carries its header, and an older version is
// reached through [DenseStore.UndoVersion]. A node without a sub-tree yields
// nothing. Entries inserted or deleted concurrently may or may not be seen
// (btree.Cursor).
//
// A DenseCursor is owned by one goroutine and is not safe for concurrent use.
// Entry is valid until the next call to Next. Close must be called.
type DenseCursor struct {
	c          btree.Cursor
	open       bool // c is set and not closed
	err        error
	ent        DenseEntry
	node       uint64
	dirs       uint8
	weightCopy bool
}

// allDirs selects every direction code.
const allDirs = 1<<DirOut | 1<<DirLoop | 1<<DirIn

// Seek returns a cursor over node's entries of type t for traversal direction
// dir (OUT then LOOP, LOOP then IN, or all three). An unknown direction makes
// the first Next fail with [ErrInvalidNode].
func (s *DenseStore) Seek(ctx context.Context, node uint64, t uint32, dir Direction) DenseCursor {
	lo, hi, ok := DenseTypeRange(t, dir)
	if !ok {
		return DenseCursor{err: fmt.Errorf("%w: traversal direction %d", ErrInvalidNode, dir)}
	}
	tree := s.forest.Subtree(node)
	return DenseCursor{c: *tree.Seek(ctx, lo[:], hi[:]), open: true, node: node, dirs: allDirs, weightCopy: s.weightCopy}
}

// SeekAll returns a cursor over node's entries of every type for traversal
// direction dir: the whole sub-tree, skipping the direction codes dir does
// not read.
func (s *DenseStore) SeekAll(ctx context.Context, node uint64, dir Direction) DenseCursor {
	first, last, ok := dir.segments()
	if !ok {
		return DenseCursor{err: fmt.Errorf("%w: traversal direction %d", ErrInvalidNode, dir)}
	}
	var dirs uint8
	for d := first; d <= last; d++ {
		dirs |= 1 << d
	}
	tree := s.forest.Subtree(node)
	return DenseCursor{c: *tree.Seek(ctx, nil, nil), open: true, node: node, dirs: dirs, weightCopy: s.weightCopy}
}

// SeekNbr returns a cursor over node's entries (t, d, nbr, *): the parallel
// relationships of type t and direction code d to nbr, in relID order
// (ExpandInto point lookup, §12.10).
func (s *DenseStore) SeekNbr(ctx context.Context, node uint64, t uint32, d Dir, nbr uint64) DenseCursor {
	if !d.Valid() {
		return DenseCursor{err: fmt.Errorf("%w: direction code %d", ErrInvalidNode, d)}
	}
	lo, hi := DenseNbrRange(t, d, nbr)
	tree := s.forest.Subtree(node)
	return DenseCursor{c: *tree.Seek(ctx, lo[:], hi[:]), open: true, node: node, dirs: allDirs, weightCopy: s.weightCopy}
}

// Next advances to the next entry and reports whether there is one. It
// returns false at the end of the range or on an error (see Err). It
// allocates nothing.
func (c *DenseCursor) Next() bool {
	if !c.open || c.err != nil {
		return false
	}
	for c.c.Next() {
		e, err := DecodeDenseEntry(c.c.Key(), c.c.Value(), c.node, c.weightCopy)
		if err != nil {
			c.err = err
			return false
		}
		if c.dirs&(1<<e.Key.Dir) == 0 {
			continue
		}
		c.ent = e
		return true
	}
	if err := c.c.Err(); err != nil && !errors.Is(err, btree.ErrTreeNotFound) {
		c.err = err
	}
	return false
}

// Entry returns the current entry.
func (c *DenseCursor) Entry() DenseEntry { return c.ent }

// Err returns the error that ended the iteration, or nil. A node without a
// sub-tree is not an error.
func (c *DenseCursor) Err() error { return c.err }

// Close ends the iteration and releases the underlying tree cursor. The
// cursor must not be used afterwards; Close is idempotent.
func (c *DenseCursor) Close() {
	c.c.Close()
	c.open = false
}

// Get returns the newest version of node's entry k and true, or false when the
// entry is absent (or the node has no sub-tree). It takes no latch on the hot
// path.
func (s *DenseStore) Get(ctx context.Context, node uint64, k DenseKey) (DenseEntry, bool, error) {
	e, found, _, err := s.lookup(ctx, node, k)
	return e, found, err
}

// lookup is [DenseStore.Get] that also reports whether node has a sub-tree.
func (s *DenseStore) lookup(ctx context.Context, node uint64, k DenseKey) (e DenseEntry, found, subtree bool, err error) {
	if !k.Dir.Valid() {
		return DenseEntry{}, false, false, fmt.Errorf("%w: direction code %d", ErrInvalidNode, k.Dir)
	}
	var key [DenseKeyBytes]byte
	k.put(&key)
	var vb [DenseValueBytesWeighted]byte
	tree := s.forest.Subtree(node)
	v, _, found, err := tree.Get(ctx, key[:], vb[:0])
	if errors.Is(err, btree.ErrTreeNotFound) {
		return DenseEntry{}, false, false, nil
	}
	if err != nil || !found {
		return DenseEntry{}, false, err == nil, err
	}
	if e, err = DecodeDenseEntry(key[:], v, node, s.weightCopy); err != nil {
		return DenseEntry{}, false, true, err
	}
	return e, true, true, nil
}

// checkDenseUndo validates that rec is an UPDATE undo record of a dense entry
// and returns its key.
func checkDenseUndo(rec *undo.Record) (DenseKey, error) {
	if rec == nil || rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetDense {
		return DenseKey{}, fmt.Errorf("%w: not a dense UPDATE undo record", ErrInvalidNode)
	}
	return DecodeDenseKey(rec.Key)
}

// UndoVersion returns the dense entry version an UPDATE undo record rec of
// target kind DENSE replaced — its prevHeader and, with the weight copy, the
// weight of its before-image (§13.3) — and true; false when the write created
// the entry (its predecessor is absent). Visibility follows an entry's
// undoPtr to rec and steps to this version (§7.2). A malformed record returns
// an error wrapping [ErrCorrupt]; a record of another kind, [ErrInvalidNode].
func (s *DenseStore) UndoVersion(rec *undo.Record) (DenseEntry, bool, error) {
	k, err := checkDenseUndo(rec)
	if err != nil {
		return DenseEntry{}, false, err
	}
	if rec.Flags&undo.FlagInserted != 0 {
		return DenseEntry{}, false, nil
	}
	return s.prevVersion(rec, k)
}

// prevVersion decodes the version an UPDATE record of a dense entry keeps.
func (s *DenseStore) prevVersion(rec *undo.Record, k DenseKey) (DenseEntry, bool, error) {
	prev := HeaderFromWords(rec.PrevHeader)
	if err := checkDenseHeader(prev); err != nil {
		return DenseEntry{}, false, err
	}
	if k.Dir == DirLoop && k.Nbr != rec.TargetID {
		return DenseEntry{}, false, corrupt("dense LOOP entry names another node")
	}
	e := DenseEntry{Header: prev, Key: k}
	switch {
	case s.weightCopy && len(rec.Image) == 8:
		e.Weight = binary.LittleEndian.Uint64(rec.Image)
	case !s.weightCopy && len(rec.Image) == 0:
	default:
		return DenseEntry{}, false, corrupt("dense before-image length")
	}
	return e, true, nil
}
