package record

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Purge of dead dense entries (sprint 382 task 3436; 3425 FINDING 4606;
// format §12.10, §14.5 PURGE REMOVE, §15.6).
//
// A committed relationship delete leaves a delete-stamped version of each
// endpoint's dense entry (UPDATE TargetDense with FlagDelete and
// FlagPurgeAction, DenseStore.updateEntry). Once the deleting transaction T is
// at or below the horizon, [DensePurger] removes the entry from its sub-tree
// in one PURGE REMOVE record (txid T) whose only block is the leaf — guarded
// by [VersionGuard]: the newest version is T's delete stamp, so a re-run after
// a crash, which finds the entry gone or another version, changes nothing.
// When the sub-tree is then a single empty leaf it is dropped
// (btree.Forest.DropEmpty: root-layer entry deleted and root page RETIRED in
// one SMO record); an inserter racing the drop re-creates the sub-tree (up to
// denseCreateAttempts times, DenseStore.insertEntry). Dense reweights carry no
// purge work (the before-image is a weight word).

// densePurgeCredits is the WAL credit of one dense PURGE REMOVE record: one
// leaf block (a full-page image or an op stream of at most a page), its
// reference, the record header, the main data and the frame header.
const densePurgeCredits = wal.MaxWriteRecordBytes + wal.HeaderSizeV2

// DensePurger implements [undo.RecordPurger] for dense-entry UPDATE records
// and passes every other target kind to Next. Plug it in as
// SlotPurgerConfig.Next.
//
// DensePurger is called by one goroutine at a time, as undo.RecordPurger
// requires; its scratch memory is not safe for concurrent use. Stats may be
// read from any goroutine.
type DensePurger struct {
	s    *DenseStore
	next undo.RecordPurger
	rm   denseRemover

	removed, dropped, skipped atomic.Uint64
}

// denseRemover removes dead dense entries in PURGE REMOVE records. It is the
// scratch memory of one goroutine (a WAL credit set and a record logger); it
// is not safe for concurrent use.
type denseRemover struct {
	s       *DenseStore
	lg      btree.RecordLogger
	credits wal.Credits
}

// DensePurgeStats is a point-in-time view of a [DensePurger]. It is a plain
// value.
type DensePurgeStats struct {
	// Removed counts dead entries removed; Dropped empty sub-trees dropped;
	// Skipped guarded records that changed nothing.
	Removed, Dropped, Skipped uint64
}

// NewDensePurger returns the dense purger over s; next purges the target
// kinds other than dense entries (nil refuses them with ErrPurgeUnsupported).
func NewDensePurger(s *DenseStore, next undo.RecordPurger) (*DensePurger, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: dense purger needs the dense store", ErrInvalidConfig)
	}
	return &DensePurger{s: s, next: next, rm: denseRemover{s: s}}, nil
}

// Stats returns the counters of p. It takes no lock.
func (p *DensePurger) Stats() DensePurgeStats {
	return DensePurgeStats{Removed: p.removed.Load(), Dropped: p.dropped.Load(), Skipped: p.skipped.Load()}
}

// PurgeRecord implements [undo.RecordPurger].
func (p *DensePurger) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	if rec.TargetKind != undo.TargetDense {
		if p.next == nil {
			return undo.ReleasedID{}, fmt.Errorf("%w: target kind %d", ErrPurgeUnsupported, rec.TargetKind)
		}
		return p.next.PurgeRecord(ctx, tx, rec)
	}
	if tx.State != undo.TxCommitted || rec.Flags&undo.FlagDelete == 0 {
		// Only a committed delete stamp leaves dense work: rollback removed
		// a rolled-back insert's entry, and a reweight frees nothing.
		return undo.ReleasedID{}, nil
	}
	k, err := checkDenseUndo(rec)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	node := rec.TargetID
	cur, found, err := p.s.Get(ctx, node, k)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if !found {
		// The ordinary case: purge visited the relationship's record first,
		// which removes the entry and completes the drop, on a re-run too
		// (removeRelEntries).
		p.skipped.Add(1)
		return undo.ReleasedID{}, nil
	}
	ok, err := VersionGuard(cur.Header, tx, rec.Ptr)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if !ok {
		p.skipped.Add(1)
		return undo.ReleasedID{}, nil
	}
	if !cur.Header.Has(FlagDeleted) {
		return undo.ReleasedID{}, corrupt("dense delete undo record whose head is not a delete stamp")
	}
	removed, err := p.rm.remove(ctx, tx, node, rec.Key)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if removed {
		p.removed.Add(1)
	} else {
		p.skipped.Add(1)
	}
	dropped, err := p.rm.dropEmpty(ctx, node)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if dropped {
		p.dropped.Add(1)
	}
	return undo.ReleasedID{}, nil
}

