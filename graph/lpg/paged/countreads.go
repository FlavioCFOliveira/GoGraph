package paged

import (
	"context"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The read set of the derived relationship counters (sprint 382 decision
// D593, task 3484 FINDING 5432).
//
// The D(label, type, dir) and T(labelA, type, labelB) deltas are computed from
// labels a transaction reads but does not write: the endpoints' labels of a
// relationship it creates or deletes, the neighbours' labels of a node it
// relabels. Two transactions that each read what the other writes both
// commit (their write sets are disjoint), and the counters fold away from
// the truth — negative, after a later retraction. So every such read is
// recorded, and the commit re-checks it ([Tx.validateCountReads]): the node's
// newest version must carry the labels the delta was computed from, or be the
// transaction's own; a version with other labels — committed, or of another
// transaction still in flight, or replacing a committed version with other
// labels — refuses the commit with a serialization conflict. An in-flight
// version that keeps the labels (a property write on the node) is no
// conflict: a dense insert does not claim the hub (D19). Both transactions
// write before they validate, so of two that read each other's writes at
// least one sees the other's label write.
//
// The relabelled node's own adjacency is the other read: a dense insert does
// not claim the node header, so [Tx.relabelCounts] rules on the node's dense
// entries after the relabel is written ([record.Claims.CheckDenseDelete]).

// countReads maps a node id to the sorted labels the transaction's count
// deltas were computed from. It is owned by its transaction.
type countReads struct {
	labels map[uint64][]uint32
	// arena backs the recorded label sets, so recording a read appends to a
	// buffer the pooled transaction keeps instead of allocating a copy per
	// node (task 3527). A recorded set is never modified after it is stored;
	// an append that reallocates leaves the earlier sets in the old array.
	arena []uint32
}

// reset forgets every read, keeping the map and, up to the retained-scratch
// bound, the arena.
func (c *countReads) reset() {
	clear(c.labels)
	if cap(c.arena)*4 > maxRetainedScratch {
		c.arena = nil
	}
	c.arena = c.arena[:0]
}

// keep returns a sorted copy of labels held in the arena.
func (c *countReads) keep(labels []uint32) []uint32 {
	start := len(c.arena)
	c.arena = append(c.arena, labels...)
	out := c.arena[start:len(c.arena):len(c.arena)]
	slices.Sort(out)
	return out
}

// countLabelsOf is [Tx.labelsOf] for labels a count delta is computed from:
// the read is recorded, and a second read of the same node that disagrees
// with the first (a newer statement snapshot of a bounded transaction, D574)
// refuses the transaction at once.
func (t *Tx[N, W]) countLabelsOf(ctx context.Context, id uint64, dst []uint32) ([]uint32, bool, error) {
	out, ok, err := t.labelsOf(ctx, id, dst)
	if err != nil || !ok {
		return out, ok, err
	}
	return out, true, t.noteCountLabels(id, out)
}

// noteCountLabels records labels as what node id's count deltas were
// computed from.
func (t *Tx[N, W]) noteCountLabels(id uint64, labels []uint32) error {
	if t.creads.labels == nil {
		t.creads.labels = make(map[uint64][]uint32)
	}
	prev, seen := t.creads.labels[id]
	if !seen {
		t.creads.labels[id] = t.creads.keep(labels)
		return nil
	}
	if sameLabels(prev, labels) {
		return nil
	}
	return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, 0, t.startTS, t.txid.Load()))
}

// ownLabelWrite is called by [Tx.writeNode] with the labels of node id before
// (oldL) and after (newL) the transaction's own write. A recorded read must
// still hold when the transaction overwrites the node; its own relabel then
// becomes what later deltas are computed from.
func (t *Tx[N, W]) ownLabelWrite(id uint64, oldL, newL []uint32) error {
	prev, seen := t.creads.labels[id]
	if !seen {
		return nil
	}
	if !sameLabels(prev, oldL) {
		return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, 0, t.startTS, t.txid.Load()))
	}
	t.creads.labels[id] = t.creads.keep(newL)
	return nil
}

// validateCountReads re-checks every recorded read at commit: the node's
// newest version must be the transaction's own, or carry the recorded labels;
// when it is another transaction's version still in flight, the committed
// version it replaces must carry them too. Otherwise the transaction is
// doomed with a serialization conflict.
func (t *Tx[N, W]) validateCountReads(ctx context.Context) error {
	if len(t.creads.labels) == 0 {
		return nil
	}
	nbuf, charged := t.g.work.nodeBufs.get()
	defer t.g.work.nodeBufs.put(nbuf, charged)
	for id, want := range t.creads.labels {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, err := t.g.c.Nodes.Read(ctx, id, nbuf)
		if err != nil {
			return err
		}
		if err := t.validateCountRead(ctx, id, want, rec); err != nil {
			return err
		}
	}
	return nil
}

