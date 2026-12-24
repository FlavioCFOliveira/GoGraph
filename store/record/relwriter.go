package record

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Relationship changes that span records (docs/storage-format-v1.md §8.5,
// §9.2, §12.10; D6b, D18).
//
// Creating or deleting a relationship writes its record and both endpoints'
// adjacency entries (one LOOP entry for a self-loop); changing the weight of a
// store with the D18 weight copy rewrites the record and both entries. Each is
// one record write per record — each its own WAL WRITE record with its own
// UPDATE undo record — inside one transaction: atomicity comes from the
// transaction, whose rollback (§15.5) undoes every record it wrote, and whose
// crash leaves a loser that recovery rolls back (§15.7). The relationship
// record is always written first, so its claim serialises every writer of the
// relationship's entries (dense delete and reweight rely on it, §12.10).

// ErrRelIncomplete reports a relationship change that failed after it logged
// at least one of its records. The transaction holds a partial change and
// must be rolled back; the wrapped error is the cause.
var ErrRelIncomplete = errors.New("record: relationship change incomplete; the transaction must roll back")

// RelClaim is the caller's claim and conflict check of a relationship record
// write (task 3426, first-updater-wins): it rules on the version the write
// would replace and returns an error to abandon the write, which the change
// returns unchanged. It runs inside a [RelPlan], holding no latch, and may run
// more than once per write; [RelStore.Write] guarantees that the version it
// saw is the one replaced. A claim check runs on the writing transaction's
// goroutine; the claim state it consults is the caller's to synchronise.
type RelClaim func(cur *RelRecord) error

// RelChange is the per-transaction working memory of [RelWriter]: the
// relationship record write and the adjacency write. It is about 190 KiB; a
// transaction keeps one and reuses it.
//
// A RelChange is owned by the goroutine of its transaction; it is not safe for
// concurrent use.
type RelChange struct {
	// Tx is the writing transaction's undo side; required.
	Tx *undo.Tx
	// RelClaim is the claim check of relationship record writes; required.
	RelClaim RelClaim
	// NodeClaim is the claim check of node record writes made by the
	// adjacency changes; required.
	NodeClaim NodeClaim
	// Degrees receives the dense degree counter changes; required.
	Degrees DegreeDeltas
	// StartTS is the snapshot the transaction reads at ([AdjWrite.StartTS]).
	StartTS uint64
	// Seen is kept by the transaction ([AdjWrite.Seen]); optional.
	Seen *DenseSeen
	// Bufs lends the buffers of the walks ([AdjWrite.Bufs]); optional.
	Bufs VisBuffers
	// CID is the write sequence of the change inside the transaction; every
	// record of one change carries it.
	CID uint32

	rel RelWrite
	adj AdjWrite
}

// check validates the caller-set fields and propagates them.
func (c *RelChange) check() error {
	if c == nil || c.Tx == nil || c.RelClaim == nil || c.NodeClaim == nil || c.Degrees == nil {
		return fmt.Errorf("%w: a relationship change needs the transaction's undo handle, relationship and node claim checks and degree deltas", ErrInvalidConfig)
	}
	c.rel.Tx, c.rel.CID = c.Tx, c.CID
	c.adj.Tx, c.adj.Claim, c.adj.Degrees, c.adj.CID = c.Tx, c.NodeClaim, c.Degrees, c.CID
	c.adj.StartTS, c.adj.Seen, c.adj.Bufs = c.StartTS, c.Seen, c.Bufs
	return nil
}

// RelWriter applies the relationship changes that span the relationship
// record and its endpoints' adjacency entries (§9.2): [RelWriter.Create],
// [RelWriter.Delete] and [RelWriter.SetWeight]. A change of a relationship's
// properties alone is one record write: [RelStore.Write].
//
// RelWriter is safe for concurrent use by any number of goroutines; per-call
// memory is the caller's [RelChange].
type RelWriter struct {
	rels *RelStore
	adj  *DenseStore
	// zeroWeight is the weight of a delete stamp: Width zero bytes for a
	// fixed encoding, else empty. Read-only.
	zeroWeight []byte
	weightCopy bool
}

// NewRelWriter returns the writer over the relationship store rels and the
// adjacency store adj. It fails with an error wrapping [ErrInvalidConfig] when
// either is nil or when they disagree on the D18 weight copy.
func NewRelWriter(rels *RelStore, adj *DenseStore) (*RelWriter, error) {
	if rels == nil || adj == nil {
		return nil, fmt.Errorf("%w: relationship writer needs a relationship store and an adjacency store", ErrInvalidConfig)
	}
	if rels.weight.Copy != adj.WeightCopy() {
		return nil, fmt.Errorf("%w: relationship store weight copy %t, adjacency store %t", ErrInvalidConfig, rels.weight.Copy, adj.WeightCopy())
	}
	rw := &RelWriter{rels: rels, adj: adj, weightCopy: rels.weight.Copy}
	if rels.weight.Kind == pagefile.WeightFixed {
		rw.zeroWeight = make([]byte, rels.weight.Width)
	}
	return rw, nil
}

// NewRel describes a relationship to create. Weight and Props are borrowed
// for the call.
//
// A NewRel is a plain value; it is not safe for concurrent mutation.
type NewRel struct {
	// Weight is the encoded weight ([RelRecord.Weight] form).
	Weight []byte
	// Props is the property block ([EncodeProps]), at most
	// [PropBlockMaxBytes]; empty when PropsChain is set.
	Props []byte
	// PropsChain references a longer property block the caller stored whole
	// in a chain owned by the relationship id (PROPS_CHAIN, see
	// [RelUpdate]).
	PropsChain ChainRef
	// Src and Dst are the endpoints; equal for a self-loop.
	Src, Dst uint64
	// Type is the relationship type token id.
	Type uint32
}

// copied returns the weight word adjacency entries carry: the D18 copy of
// weight, or 0 without it.
func (rw *RelWriter) copied(weight []byte) uint64 {
	if !rw.weightCopy {
		return 0
	}
	return CopiedWeight(weight)
}

// incomplete wraps the error of a change that already logged a record.
func incomplete(id uint64, err error) error {
	return fmt.Errorf("%w: relationship %d: %w", ErrRelIncomplete, id, err)
}

// Create creates relationship id — an id the caller allocated from the
// relationship id allocator (pagefile.IDAllocator of kind IDRel), whose slot
// is therefore free (§9.3) — for c's transaction: the record as an INSERTED
// version with epoch [NextEpoch] of the slot's epoch (§7.5), then the OUT
// entry of Src and the IN entry of Dst, or one LOOP entry for a self-loop
// ([DenseStore.AddAdj]), each carrying the D18 weight copy when the store
// copies weights.
//
// It fails with c.RelClaim's error unchanged and [ErrInvalidRel] for an id
// whose slot is in use, before anything is logged; with the errors of
// [RelStore.Write] while nothing is logged; and, once the record is logged,
// with an error wrapping [ErrRelIncomplete] and the cause (for example
// [ErrInvalidNode] for a free or deleted endpoint, or a conflict).
func (rw *RelWriter) Create(ctx context.Context, c *RelChange, id uint64, r *NewRel) error {
	if r == nil {
		return fmt.Errorf("%w: relationship create without a description", ErrInvalidRel)
	}
	if err := c.check(); err != nil {
		return err
	}
	if _, err := rw.rels.Write(ctx, &c.rel, id, func(cur *RelRecord, next *RelUpdate) error {
		if cur.InUse() {
			return fmt.Errorf("%w: relationship id %d is in use", ErrInvalidRel, id)
		}
		if err := c.RelClaim(cur); err != nil {
			return err
		}
		*next = RelUpdate{
			Weight:     r.Weight,
			Props:      r.Props,
			PropsChain: r.PropsChain,
			Src:        r.Src,
			Dst:        r.Dst,
			Type:       r.Type,
			Epoch:      NextEpoch(cur.Slot.Header.Epoch),
		}
		return nil
	}); err != nil {
		return err
	}
	ww := rw.copied(r.Weight)
	if r.Src == r.Dst {
		if err := rw.adj.AddAdj(ctx, &c.adj, r.Src, r.Type, DirLoop, AdjEntry{Nbr: r.Src, RelID: id, Weight: ww}); err != nil {
			return incomplete(id, err)
		}
		return nil
	}
	if err := rw.adj.AddAdj(ctx, &c.adj, r.Src, r.Type, DirOut, AdjEntry{Nbr: r.Dst, RelID: id, Weight: ww}); err != nil {
		return incomplete(id, err)
	}
	if err := rw.adj.AddAdj(ctx, &c.adj, r.Dst, r.Type, DirIn, AdjEntry{Nbr: r.Src, RelID: id, Weight: ww}); err != nil {
		return incomplete(id, err)
	}
	return nil
}

// relClaimLive rules on a write over relationship version cur: a free slot is
// [ErrInvalidRel]; otherwise the claim rules first, so a delete stamp of a
// transaction still in flight or committed after the writer's snapshot is the
// claim's conflict, and only a delete the claim accepts (the writer's own, or
// one committed at or before its snapshot) is [ErrInvalidRel] (3476 FINDING:
// a DETACH DELETE racing a committed DELETE of one of the node's
// relationships returned "relationship does not exist" instead of a
// serialization conflict).
func relClaimLive(c *RelChange, cur *RelRecord) error {
	if !cur.InUse() {
		return fmt.Errorf("%w: relationship %d does not exist", ErrInvalidRel, cur.ID)
	}
	if err := c.RelClaim(cur); err != nil {
		return err
	}
	if cur.Deleted() {
		return fmt.Errorf("%w: relationship %d does not exist", ErrInvalidRel, cur.ID)
	}
	return nil
}

// Delete deletes relationship id for c's transaction: a delete stamp on the
// record, then the removal of both endpoints' entries (one LOOP entry for a
// self-loop, [DenseStore.RemoveAdj]). The stamp keeps the endpoints and the
// type and carries a zero weight and no properties: a delete-stamped version
// is invisible at every snapshot that sees it, and older snapshots read the
// replaced version from the undo chain. Purge removes the record and frees its
// id past the horizon (§9.3, §15.6).
//
// It fails with c.RelClaim's error unchanged and [ErrInvalidRel] for a free or
// delete-stamped record, before anything is logged; with the errors of
// [RelStore.Write] while nothing is logged; and, once the stamp is logged,
// with an error wrapping [ErrRelIncomplete] and the cause — an entry found
// absent is corruption ([ErrCorrupt]).
func (rw *RelWriter) Delete(ctx context.Context, c *RelChange, id uint64) error {
	if err := c.check(); err != nil {
		return err
	}
	var src, dst uint64
	var t uint32
	if _, err := rw.rels.Write(ctx, &c.rel, id, func(cur *RelRecord, next *RelUpdate) error {
		if err := relClaimLive(c, cur); err != nil {
			return err
		}
		src, dst, t = cur.Slot.Src, cur.Slot.Dst, cur.Slot.Type
		*next = RelUpdate{
			Weight: rw.zeroWeight,
			Src:    src,
			Dst:    dst,
			Type:   t,
			Flags:  FlagDeleted,
		}
		return nil
	}); err != nil {
		return err
	}
	if src == dst {
		return rw.removeEntry(ctx, c, id, src, t, DirLoop, src)
	}
	if err := rw.removeEntry(ctx, c, id, src, t, DirOut, dst); err != nil {
		return err
	}
	return rw.removeEntry(ctx, c, id, dst, t, DirIn, src)
}

// removeEntry removes the entry (t, d, nbr, id) of node after the record of
// relationship id was logged.
func (rw *RelWriter) removeEntry(ctx context.Context, c *RelChange, id, node uint64, t uint32, d Dir, nbr uint64) error {
	found, err := rw.adj.RemoveAdj(ctx, &c.adj, node, t, d, nbr, id)
	if err != nil {
		return incomplete(id, err)
	}
	if !found {
		return incomplete(id, corrupt("relationship adjacency entry absent"))
	}
	return nil
}

// SetWeight replaces the weight of relationship id with the encoded weight
// for c's transaction: a new record version that keeps the properties, then,
// when the store copies weights (D18), the new copy in both endpoints' entries
// (one LOOP entry for a self-loop, [DenseStore.UpdateAdjWeight]) — the
// relationship record and both entries in one transaction (§9.2).
//
// It fails with c.RelClaim's error unchanged, [ErrInvalidRel] for a free or
// delete-stamped record or a weight that does not match the store's encoding,
// and [ErrRelBodyTooLarge], before anything is logged; with the errors of
// [RelStore.Write] while nothing is logged; and, once the record is logged,
// with an error wrapping [ErrRelIncomplete] and the cause — an entry found
// absent is corruption ([ErrCorrupt]).
func (rw *RelWriter) SetWeight(ctx context.Context, c *RelChange, id uint64, weight []byte) error {
	if err := c.check(); err != nil {
		return err
	}
	var src, dst uint64
	var t uint32
	if _, err := rw.rels.Write(ctx, &c.rel, id, func(cur *RelRecord, next *RelUpdate) error {
		if err := relClaimLive(c, cur); err != nil {
			return err
		}
		src, dst, t = cur.Slot.Src, cur.Slot.Dst, cur.Slot.Type
		*next = RelUpdate{Weight: weight, Props: cur.Props, PropsChain: cur.PropsChain, Src: src, Dst: dst, Type: t}
		return nil
	}); err != nil {
		return err
	}
	if !rw.weightCopy {
		return nil
	}
	ww := CopiedWeight(weight)
	if src == dst {
		return rw.reweightEntry(ctx, c, id, src, t, DirLoop, src, ww)
	}
	if err := rw.reweightEntry(ctx, c, id, src, t, DirOut, dst, ww); err != nil {
		return err
	}
	return rw.reweightEntry(ctx, c, id, dst, t, DirIn, src, ww)
}

// reweightEntry sets the weight copy of the entry (t, d, nbr, id) of node
// after the record of relationship id was logged.
func (rw *RelWriter) reweightEntry(ctx context.Context, c *RelChange, id, node uint64, t uint32, d Dir, nbr, weight uint64) error {
	found, err := rw.adj.UpdateAdjWeight(ctx, &c.adj, node, t, d, nbr, id, weight)
	if err != nil {
		return incomplete(id, err)
	}
	if !found {
		return incomplete(id, corrupt("relationship adjacency entry absent"))
	}
	return nil
}
