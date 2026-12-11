package record

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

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

	lg      btree.RecordLogger
	credits wal.Credits

	removed, dropped, skipped atomic.Uint64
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
	return &DensePurger{s: s, next: next}, nil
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
	if err := p.remove(ctx, tx, node, rec.Key); err != nil {
		return undo.ReleasedID{}, err
	}
	dropped, err := p.s.forest.DropEmpty(ctx, node)
	if err != nil {
		return undo.ReleasedID{}, fmt.Errorf("record: drop empty dense sub-tree of node %d: %w", node, err)
	}
	if dropped {
		p.dropped.Add(1)
	}
	return undo.ReleasedID{}, nil
}

// remove deletes the entry key of node's sub-tree in one PURGE REMOVE record
// of tx, taking its WAL credits before the tree latches the leaf (§15.1, 3390
// C8). The entry's writers are serialised by its relationship's claim, and a
// relationship id is reused only after purge (§9.3), so the dead version read
// by the guard is the one removed.
func (p *DensePurger) remove(ctx context.Context, tx undo.PurgeTx, node uint64, key []byte) error {
	w := p.s.wal
	if err := w.AcquireCredits(ctx, &p.credits, densePurgeCredits); err != nil {
		return fmt.Errorf("record: dense purge record credits: %w", err)
	}
	defer w.ReleaseCredits(&p.credits)
	p.lg.Logger, p.lg.Credits, p.lg.TxID, p.lg.Type = p.s.nodes.logger, &p.credits, tx.TxID, wal.RecPurge
	p.lg.Main = wal.AppendPurgeMain(p.lg.Main[:0], wal.PurgeRemove, nil)
	tree := p.s.forest.Subtree(node)
	found, err := tree.Delete(ctx, key, &p.lg)
	if errors.Is(err, btree.ErrTreeNotFound) || (err == nil && !found) {
		p.skipped.Add(1)
		return nil
	}
	if err != nil && !found {
		return err
	}
	// found: the delete is logged; an error is that of the merge after it.
	p.removed.Add(1)
	return err
}

var _ undo.RecordPurger = (*DensePurger)(nil)