// validateCountRead is [Tx.validateCountReads] for node id, whose count
// deltas were computed from the sorted labels want, given rec, the node's
// newest version as [record.NodeStore.Read] copied it. The stamp is resolved
// after the copy, so the version may have ended in between.
func (t *Tx[N, W]) validateCountRead(ctx context.Context, id uint64, want []uint32, rec *record.NodeRecord) error {
	txid := t.txid.Load()
	g := t.g
	ts, err := g.c.Status.StampTS(rec.Slot.Header.Stamp, txid)
	if err != nil {
		return err
	}
	if ts == txid {
		return nil // own version: ruled on by ownLabelWrite
	}
	if ts == mvcc.AbortedTS {
		// The copied version was withdrawn after the copy: a writer's
		// rollback ended between the read and the stamp resolution (the
		// status is ABORTED only once every version is restored), so the
		// node carries the committed version the rollback restored. Judge
		// that version; the copy's labels are not the node's, and its label
		// chain may already be freed.
		return t.checkCommittedLabels(ctx, id, want, ts)
	}
	inFlight := ts >= mvcc.TxIDBase
	if !rec.InUse() || rec.Slot.Header.Has(record.FlagDeleted) {
		return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, txid))
	}
	body, err := rec.Parse(g.c.Nodes.EntryBytes())
	if err != nil {
		return err
	}
	if _, chained := body.LabelChain(); inFlight && chained {
		// A rollback may free an in-flight version's label chain while
		// it is read: refuse rather than read it.
		return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, txid))
	}
	spec := body.Spec(t.scratch.labels[:0], t.scratch.dense[:0])
	got, err := t.nodeLabels(ctx, id, &body, &spec, t.scratch.oldLbl[:0])
	if err != nil {
		return err
	}
	t.scratch.oldLbl = got
	if !sameLabels(want, got) {
		return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, txid))
	}
	if !inFlight {
		return nil
	}
	// An in-flight version that keeps the labels (a property write, a
	// relabel reverted) is no conflict, whether it commits or rolls back,
	// provided the committed version it replaces carries them too: a
	// rollback restores that version. A label write the holder makes
	// later is ruled on by the holder's own checks, which see this
	// transaction's write (written before this validation).
	return t.checkCommittedLabels(ctx, id, want, ts)
}

// checkCommittedLabels dooms the transaction with a serialization conflict
// on ts unless node id's newest committed version carries the sorted labels
// want.
func (t *Tx[N, W]) checkCommittedLabels(ctx context.Context, id uint64, want []uint32, ts uint64) error {
	got, err := t.committedLabels(ctx, id, t.scratch.oldLbl[:0])
	if err != nil {
		return err
	}
	if got != nil {
		t.scratch.oldLbl = got
	}
	if got == nil || !sameLabels(want, got) {
		return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, t.txid.Load()))
	}
	return nil
}

// committedLabels returns the labels of node id's newest committed version
// (the clock's read timestamp), or nil when no committed version exists. A
// version a writer still in flight replaces is visible at that timestamp:
// the writer's snapshot saw it, and the read timestamp never moves back.
func (t *Tx[N, W]) committedLabels(ctx context.Context, id uint64, dst []uint32) ([]uint32, error) {
	cur := t.g.c.Kernel.NodeCursor()
	defer cur.Close()
	s := mvcc.Snapshot{StartTS: t.g.c.Clock.ReadTS(), TxID: t.txid.Load(), CID: mvcc.AllOwnWrites}
	ok, err := cur.Single(ctx, s, id)
	if err != nil || !ok {
		return nil, err
	}
	out, err := cur.Labels(dst[:0])
	if out == nil {
		out = []uint32{}
	}
	return out, err
}

// sortedLabels returns a sorted copy of labels.
func sortedLabels(labels []uint32) []uint32 {
	out := slices.Clone(labels)
	slices.Sort(out)
	return out
}

// sameLabels reports whether the sorted set want equals the set got.
func sameLabels(want, got []uint32) bool {
	if len(want) != len(got) {
		return false
	}
	if slices.IsSorted(got) {
		return slices.Equal(want, got)
	}
	return slices.Equal(want, sortedLabels(got))
}
