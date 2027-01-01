// Package kernel is the storage cursor API of the paged engine (sprint 382
// task 3431, catalogue need N48; docs/research/sprint-382/phase2-gap-analysis.md
// §1.2, §1.3, §6.2; decisions D2b, D6b, D8b, D18, D24): the one read surface
// through which graph/lpg, the Cypher executor, search, CSR projection and
// interchange read the paged store, instead of reaching into its record,
// index and count internals.
//
// # Responsibility
//
// kernel owns the read cursors, each opened at a reader's [mvcc.Snapshot]
// (start timestamp, own transaction and statement cid):
//
//   - [NodeCursor]: one node by id ([NodeCursor.Single]) or every node of an
//     id range ([NodeCursor.Scan]); labels and properties of the visible
//     version;
//   - [RelCursor]: one relationship by id or every relationship of an id
//     range; endpoints, type, weight and properties;
//   - [RelTraversalCursor]: the relationships of one node for a direction
//     and a set of types, merging the inline adjacency groups and the dense
//     sub-tree (ExpandAll), optionally restricted to one neighbour
//     (ExpandInto);
//   - [PropertyCursor]: the properties of a node or relationship version;
//   - [LabelScanCursor]: the nodes carrying a label, or the relationships of a
//     type, from the token indexes;
//   - [IndexSeekCursor]: equality and range seeks of a property index;
//   - [CountCursor]: the counters of the durable count store, exact or
//     declined (D24).
//
// # Boundaries
//
// kernel writes nothing and owns no on-disk structure. Record layouts,
// version chains and visibility belong to store/record, index trees and their
// D9a recheck to store/index, counters to graph/index/count, the page cache and
// its scan rings to store/pagecache. Tokens, user keys and schema records are
// read through their own stores (store/record TokenStore, UserKeys,
// SchemaStore). Transactions, the snapshot and the statement cid are the
// caller's: every cursor takes the [mvcc.Snapshot] it reads at. kernel does
// not re-host graph/lpg (task 3434) and does not plan queries.
//
// # Order
//
// A traversal emits relationships in one order whatever their representation:
// relationship type ascending, then the direction segments the traversal reads
// (OUT then LOOP for [record.Outgoing], LOOP then IN for [record.Incoming],
// OUT, LOOP, IN for [record.Both], each self-loop once), then neighbour id,
// then relationship id (task 3391 DECISION 4246). Whether a type is held
// inline or dense is read from the node version visible at the snapshot, so a
// sparse → dense move never changes what a reader sees or the order it sees
// it in. Scans emit ids in ascending order.
//
// # Visibility
//
// Every record a cursor returns is the version its snapshot sees
// (store/record Visibility): committed before the snapshot's start, or written
// by the reader's own transaction at a cid below the snapshot's cid (read
// own writes, statement visibility). Index candidates are rechecked by
// store/index; counts add the reader's own uncommitted deltas. Once the reader
// of a snapshot has ended ([mvcc.Snapshot.Ended]), a cursor at it stops with
// graph.ErrViewClosed: nothing holds back any more what it would read.
//
// # Resources and concurrency
//
// [Kernel] is immutable after [New] and safe for concurrent use by any number
// of goroutines; it holds no lock on any read path. The state of a
// cursor comes from a per-Kernel pool: a caller takes a cursor, re-initialises it as often
// as it needs, and closes it. A second Close does nothing, and a closed cursor reads
// nothing. A method value (next := c.Next) must not be called after Close: it keeps the
// state, which another cursor has by then. Each cursor is owned by one goroutine. A cursor
// reads records as private optimistic copies and holds no page latch or pin
// between calls; in the steady state (cached pages, inline values) Next and
// the accessors allocate nothing. Scans recycle frames through a bounded
// pagecache BulkRead ring and hint the prefetcher. Scratch buffers that grew
// past a bound are released when the cursor returns to its pool.
//
// Prior art: Neo4j 5 kernel cursors (BlockNodeCursor,
// BlockRelationshipTraversalCursor, DenseRelationshipCursor, pooled
// StoreCursors; docs/research/sprint-382/phase1-neo4j.md §7) — insight only,
// no code (GPLv3).
package kernel
