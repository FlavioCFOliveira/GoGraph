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
// transaction's own; a version of another transaction still in flight, or
// committed with other labels, refuses the commit with a serialization
// conflict. Both transactions write before they validate, so of two that read
// each other's writes at least one sees the other's version.
//
// The relabelled node's own adjacency is the other read: a dense insert does
// not claim the node header, so [Tx.relabelCounts] rules on the node's dense
// entries after the relabel is written ([record.Claims.CheckDenseDelete]).

// countReads maps a node id to the sorted labels the transaction's count
// deltas were computed from. It is owned by its transaction.
type countReads struct {
	labels map[uint64][]uint32
}

// reset forgets every read, keeping the map.
func (c *countReads) reset() { clear(c.labels) }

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
		t.creads.labels[id] = sortedLabels(labels)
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
	t.creads.labels[id] = sortedLabels(newL)
	return nil
}

// validateCountReads re-checks every recorded read at commit: the node's
// newest version must be the transaction's own, or carry the recorded labels.
// Another transaction's version still in flight, or a version with other
// labels, dooms the transaction with a serialization conflict.
func (t *Tx[N, W]) validateCountReads(ctx context.Context) error {
	if len(t.creads.labels) == 0 {
		return nil
	}
	txid := t.txid.Load()
	g := t.g
	for id, want := range t.creads.labels {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, err := g.c.Nodes.Read(ctx, id, &t.nbuf)
		if err != nil {
			return err
		}
		stamp := rec.Slot.Header.Stamp
		ts, err := g.c.Status.StampTS(stamp, txid)
		if err != nil {
			return err
		}
		switch {
		case ts == txid:
			continue // own version: ruled on by ownLabelWrite
		case ts >= mvcc.TxIDBase && ts != mvcc.AbortedTS:
			return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, txid))
		}
		var got []uint32
		if rec.InUse() && !rec.Slot.Header.Has(record.FlagDeleted) {
			body, err := rec.Parse(g.c.Nodes.EntryBytes())
			if err != nil {
				return err
			}
			spec := body.Spec(t.scratch.labels[:0], t.scratch.dense[:0])
			if got, err = t.nodeLabels(ctx, id, &body, &spec, t.scratch.oldLbl[:0]); err != nil {
				return err
			}
			t.scratch.oldLbl = got
		} else {
			return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, txid))
		}
		if !sameLabels(want, got) {
			return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, ts, t.startTS, txid))
		}
	}
	return nil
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
