package record

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// Write claims over records (sprint 382 task 3426, catalogue need N43; gap
// analysis §13.1; decisions D1a, D8b, D19).
//
// A record's newest version is its claim: the writer stamps it with its txid
// in place, and the stamp holds until the commit-status entry is published.
// [Claims] adapts one transaction's [mvcc.Claimant] to the claim checks the
// record stores run inside their plans ([NodeClaim], [RelClaim]):
// [NodeStore.Write] and [RelStore.Write] latch the page and re-check the slot
// unchanged since the copy the plan ruled on, so a granted claim holds under
// the exclusive latch through the undo append and the in-place write.
//
// Units of conflict:
//
//   - Node record: labels, properties, existence and the sparse inline
//     adjacency of both directions share one stamp (D8b), so an edge A→B with
//     both groups inline claims both endpoints (D19, user-confirmed).
//   - Relationship record: the record. [RelWriter] writes it first, so its
//     claim serialises every writer of the relationship's adjacency entries;
//     dense delete and reweight rely on that.
//   - Dense entry: its own stamp. A dense insert does not claim the node
//     header (no hub contention), so deleting a node must also rule on its
//     dense entries ([Claims.CheckDenseDelete]).

// claimScanCheck is how many dense entries [Claims.CheckDenseDelete] reads
// between two checks of its context.
const claimScanCheck = 1024

// Claims is one transaction's claim checks over node, relationship and dense
// entry records. Every refusal dooms the transaction through its
// [mvcc.Claimant] and returns the [*mvcc.Conflict] that doomed it, which
// wraps [mvcc.ErrSerializationConflict].
//
// A Claims is owned by its transaction. Its methods are safe for concurrent
// use by that transaction's goroutines to the extent its Claimant is
// ([mvcc.Claimant.Check]); [Claims.Reset] must not run concurrently with them.
type Claims struct {
	c     *mvcc.Claimant
	dense *DenseStore
	node  NodeClaim
	rel   RelClaim
}

// NewClaims returns the claim checks of the transaction whose claim state is
// c, ruling on dense entries through dense (nil when the store has no dense
// adjacency, which makes [Claims.CheckDenseDelete] a no-op). The two closures
// [Claims.NodeClaim] and [Claims.RelClaim] return are allocated here, once; a
// transaction keeps its Claims and reuses it with [Claims.Reset].
func NewClaims(c *mvcc.Claimant, dense *DenseStore) *Claims {
	k := &Claims{c: c, dense: dense}
	k.node = func(cur *NodeRecord) error { return k.c.Check(mvcc.StoreAdjacency, cur.Slot.Header.Stamp) }
	k.rel = func(cur *RelRecord) error { return k.c.Check(mvcc.StoreAdjacency, cur.Slot.Header.Stamp) }
	return k
}

// Reset points k at the claim state c of a new transaction.
func (k *Claims) Reset(c *mvcc.Claimant) { k.c = c }

// Node rules on a write, attributed to store, over the node version cur that
// a [NodePlan] is about to replace (a free slot included: its stamp is its
// last committed writer's or zero). Call it first in the plan.
func (k *Claims) Node(store string, cur *NodeRecord) error {
	return k.c.Check(store, cur.Slot.Header.Stamp)
}

// Rel rules on a write, attributed to store, over the relationship version
// cur that a [RelPlan] is about to replace. Call it first in the plan.
func (k *Claims) Rel(store string, cur *RelRecord) error {
	return k.c.Check(store, cur.Slot.Header.Stamp)
}

// NodeClaim returns the [NodeClaim] of the adjacency writes ([AdjWrite.Claim],
// [RelChange.NodeClaim]), attributed to [mvcc.StoreAdjacency]. It allocates
// nothing.
func (k *Claims) NodeClaim() NodeClaim { return k.node }

// RelClaim returns the [RelClaim] of the relationship changes
// ([RelChange.RelClaim]), attributed to [mvcc.StoreAdjacency]. It allocates
// nothing.
func (k *Claims) RelClaim() RelClaim { return k.rel }

// CheckDenseDelete rules on deleting node with respect to its dense entries:
// it refuses — dooming the transaction — when an entry's newest version is
// one the transaction may not overwrite: written by another transaction still
// in flight (a dense insert or delete does not claim the node header), or
// committed after the transaction's snapshot. The transaction's own entries
// and entries committed at or before its snapshot pass.
//
// Call it AFTER the node's delete stamp is written (under the node claim): a
// dense insert that reads the node after the stamp landed is refused by
// [DenseStore.AddAdj] itself, and one that inserted before this scan is seen
// by it. An insert that read the node before the stamp landed and inserts
// after this scan is caught by its own re-read: [DenseStore.AddAdj] re-reads
// the node header after the entry is in (recheckNode) and refuses a node
// delete-stamped meanwhile, so the delete and the insert are write-then-check
// on both sides (3426 FINDING 4614). The delete path must call this method for
// that guarantee to hold; no production caller does yet (task 3434).
//
// It reads the whole sub-tree (none for a node that never went dense), checks
// ctx every [claimScanCheck] entries, and returns ctx's error, the conflict,
// or the cursor's error.
func (k *Claims) CheckDenseDelete(ctx context.Context, node uint64) error {
	if k.dense == nil {
		return nil
	}
	if err := k.c.Err(); err != nil {
		return err
	}
	cur := k.dense.SeekAll(ctx, node, Both)
	defer cur.Close()
	for n := 1; cur.Next(); n++ {
		e := cur.Entry()
		if err := k.c.Check(mvcc.StoreAdjacency, e.Header.Stamp); err != nil {
			return err
		}
		if n%claimScanCheck == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return cur.Err()
}
