package paged

import (
	"context"
	"errors"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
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

// # Unchanged pages (rmp #4178)
//
// A read notes the LSN of the node's page, taken before the read, when the version it met, the
// newest one, is visible to the transaction. Each change of a node is logged and gives the page a
// new LSN, higher than every one before. So when the page has that LSN at the commit, the version
// that was read is the newest one still, and committed: the check would pass, and the node is
// not read again. A node whose newest version is the transaction's own needs no check either:
// nobody else can write it before the transaction ends.

// countRead is one recorded read.
type countRead struct {
	labels []uint32 // sorted; never modified after it is stored
	id     uint64
	lsn    uint64 // LSN of the node's page before the read; noPageLSN proves nothing
	own    bool   // the newest version is the transaction's own
}

// noPageLSN is no page LSN: the end of the log never comes there.
const noPageLSN = math.MaxUint64

// countReads holds the node labels the transaction's count deltas were computed from. It is owned
// by its transaction.
type countReads struct {
	index map[uint64]int // node id to its place in reads
	reads []countRead    // in the order of the first read, so nodes of one page follow each other
	// arena backs the recorded label sets, so recording a read appends to a
	// buffer the pooled transaction keeps instead of allocating a copy per
	// node (task 3527). A recorded set is never modified after it is stored;
	// an append that reallocates leaves the earlier sets in the old array.
	arena []uint32
}

// countReadBytes is the size of a countRead.
const countReadBytes = 48

// reset forgets every read, keeping the map and, up to the retained-scratch
// bound, the reads and the arena.
func (c *countReads) reset() {
	clear(c.index)
	if cap(c.arena)*4 > maxRetainedScratch {
		c.arena = nil
	}
	c.arena = c.arena[:0]
	if cap(c.reads)*countReadBytes > maxRetainedScratch {
		c.reads = nil
	}
	clear(c.reads) // they hold label sets of old arenas
	c.reads = c.reads[:0]
}

// of returns the recorded read of node id, or nil. It is valid until the next read is recorded.
func (c *countReads) of(id uint64) *countRead {
	if i, ok := c.index[id]; ok {
		return &c.reads[i]
	}
	return nil
}

// add records the first read of a node.
func (c *countReads) add(r countRead) {
	if c.index == nil {
		c.index = make(map[uint64]int)
	}
	c.index[r.id] = len(c.reads)
	c.reads = append(c.reads, r)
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
// refuses the transaction at once. A node whose page has not changed since the first
// read is not read again.
func (t *Tx[N, W]) countLabelsOf(ctx context.Context, id uint64, dst []uint32) ([]uint32, bool, error) {
	lsn, err := t.g.nodePageLSN(ctx, id) // before the read
	if err != nil {
		return dst, false, err
	}
	if r := t.creads.of(id); r != nil && !r.own && lsn != noPageLSN && r.lsn == lsn {
		// Its newest version was visible to an earlier snapshot of the transaction, so
		// to this one too.
		return append(dst, r.labels...), true, nil
	}
	out, own, ok, err := t.newestLabels(ctx, id, dst)
	if err != nil {
		return out, false, err
	}
	if !ok { // the newest version is not the one the transaction sees
		if out, ok, err = t.labelsOf(ctx, id, dst); err != nil || !ok {
			return out, ok, err
		}
		lsn = noPageLSN
	}
	return out, true, t.noteCountLabels(countRead{id: id, lsn: lsn, own: own}, out)
}

// newestLabels appends the labels of the newest version of node id to dst when the transaction
// sees that version; own reports that it is the transaction's. ok is false when it sees an
// older version or none.
func (t *Tx[N, W]) newestLabels(ctx context.Context, id uint64, dst []uint32) (_ []uint32, own, ok bool, err error) {
	nbuf, charged := t.g.work.nodeBufs.get()
	defer t.g.work.nodeBufs.put(nbuf, charged)
	rec, err := t.readForCount(ctx, id, nbuf)
	if err != nil {
		return dst, false, false, err
	}
	if !rec.InUse() || rec.Slot.Header.Has(record.FlagDeleted) {
		return dst, false, false, nil
	}
	txid := t.txid.Load()
	ts, err := t.g.c.Status.StampTS(rec.Slot.Header.Stamp, txid)
	if err != nil || !mvcc.Visible(ts, t.startTS, txid) {
		return dst, false, false, err
	}
	body, err := rec.Parse(t.g.c.Nodes.EntryBytes())
	if err != nil {
		return dst, false, false, err
	}
	if _, chained := body.LabelChain(); chained {
		dst, err = t.nodeLabels(ctx, id, &body, nil, dst)
	} else {
		dst = body.AppendLabels(dst)
	}
	return dst, ts == txid, err == nil, err
}

// readForCount copies the newest version of node id into buf.
func (t *Tx[N, W]) readForCount(ctx context.Context, id uint64, buf *record.NodeBuffer) (*record.NodeRecord, error) {
	if f := t.g.c.countRead; f != nil {
		f(id) // test seam (rmp #4178); nil in production
	}
	return t.g.c.Nodes.Read(ctx, id, buf)
}

// nodePageLSN returns the LSN of the page of node id, or noPageLSN when a writer has the page.
func (g *Graph[N, W]) nodePageLSN(ctx context.Context, id uint64) (uint64, error) {
	page, _, ok := record.NodeLocation(id)
	if !ok {
		return noPageLSN, nil // the read rules on the id
	}
	f, err := g.c.Pager.Fault(ctx, pagefile.FileKindNodes, page)
	switch {
	case errors.Is(err, pagecache.ErrPageOutOfRange):
		return noPageLSN, nil // as above: an id far past the end names no node (rmp #4052)
	case err != nil:
		return noPageLSN, err
	}
	v, ok := g.c.Frames.OptimisticBegin(f, pagecache.MakeBinding(uint8(pagefile.FileKindNodes), page))
	if !ok {
		return noPageLSN, nil
	}
	var w [1]uint64
	g.c.Arena.CopyWords(f, 0, w[:]) // word 0 of a page is its LSN (format §4.1)
	if !g.c.Frames.Validate(f, v) {
		return noPageLSN, nil
	}
	return w[0], nil
}

// noteCountLabels records labels as what the count deltas of node r.id were
// computed from, in the read that r describes.
func (t *Tx[N, W]) noteCountLabels(r countRead, labels []uint32) error {
	prev := t.creads.of(r.id)
	if prev == nil {
		r.labels = t.creads.keep(labels)
		t.creads.add(r)
		return nil
	}
	if sameLabels(prev.labels, labels) {
		prev.lsn, prev.own = r.lsn, r.own
		return nil
	}
	return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, 0, t.startTS, t.txid.Load()))
}