// remove deletes the entry key of node's sub-tree in one PURGE REMOVE record
// of tx, taking its WAL credits before the tree latches the leaf (§15.1, 3390
// C8), and reports whether the entry was there. The entry's writers are
// serialised by its relationship's claim, and a relationship id is reused only
// after purge removed the relationship's entries and released the id (§9.3,
// 3436 DECISION 4636), so the dead version read by the caller's guard is the
// one removed.
func (r *denseRemover) remove(ctx context.Context, tx undo.PurgeTx, node uint64, key []byte) (bool, error) {
	w := r.s.wal
	if err := w.AcquireCredits(ctx, &r.credits, densePurgeCredits); err != nil {
		return false, fmt.Errorf("record: dense purge record credits: %w", err)
	}
	defer w.ReleaseCredits(&r.credits)
	r.lg.Logger, r.lg.Credits, r.lg.TxID, r.lg.Type = r.s.nodes.logger, &r.credits, tx.TxID, wal.RecPurge
	r.lg.Main = wal.AppendPurgeMain(r.lg.Main[:0], wal.PurgeRemove, nil)
	tree := r.s.forest.Subtree(node)
	found, err := tree.Delete(ctx, key, &r.lg)
	if errors.Is(err, btree.ErrTreeNotFound) || (err == nil && !found) {
		return false, nil
	}
	if err != nil && !found {
		return false, err
	}
	// found: the delete is logged; an error is that of the merge after it.
	return true, err
}

// dropEmpty drops node's sub-tree when it is one empty root leaf
// (btree.Forest.DropEmpty) and reports whether it did.
func (r *denseRemover) dropEmpty(ctx context.Context, node uint64) (bool, error) {
	dropped, err := r.s.forest.DropEmpty(ctx, node)
	if err != nil {
		return false, fmt.Errorf("record: drop empty dense sub-tree of node %d: %w", node, err)
	}
	return dropped, nil
}

// removeRelEntries removes the dense entries of relationship id, deleted by
// the committed transaction tx with endpoints src, dst and type t — the
// entries RelWriter.Delete delete-stamped: (t, LOOP, src, id) at src for a
// self-loop, else (t, OUT, dst, id) at src and (t, IN, src, id) at dst — each
// in its own PURGE REMOVE record (txid tx), and drops a sub-tree left empty.
// It returns the number of entries removed.
//
// [SlotPurger] calls it while the relationship's head is still tx's delete
// stamp, before the PURGE REMOVE record that releases the id, so the id is
// never reused while an entry naming it remains (3436 DECISION 4636): a reuse
// with the same (type, direction, neighbour) would otherwise meet the dead
// entry's key. The id is not released yet, so every entry keyed by it
// belongs to this relationship, which tx deleted: a present entry must be
// tx's delete stamp, and anything else is corruption. An entry already absent
// (inline adjacency, or removed by an earlier run that a crash, the end of its
// context or a busy page latch stopped) is skipped, so a re-run is idempotent,
// and completes the drop of the sub-tree; the dense-entry undo records of tx
// that purge visits afterwards find their entries gone and change nothing.
func (r *denseRemover) removeRelEntries(ctx context.Context, tx undo.PurgeTx, id, src, dst uint64, t uint32) (uint64, error) {
	type end struct {
		node uint64
		k    DenseKey
	}
	var buf [2]end
	ends := buf[:0]
	if src == dst {
		ends = append(ends, end{src, DenseKey{Nbr: src, RelID: id, Type: t, Dir: DirLoop}})
	} else {
		ends = append(ends,
			end{src, DenseKey{Nbr: dst, RelID: id, Type: t, Dir: DirOut}},
			end{dst, DenseKey{Nbr: src, RelID: id, Type: t, Dir: DirIn}})
	}
	var removed uint64
	var key [DenseKeyBytes]byte
	for _, en := range ends {
		node, k := en.node, en.k
		e, found, subtree, err := r.s.lookup(ctx, node, k)
		if err != nil {
			return removed, err
		}
		if !found {
			if subtree {
				// Only a re-run finds the sub-tree without the entry: an
				// earlier one removed the entry, and may have stopped before
				// it dropped the sub-tree (rmp #3961).
				if _, err := r.dropEmpty(ctx, node); err != nil {
					return removed, err
				}
			}
			continue
		}
		h := e.Header
		if !h.InUse() || !h.Has(FlagDeleted) {
			return removed, corrupt("deleted relationship's dense entry is not a delete stamp")
		}
		if h.Stamp != tx.TxID && h.Stamp != mvcc.FrozenTS && (tx.CommitTS == 0 || h.Stamp != tx.CommitTS) {
			return removed, corrupt("deleted relationship's dense entry carries another transaction's stamp")
		}
		k.put(&key)
		ok, err := r.remove(ctx, tx, node, key[:])
		if err != nil {
			return removed, err
		}
		if ok {
			removed++
		}
		if _, err := r.dropEmpty(ctx, node); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

var _ undo.RecordPurger = (*DensePurger)(nil)
