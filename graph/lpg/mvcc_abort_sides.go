package lpg

// mvcc_abort_sides.go — MVCC (rmp #2318): withdrawing an aborted transaction's
// writes from the five per-edge side stores, the node-existence records and the
// adjacency conflict stamps.
//
// The reasoning, the measurements and the prior art live in
// mvcc_abort_reclaim.go. What is here is the per-store mechanics, which differ
// only because each store keeps its current value in a differently-shaped map:
// the version chains are all [sideVersions] and all withdraw through
// [sideVersions.withdrawAborted].
//
// Every function here must be called with its shard's write lock held, and must
// apply the restored value before releasing it — a chain that no longer masks a
// value the store has not yet corrected is exactly the exposure this task exists
// to prevent.

import (
	"slices"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// withdrawAbortedEdgeLabels restores the overflow relationship-type store.
//
// The overflow store's value is a flat []LabelID per pair, so the restore is a
// plain assignment or a deletion.
func (g *Graph[N, W]) withdrawAbortedEdgeLabelsLocked(sh *edgeLabelShard) int {
	if sh.v.d == nil {
		return 0
	}
	freed := 0
	for k := range sh.v.d {
		freed += g.withdrawAbortedEdgeLabelLocked(sh, k)
	}
	return freed
}

// withdrawAbortedEdgeLabelLocked is [Graph.withdrawAbortedEdgeLabelsLocked] for
// the one pair k.
func (g *Graph[N, W]) withdrawAbortedEdgeLabelLocked(sh *edgeLabelShard, k edgeKey) int {
	pre, had, n, withdrew := sh.v.withdrawAborted(k)
	if !withdrew {
		return 0
	}
	// The gate counts the overflow labels the map HOLDS, so restoring a list
	// moves it by the difference (rmp #2947). An aborted clear restores
	// labels the clear had subtracted, and an aborted add takes away one it
	// had added; leaving the gate where the aborted write put it let a later
	// read of a pair that still carries overflow labels skip them at zero.
	before := len(sh.overflow[k])
	if had {
		if sh.overflow == nil {
			sh.overflow = make(map[edgeKey][]LabelID, 1)
		}
		sh.overflow[k] = pre
	} else {
		delete(sh.overflow, k)
	}
	if d := len(sh.overflow[k]) - before; d != 0 {
		g.edgeLabelOverflowActive.Add(int64(d))
	}
	return n
}

// withdrawAbortedHandleLabelsLocked restores the per-handle relationship-type
// store, whose value is nested: pair -> handle -> bag.
func (g *Graph[N, W]) withdrawAbortedHandleLabelsLocked(sh *edgeHandleLabelShard) int {
	if sh.v.d == nil {
		return 0
	}
	freed := 0
	for k := range sh.v.d {
		freed += g.withdrawAbortedHandleLabelLocked(sh, k)
	}
	return freed
}

// withdrawAbortedHandleLabelLocked is [Graph.withdrawAbortedHandleLabelsLocked] for the one key k.
func (g *Graph[N, W]) withdrawAbortedHandleLabelLocked(sh *edgeHandleLabelShard, k edgeHandleKey) int {
	pre, had, n, withdrew := sh.v.withdrawAborted(k)
	if !withdrew {
		return 0
	}
	// The zero instMap is a valid empty one, so an absent pair needs no
	// special case: set materialises it and the write-back installs it.
	im := sh.m[k.pair]
	if had {
		im.set(k.handle, pre)
		sh.m[k.pair] = im
		return n
	}
	im.del(k.handle)
	if im.len() == 0 {
		delete(sh.m, k.pair)
	} else {
		sh.m[k.pair] = im
	}
	return n
}

// withdrawAbortedInstanceLabelsLocked restores the by-ordinal relationship-type
// store, whose value is nested: pair -> ordinal -> bag.
func (g *Graph[N, W]) withdrawAbortedInstanceLabelsLocked(sh *edgeInstanceLabelShard) int {
	if sh.v.d == nil {
		return 0
	}
	freed := 0
	for k := range sh.v.d {
		freed += g.withdrawAbortedInstanceLabelLocked(sh, k)
	}
	return freed
}

// withdrawAbortedInstanceLabelLocked is [Graph.withdrawAbortedInstanceLabelsLocked] for the one key k.
func (g *Graph[N, W]) withdrawAbortedInstanceLabelLocked(sh *edgeInstanceLabelShard, k edgeInstanceKey) int {
	pre, had, n, withdrew := sh.v.withdrawAborted(k)
	if !withdrew {
		return 0
	}
	// The zero instMap is a valid empty one, so an absent pair needs no
	// special case: set materialises it and the write-back installs it.
	im := sh.m[k.pair]
	if had {
		im.set(k.idx, pre)
		sh.m[k.pair] = im
		return n
	}
	im.del(k.idx)
	if im.len() == 0 {
		delete(sh.m, k.pair)
	} else {
		sh.m[k.pair] = im
	}
	return n
}

// withdrawAbortedInstancePropsLocked is the by-ordinal property counterpart.
func (g *Graph[N, W]) withdrawAbortedInstancePropsLocked(sh *edgeInstancePropShard) int {
	if sh.v.d == nil {
		return 0
	}
	freed := 0
	for k := range sh.v.d {
		freed += g.withdrawAbortedInstancePropLocked(sh, k)
	}
	return freed
}

// withdrawAbortedInstancePropLocked is [Graph.withdrawAbortedInstancePropsLocked] for the one key k.
func (g *Graph[N, W]) withdrawAbortedInstancePropLocked(sh *edgeInstancePropShard, k edgeInstanceKey) int {
	pre, had, n, withdrew := sh.v.withdrawAborted(k)
	if !withdrew {
		return 0
	}
	// The zero instMap is a valid empty one, so an absent pair needs no
	// special case: set materialises it and the write-back installs it.
	im := sh.m[k.pair]
	if had {
		im.set(k.idx, pre)
		sh.m[k.pair] = im
		return n
	}
	im.del(k.idx)
	if im.len() == 0 {
		delete(sh.m, k.pair)
	} else {
		sh.m[k.pair] = im
	}
	return n
}

// reclaimAbortedLife drops the birth and death records an aborted transaction
// wrote, and reconciles the tombstone bitmap with them.
//
// A life record is a single instant per direction rather than a chain, so its undo
// is its removal — and the removal alone is not enough. A transaction that created
// a node left it ABSENT from the tombstone set and one that removed a node left it
// PRESENT, so dropping the record without correcting the bitmap would let the
// aborted transaction's answer stand as the fallback.
//
// It sweeps every shard, for [Graph.withdrawAbortedAll], collecting every node
// that carries an aborted record or claim, and withdraws them through
// [Graph.reclaimAbortedLifeOf], which an abort also uses for its own records.
func (g *Graph[N, W]) reclaimAbortedLife() int {
	active := g.nodeLifeActive.Load()
	if active <= 0 {
		return 0
	}
	// Not presized: the gate counts every record and claim held, committed ones
	// included, so it can exceed the aborted ids this sweep collects by orders
	// of magnitude (#3362 audit R1). Append growth is bounded by what is found.
	var ids []graph.NodeID
	for i := range g.nodeLifeShards {
		sh := &g.nodeLifeShards[i]
		sh.mu.Lock()
		for id, st := range sh.born {
			if st.at() == mvcc.AbortedTS {
				ids = append(ids, id)
			}
		}
		if h := g.reclaimAbortedLifeHookForTest; h != nil {
			h(sh)
		}
		// THE PAIR IS DECIDED TOGETHER (rmp #2949). The abort that makes a
		// record's timestamp read AbortedTS is an atomic store by the
		// transaction's own goroutine, taken under no shard lock, so it can land
		// after the loop above passed over this node's birth as not yet aborted
		// and before this loop reads its death. The node is collected here
		// anyway, and [abortedLifeTarget] reads the birth and the death as one
		// observation of their shared commit record. Withdrawing the death alone
		// split the pair: the birth, left for a later pass, was taken for a
		// create and tombstoned a node that was alive before the transaction —
		// the node of a rolled-back DETACH DELETE vanished for every reader,
		// measured at about one in 20000 concurrent runs of the straddler
		// enumeration's case.
		for id, st := range sh.died {
			if st.at() == mvcc.AbortedTS {
				ids = append(ids, id)
			}
		}
		for id, c := range sh.claim {
			if c.at() == mvcc.AbortedTS {
				ids = append(ids, id)
			}
		}
		sh.mu.Unlock()
	}
	if len(ids) == 0 {
		return 0
	}
	return g.reclaimAbortedLifeOf(ids)
}

// reclaimAbortedLifeOf withdraws the aborted node-life records and claims of the
// nodes ids and reconciles the tombstone bitmap with them. ids is the node-life
// write set of one aborted transaction, whose record is already marked aborted
// (ACID audit round 6, finding M1), or the nodes [Graph.reclaimAbortedLife]
// collected. It sorts ids and drops repeats in place, so a node entered more
// than once is locked and probed once. The caller holds the sweeper slot, so no
// other withdrawal or reclamation runs meanwhile.
//
// # The bitmap flips BEFORE the records go (rmp #3362)
//
// The withdrawal runs in two passes over ids. The first reads each node's
// records under its shard lock and plans the state the node returns to; the
// tombstone bitmap is then flipped to that state; the second pass deletes the
// records. The bitmap is flipped OUTSIDE the life shard lock, because the
// tombstone mutators take a lock of their own and taking it under a shard lock
// inverts the order [Graph.revive] documents.
//
// The order is what keeps every writer's existence verdict sound. A writer
// decides from the stored bitmap, read with no lock, and then tests the node's
// life head under the shard lock: [Graph.removeNodeInfo] takes a node the bitmap
// calls dead for already removed, and [Graph.existenceNoOpAdmits] admits a
// creation of a node the bitmap calls alive as a no-op. While an aborted record
// is in place its head refuses every such writer; once it is gone nothing does.
// Deleting the records first therefore left a window in which the bitmap still
// gave the aborted transaction's answer and nothing refused: a removal was
// admitted as a no-op on a node the flip then revived, and a creation on a node
// the flip then tombstoned — acknowledged and lost (seen once under -race in
// TestWriteViewNoOpOverInFlight_SameOp; forced by
// TestLifeWithdrawal_ExistenceVerdictInsideTheWithdrawalIsNotLost).
//
// # The second pass deletes only what the first pass saw aborted
//
// A record the first pass saw aborted is still there, unchanged, when the second
// pass runs: an aborted record is terminal, every writer refuses on it, and the
// sweeper slot excludes every other withdrawal and reclamation. A record the
// first pass saw IN FLIGHT is not covered by that argument: its transaction can
// abort before the second pass and then reads aborted too. Its bitmap flip was
// never planned, so deleting it would leave the aborted write in the bitmap with
// no record, and its own transaction's withdrawal, finding no record, would plan
// nothing either. It is reachable when a full sweep has already withdrawn this
// transaction's own records, so a later writer recorded on the same node before
// this withdrawal took the sweeper slot. The first pass therefore pins what it
// saw ([lifePin], one byte per node) and the second deletes only a pinned
// record; any other is left for its own transaction's withdrawal
// (TestLifeWithdrawal_LaterAbortIsLeftToItsOwner).
func (g *Graph[N, W]) reclaimAbortedLifeOf(ids []graph.NodeID) int {
	if !slices.IsSorted(ids) {
		slices.Sort(ids)
	}
	ids = slices.Compact(ids)
	lw := lifeWithdrawal{markUnborn: g.markUnborn, sizeHint: len(ids)}
	// pins[i] is what pass 1 saw aborted on ids[i] ([lifePin]). It is allocated
	// at the first node with anything aborted, so a withdrawal that finds
	// nothing allocates nothing.
	var pins []lifePin
	for i, id := range ids {
		sh := g.nodeLifeShardFor(id)
		sh.mu.RLock()
		p := lw.planLocked(sh, id)
		sh.mu.RUnlock()
		if p != 0 {
			if pins == nil {
				pins = make([]lifePin, len(ids))
			}
			pins[i] = p
		}
	}
	g.tombstoneAbortedBatch(lw.toTombstone)
	for _, id := range lw.toRevive {
		g.reviveAborted(id)
	}
	if h := g.lifeWithdrawalHookForTest; h != nil {
		h()
	}
	for i, p := range pins {
		if p == 0 {
			continue
		}
		id := ids[i]
		sh := g.nodeLifeShardFor(id)
		sh.mu.Lock()
		lw.withdrawPinnedLocked(sh, id, p)
		sh.dropRecordsIfEmpty()
		if len(sh.claim) == 0 {
			sh.claim = nil
		}
		sh.mu.Unlock()
		if h := g.lifeWithdrawnHookForTest; h != nil {
			h(id)
		}
	}
	return g.finishLifeWithdrawal(&lw)
}

// lifeWithdrawal accumulates what withdrawing aborted life records owes the
// tombstone bitmap, the unborn set and the churn gate. [Graph.reclaimAbortedLifeOf]
// applies the bitmap flips between its two passes, and
// [Graph.finishLifeWithdrawal] settles the rest; both run outside the shard locks.
type lifeWithdrawal struct {
	// markUnborn marks an id unborn. [lifeWithdrawal.withdrawPinnedLocked]
	// calls it UNDER the life-shard lock, before it deletes the aborted birth
	// record, so [Graph.NodeBornAsOf] never sees an aborted first creation as
	// neither recorded nor unborn (WAL v2 step 1, design risk 6). The lock order
	// is life shard, then unbornMu, which is a leaf lock.
	markUnborn  func(graph.NodeID)
	toTombstone []lifeTombstone
	toRevive    []graph.NodeID
	released    []LabelID
	freed       int
	// sizeHint is the number of nodes the withdrawal visits, or zero when it is
	// not known in advance. toTombstone and toRevive each take it as their
	// capacity on their first entry, so a withdrawal of a large write set
	// allocates each list once rather than through repeated append growth,
	// which for a large slice copies about four times its final size
	// (rmp #3125). A list that receives no entry allocates nothing.
	sizeHint int
}

// lifePin is what the first pass of [Graph.reclaimAbortedLifeOf] saw aborted on
// one node: one bit each for an aborted birth record, death record and
// existence claim, zero for nothing aborted. The second pass withdraws a pinned
// record or claim while it still reads aborted.
//
// A bit is exact without the record's seq or the claim's commit record
// (rmp #3371; storage audit FINDING 3901 on #3362) because an aborted record or
// claim is terminal: every writer carrying a transaction refuses on it
// ([writeCtx.conflicts]), reclamation never takes it (AbortedTS is above every
// watermark), and the caller's sweeper slot excludes every other withdrawal. The
// aborted record pass 1 pinned is therefore the one still in place at pass 2,
// and a record pass 1 saw in flight carries no bit and is left to its owner.
// One byte per node replaces a 32 B {id, seq, seq, claim} entry, which a large
// rollback paid per node.
type lifePin uint8

const (
	pinBorn  lifePin = 1 << iota // the birth record read aborted
	pinDied                      // the death record read aborted
	pinClaim                     // the existence claim read aborted
)

// tombstone records that t's node must be left dead.
func (lw *lifeWithdrawal) tombstone(t lifeTombstone) {
	if lw.toTombstone == nil && lw.sizeHint > 0 {
		lw.toTombstone = make([]lifeTombstone, 0, lw.sizeHint)
	}
	lw.toTombstone = append(lw.toTombstone, t)
}

// revive records that id's node must be left alive.
func (lw *lifeWithdrawal) revive(id graph.NodeID) {
	if lw.toRevive == nil && lw.sizeHint > 0 {
		lw.toRevive = make([]graph.NodeID, 0, lw.sizeHint)
	}
	lw.toRevive = append(lw.toRevive, id)
}

// lifeTombstone is one node an aborted birth leaves dead, and whether it had
// never existed before the aborted transaction ([lifeStamp.unbornBefore]).
type lifeTombstone struct {
	id     graph.NodeID
	unborn bool
}

// abortedLifeRecords reads id's birth and death records and whether each is
// aborted. The caller holds sh's lock.
//
// A birth and a death written by one transaction share its commit record, so
// their abort is read ONCE, from the birth: the abort is an atomic store taken
// under no shard lock, and two reads could straddle it and split the pair
// (rmp #2949).
func abortedLifeRecords(sh *nodeLifeShard, id graph.NodeID) (born, died lifeStamp, bornAborted, diedAborted bool) {
	born, hasBorn := sh.born[id]
	died, hasDied := sh.died[id]
	bornAborted = hasBorn && born.at() == mvcc.AbortedTS
	if hasBorn && hasDied && sameTx(born, died) {
		diedAborted = bornAborted
	} else {
		diedAborted = hasDied && died.at() == mvcc.AbortedTS
	}
	return born, died, bornAborted, diedAborted
}

// lifeTarget is the existence a withdrawal of aborted life records returns a
// node to.
type lifeTarget uint8

const (
	lifeUnchanged lifeTarget = iota // no aborted birth or death: nothing to flip
	lifeAlive                       // revive the node
	lifeDead                        // tombstone the node
)

// abortedLifeTarget reports the state id's node must return to once its aborted
// birth and death records are withdrawn — the state immediately before the
// aborted transaction first touched it — and, for a node left dead, whether the
// aborted birth was its first existence. Its arguments are
// [abortedLifeRecords]'s results.
//
//   - An aborted birth AND death are one transaction's whole work on the node
//     and are withdrawn together; the pair's write order encodes the state
//     before them ([aliveBefore]). Deciding each direction independently
//     tombstoned the node and then REVIVED it, so an aborted create+delete left
//     a bare phantom node visible to every reader (rmp #2443). died-then-born —
//     an applied delete the rollback's undo replay revived — means the node was
//     ALIVE when the transaction first touched it (rmp #2445).
//   - A lone aborted birth is a creation or a revival, which leaves the node
//     dead — unless it is the undo replay of a rolled-back DELETE whose death
//     record is already gone ([lifeStamp.wasAlive]), which leaves it alive.
//   - A lone aborted death was a removal of a living node, which leaves it
//     alive: a removal of a node already dead records nothing
//     ([Graph.removeNodeInfo]).
//
// A node left dead is unborn ONLY when the aborted birth was its first existence
// ([lifeStamp.unbornBefore]); the revival of a committed-dead node returns it to
// dead-and-born (ACID audit round 6, finding C2).
func abortedLifeTarget(born, died lifeStamp, bornAborted, diedAborted bool) (target lifeTarget, unborn bool) {
	switch {
	case bornAborted && diedAborted:
		if aliveBefore(born, died) {
			return lifeAlive, false
		}
		return lifeDead, born.unbornBefore
	case bornAborted:
		if born.wasAlive {
			return lifeAlive, false
		}
		return lifeDead, born.unbornBefore
	case diedAborted:
		return lifeAlive, false
	}
	return lifeUnchanged, false
}

// planLocked returns the pin of id's aborted birth and death records and
// aborted claim, and records the bitmap flip withdrawing them owes, as
// [abortedLifeTarget] decides it. It changes no record; for a node with nothing
// aborted it plans nothing and returns zero. The caller holds sh's lock.
func (lw *lifeWithdrawal) planLocked(sh *nodeLifeShard, id graph.NodeID) lifePin {
	var p lifePin
	if c, ok := sh.claim[id]; ok && c.info != nil && c.at() == mvcc.AbortedTS {
		p |= pinClaim
	}
	born, died, bornAborted, diedAborted := abortedLifeRecords(sh, id)
	if bornAborted {
		p |= pinBorn
	}
	if diedAborted {
		p |= pinDied
	}
	if p == 0 {
		return 0
	}
	switch target, unborn := abortedLifeTarget(born, died, bornAborted, diedAborted); target {
	case lifeAlive:
		lw.revive(id)
	case lifeDead:
		lw.tombstone(lifeTombstone{id: id, unborn: unborn})
	}
	return p
}

// withdrawPinnedLocked withdraws the aborted birth and death records and the
// aborted existence claim p pinned, after [Graph.reclaimAbortedLifeOf] has
// flipped the bitmap to the state [lifeWithdrawal.planLocked] planned for them.
// A record or claim is withdrawn only while it is pinned and still reads
// aborted; anything else on the node is another transaction's, left for its own
// withdrawal. The caller holds sh's write lock.
//
// A node left dead whose aborted birth was its first existence is marked unborn
// before the birth record goes. An aborted existence claim
// ([Graph.noteNodeClaim]) is dropped and changes nothing else: it recorded no
// event.
func (lw *lifeWithdrawal) withdrawPinnedLocked(sh *nodeLifeShard, id graph.NodeID, p lifePin) {
	if p&pinClaim != 0 {
		if c, ok := sh.claim[id]; ok && c.info != nil && c.at() == mvcc.AbortedTS {
			delete(sh.claim, id)
			lw.freed++
		}
	}
	born, hasBorn := sh.born[id]
	died, hasDied := sh.died[id]
	bornPinned := p&pinBorn != 0 && hasBorn && born.at() == mvcc.AbortedTS
	diedPinned := p&pinDied != 0 && hasDied && died.at() == mvcc.AbortedTS
	if target, unborn := abortedLifeTarget(born, died, bornPinned, diedPinned); target == lifeDead && unborn {
		lw.markUnborn(id)
	}
	if bornPinned {
		lw.withdrawRecordLocked(sh, true, id, born)
	}
	if diedPinned {
		lw.withdrawRecordLocked(sh, false, id, died)
	}
}

// withdrawRecordLocked withdraws st, id's aborted birth (alive) or death record,
// by putting back the record it displaced (rmp #3001), and deletes the slot only
// when it displaced nothing. A displaced record that is itself aborted is
// stepped over.
//
// Deleting unconditionally lost the displaced commit: a reader older than it fell
// back to the present tombstone bitmap, so a node created after a read
// transaction began reappeared in it once a DETACH DELETE of that node rolled
// back (the undo's revival is a birth that displaces the committed one).
//
// A restored record keeps the churn holds the withdrawn one took, which name the
// node's labels as the restored record's own did: a hold outliving its reason
// only over-counts, the safe direction. The caller holds sh's write lock.
func (lw *lifeWithdrawal) withdrawRecordLocked(sh *nodeLifeShard, alive bool, id graph.NodeID, st lifeStamp) {
	m := sh.died
	if alive {
		m = sh.born
	}
	r := st.displaced
	for r != nil && r.at() == mvcc.AbortedTS {
		r = r.displaced
	}
	if r != nil {
		m[id] = *r
		return
	}
	delete(m, id)
	lw.released = append(lw.released, sh.takeChurnHeld(alive, id)...)
	lw.freed++
}

// finishLifeWithdrawal settles what lw accumulated once its records are gone —
// the record count, the unborn marks and the churn holds — and returns the
// records it freed. The bitmap flips are already applied
// ([Graph.reclaimAbortedLifeOf]). It runs with no life shard lock held.
func (g *Graph[N, W]) finishLifeWithdrawal(lw *lifeWithdrawal) int {
	if lw.freed > 0 {
		g.nodeLifeActive.Add(-int64(lw.freed))
	}
	// The node existed only by the aborted transaction's creation: a first
	// birth, or a create-then-delete pair (rmp #2947, see [Graph.unborn]). A
	// withdrawal built with the hook already marked it under the life-shard lock
	// (WAL v2 step 1), so marking it again here only repeated a lock and a map
	// probe per node (rmp #3125); one built without the hook marks it here.
	if lw.markUnborn == nil {
		for _, t := range lw.toTombstone {
			if t.unborn {
				g.markUnborn(t.id)
			}
		}
	}
	// THE CHURN HOLDS GO LAST, after both flips (rmp #2686). The records are
	// already gone, so the holds are over-counting from the moment they were
	// deleted — but the flips are the instant at which a reader's answer
	// actually changes, and dropping the holds before them would let a reader
	// take the fast path across exactly that transition.
	g.labelChurn.releaseAll(lw.released)
	return lw.freed
}

// tombstoneAborted marks id dead in the bitmap without recording a death
// instant, which is what withdrawing an aborted CREATE means: there is no
// transaction whose removal it would be.
func (g *Graph[N, W]) tombstoneAborted(id graph.NodeID) {
	if !g.IsTombstonedStored(id) {
		// The node is about to stop existing with NO life record to say so, and
		// this call strips no label bitmaps. Any index entry it still carries is
		// therefore a permanent disagreement that nothing will ever revisit, so
		// the churn gate is pinned for those labels before the flip that creates
		// it. See [Graph.pinChurnForDivergentBag] for why the probe is exact
		// rather than blind, and why the ordinary aborted CREATE pins nothing.
		g.pinChurnForDivergentBag(id, false)
	}
	g.tombstoneMu.Lock()
	cur := g.tombstones.Load()
	if cur != nil && cur.Contains(uint64(id)) {
		g.tombstoneMu.Unlock()
		return
	}
	next := roaring64.New()
	if cur != nil {
		next = cur.Clone()
	}
	next.Add(uint64(id))
	// Counter first, bitmap second — see [Graph.removeNodeInfo] (rmp #2687).
	g.tombstoneActive.Add(1)
	g.tombstones.Store(next)
	g.tombstoneMu.Unlock()
	g.BumpTopoGeneration()
}

// tombstoneAbortedBatch is [Graph.tombstoneAborted] for every node in ts, with
// one new tombstone bitmap per batch of ids rather than one per id (rmp #3122,
// #3123): for a batch of at least [releaseBatchMin] ids the union of the
// published bitmap and the batch ([idBatchBitmap]), and for a smaller one a
// copy with the ids added to it.
//
// The bitmap is copy-on-write — readers load it without a lock — so every flip
// copies it whole. One flip per withdrawn creation therefore cost O(N) per node
// and O(N^2) per abort: measured at v0.17.1, the rollback of a statement cut
// after creating 1.45 million nodes copied 1.45 million bitmaps, 42 GB in all,
// and the collector cycles that garbage forced dominated the rollback. Batches
// are sized as [Graph.releaseNeverBorn] sizes its own: at least
// [releaseBatchMin] ids and never more than about 256 copies, so tombstoneMu is
// never held for one copy of an unbounded batch.
//
// The churn gate of every node in a batch is pinned before the batch's flip, as
// [Graph.tombstoneAborted] pins one node's before its own; pinning earlier only
// over-counts, the safe direction. A node already tombstoned is left alone, as
// there. Each batch is published by one atomic store, so a reader sees either
// none or all of its flips.
func (g *Graph[N, W]) tombstoneAbortedBatch(ts []lifeTombstone) {
	if len(ts) == 1 {
		g.tombstoneAborted(ts[0].id)
		return
	}
	batch := max(releaseBatchMin, len(ts)/256)
	var buf []uint64
	if len(ts) >= releaseBatchMin {
		buf = make([]uint64, 0, min(batch, len(ts)))
	}
	for start := 0; start < len(ts); start += batch {
		chunk := ts[start:min(start+batch, len(ts))]
		for _, t := range chunk {
			if !g.IsTombstonedStored(t.id) {
				// See [Graph.tombstoneAborted].
				g.pinChurnForDivergentBag(t.id, false)
			}
		}
		var batchSet *roaring64.Bitmap
		if len(chunk) >= releaseBatchMin {
			buf = buf[:0]
			for _, t := range chunk {
				buf = append(buf, uint64(t.id))
			}
			batchSet = idBatchBitmap(buf)
		}
		g.tombstoneMu.Lock()
		cur := g.tombstones.Load()
		var next *roaring64.Bitmap
		added := 0
		switch {
		case batchSet == nil:
			// A small batch: one copy and a checked add per id costs less than
			// building a second bitmap for the union.
			for _, t := range chunk {
				if cur != nil && cur.Contains(uint64(t.id)) {
					continue
				}
				if next == nil {
					if cur == nil {
						next = roaring64.New()
					} else {
						next = cur.Clone()
					}
				}
				if next.CheckedAdd(uint64(t.id)) {
					added++
				}
			}
		case cur == nil:
			next = batchSet
			added = int(batchSet.GetCardinality())
		default:
			next = roaring64.Or(cur, batchSet)
			added = int(next.GetCardinality() - cur.GetCardinality())
		}
		if added > 0 {
			// Counter first, bitmap second — see [Graph.removeNodeInfo] (rmp #2687).
			g.tombstoneActive.Add(int64(added))
			g.tombstones.Store(next)
		}
		g.tombstoneMu.Unlock()
		if added > 0 {
			g.BumpTopoGeneration()
		}
	}
}

// idBatchBitmap returns a new bitmap holding the ids in buf, which it sorts in
// place so the bitmap is built one container at a time.
//
// The tombstone flips of a batch of at least [releaseBatchMin] ids are applied
// as one set operation with it —
// a union for [Graph.tombstoneAbortedBatch], a difference for
// [Graph.untombstoneReleased] — rather than one checked add or remove per id
// on the copy (rmp #3125). Measured at the five-second reproduction, 6.8
// million ids: the per-id removal took 0.46 s, most of it recounting the
// cardinality of a run container on every call, and split runs one id at a
// time.
func idBatchBitmap(buf []uint64) *roaring64.Bitmap {
	slices.Sort(buf)
	b := roaring64.New()
	b.AddMany(buf)
	return b
}

// abortWithdrawsCreation reports whether removing id, as an inverse in the undo
// replay of transaction tx, may be left to tx's abort: the removal would leave
// exactly the state the abort's withdrawal leaves on its own, so replaying it
// only adds work the abort then takes back (rmp #3122, #3123).
//
// # When it holds
//
// tx is aborting as a whole — its owner abandoned it ([WriteTx.Abandon]) and is
// replaying its undo log ([WriteTx.EnterUndo]) — and id's whole life record is
// one birth by tx itself: a first creation or the revival of an unborn key
// ([lifeStamp.unbornBefore]), which no record displaced, with no death and no
// existence claim beside it, and its label bag is empty. [Graph.endWrite] then
// aborts tx, because abandon is set, and [lifeWithdrawal.withdrawPinnedLocked] takes a
// lone aborted birth of a node that was not alive before to exactly the end
// state the replayed removal and that withdrawal reach together: the birth
// record gone, the id unborn and tombstoned. With an empty bag there is no
// label-bitmap entry for the removal to strip, and no churn to hold.
//
// A transaction whose undo replays a failure WITHOUT aborting is not abandoned,
// and a replay on the panic path runs before anything abandons it, so both keep
// the physical removal.
//
// # Why it is safe to leave the node alive until the withdrawal
//
// The birth record stays tx's, in flight, until [Graph.abortRecord] marks it
// aborted: a snapshot reader cannot see it at any point, and a writer that
// reaches the id meets it as a conflict, as it did for the whole of the
// statement. The removal would have tombstoned the id earlier inside the same
// bracket, and the withdrawal still does so before the bracket ends.
//
// # What it saves, measured
//
// At v0.17.1 the replay of a statement cut after creating 1.45 million nodes
// recorded a death, an exclusive adjacency claim and two write-set entries per
// node, and copied the tombstone bitmap once per node: 6.8 s of the 8.8 s the
// statement overran a one-second deadline, with live heap growing from 484 MB to
// 865 MB while the rollback ran. The abort then withdrew the same records again.
//
// Memgraph aborts a created vertex the same way: its abort walks the
// transaction's own deltas and, for the delta that created a vertex, sets the
// vertex's deleted flag and queues it for the collector in one batch, writing
// no new delta (InMemoryStorage::InMemoryAccessor::Abort,
// src/storage/v2/inmemory/storage.cpp, memgraph master 1aae3aa1, read
// 2026-10-13).
func (g *Graph[N, W]) abortWithdrawsCreation(id graph.NodeID, tx *writeCtx) bool {
	if tx == nil || !tx.abandon || !tx.undoing.Load() || !g.mvccArmed {
		return false
	}
	rec := tx.tx.OpenRecord()
	if rec == nil {
		return false
	}
	if g.nodeLabelBagLids(id) != nil {
		return false
	}
	sh := g.nodeLifeShardFor(id)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	born, ok := sh.born[id]
	if !ok || born.info != rec || !born.unbornBefore || born.wasAlive || born.displaced != nil {
		return false
	}
	if _, ok := sh.died[id]; ok {
		return false
	}
	_, claimed := sh.claim[id]
	return !claimed
}

// reviveAborted clears id from the bitmap without recording a birth instant,
// which is what withdrawing an aborted DELETE means.
func (g *Graph[N, W]) reviveAborted(id graph.NodeID) {
	if g.IsTombstonedStored(id) {
		// The mirror image of [Graph.tombstoneAborted]: the node is about to
		// exist again with no life record, and this call restores no label
		// bitmaps, so a label the bag carries but the index has lost is a
		// permanent disagreement in the LOSING direction — a silently absent
		// row. Pinned before the flip, for the same reason.
		g.pinChurnForDivergentBag(id, true)
	}
	g.tombstoneMu.Lock()
	cur := g.tombstones.Load()
	if cur == nil || !cur.Contains(uint64(id)) {
		g.tombstoneMu.Unlock()
		return
	}
	next := cur.Clone()
	next.Remove(uint64(id))
	// Bitmap first, counter second on the way DOWN, so the count never falls
	// short of the published set — see [Graph.removeNodeInfo] (rmp #2687).
	g.tombstones.Store(next)
	g.tombstoneActive.Add(-1)
	g.tombstoneMu.Unlock()
	g.clearUnborn(id)
	g.BumpTopoGeneration()
}

// clearAbortedOf is [adjVersions.clearAborted] for the nodes ids alone: the
// adjacency-claim write set of one aborted transaction (ACID audit round 6,
// finding M1).
func (av *adjVersions) clearAbortedOf(ids []graph.NodeID) (freed int) {
	for _, id := range ids {
		sh := av.shard(id)
		sh.mu.Lock()
		freed += sh.clearAbortedLocked(id)
		sh.releaseIfEmptyLocked()
		sh.mu.Unlock()
	}
	return freed
}

// clearAbortedLocked clears the aborted sides of id's stamps, dropping the entry
// when no side is left and it keeps no displaced commit, and reports whether it
// dropped it. The caller holds the shard lock.
//
// A cleared side does not take the commit it displaced with it: that commit was
// folded into floorTS when the aborted write overwrote it ([adjStamps.set]), so
// the entry stays, floor alone, until the watermark passes it (rmp #2997).
func (sh *adjVersionShard) clearAbortedLocked(id graph.NodeID) int {
	e := sh.d[id]
	if e == nil {
		return 0
	}
	// One side aborted and the other live: clear only the aborted side, so the
	// live one keeps refusing what it must.
	if stampTS(e.appendInfo) == mvcc.AbortedTS {
		e.appendInfo = nil
	}
	if stampTS(e.exclusiveInfo) == mvcc.AbortedTS {
		e.exclusiveInfo = nil
	}
	// An entry left with no side and no floor records nothing and refuses
	// nothing, so it is dropped now rather than at the next watermark sweep: the
	// common case is an aborted side beside a side that was never set, and
	// keeping those entries held one per node an aborted bulk creation touched
	// until the vacuum ran (rmp #3120).
	if e.appendInfo == nil && e.exclusiveInfo == nil && e.floorTS == 0 {
		delete(sh.d, id)
		return 1
	}
	return 0
}

// clearAborted drops every adjacency conflict stamp an aborted transaction set,
// and reports how many entries it removed.
//
// The stamps carry no pre-image and take no part in a reader's decision, so their
// undo is their removal. [adjVersions.truncate] cannot reach them: it compares
// against the watermark and [mvcc.AbortedTS] is above every watermark there can
// be.
func (av *adjVersions) clearAborted() (freed int) {
	for i := range av.shards {
		sh := &av.shards[i]
		sh.mu.Lock()
		for id := range sh.d {
			freed += sh.clearAbortedLocked(id)
		}
		sh.releaseIfEmptyLocked()
		sh.mu.Unlock()
	}
	return freed
}