// ownLabelWrite is called by [Tx.writeNode] with the labels of node id before
// (oldL) and after (newL) the transaction's own write. A recorded read must
// still hold when the transaction overwrites the node; its own relabel then
// becomes what later deltas are computed from.
func (t *Tx[N, W]) ownLabelWrite(id uint64, oldL, newL []uint32) error {
	prev := t.creads.of(id)
	if prev == nil {
		return nil
	}
	if !sameLabels(prev.labels, oldL) {
		return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreNodeLabels, 0, t.startTS, t.txid.Load()))
	}
	prev.labels, prev.own = t.creads.keep(newL), true
	return nil
}

// validateCountReads re-checks every recorded read at commit: the node's
// newest version must be the transaction's own, or carry the recorded labels;
// when it is another transaction's version still in flight, the committed
// version it replaces must carry them too. Otherwise the transaction is
// doomed with a serialization conflict. A node is read only when its page has
// changed since the first read (see the file comment).
func (t *Tx[N, W]) validateCountReads(ctx context.Context) error {
	if len(t.creads.reads) == 0 {
		return nil
	}
	nbuf, charged := t.g.work.nodeBufs.get()
	defer t.g.work.nodeBufs.put(nbuf, charged)
	at, now := uint64(math.MaxUint64), uint64(noPageLSN) // the last page looked at, and its LSN
	for i := range t.creads.reads {
		r := &t.creads.reads[i]
		if r.own {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.lsn != noPageLSN {
			if page, _, _ := record.NodeLocation(r.id); page != at {
				var err error
				if now, err = t.g.nodePageLSN(ctx, r.id); err != nil {
					return err
				}
				at = page
			}
			if now == r.lsn {
				continue
			}
		}
		rec, err := t.readForCount(ctx, r.id, nbuf)
		if err != nil {
			return err
		}
		if err := t.validateCountRead(ctx, r.id, r.labels, rec); err != nil {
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
