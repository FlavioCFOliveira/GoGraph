// Package paged is the store-backed graph of the paged engine (sprint 382
// task 3434; decisions D1a, D2b, D3a, D16a; storage format v1 §7, §12, §15):
// a transactional façade over the storage cursor API (store/kernel) and the
// record, index, undo and MVCC components, attached as the storage backend of
// an [lpg.Graph] so that code holding a *lpg.Graph — the Cypher engine above
// all — reaches it (graph/lpg backend.go).
//
// # Responsibility
//
// paged owns:
//
//   - the assembly of one paged store from its data files and WAL
//     ([Assemble], [Components]): every component built once, in dependency
//     order, and closed in the order of format §15.8. The in-memory mode (D3a,
//     [OpenInMemory]) and the durable open path (store.Open, task 3448) use the
//     same assembly;
//   - the store-backed graph ([Graph]): the graph.GraphV2 contract, the
//     snapshot lifecycle behind [lpg.Graph.BeginRead], the memory budget
//     (D17a), and the attempt loop of bounded write transactions
//     ([Graph.Update]): end the attempt, ask mvcc.CommitStatus.MayWait, wait
//     with mvcc.WaitTable.Wait or pace with Backoff, run again;
//   - the storage transaction ([Tx]): its snapshot and statement write
//     sequence (cid), its txid, undo stream and claims (first-updater-wins,
//     D19 node granularity), its in-place stamped writes of node and
//     relationship records (D1a), the user-key, token-index and count-store
//     changes those writes imply, its commit protocol (format §15.4) and its
//     abort through the undo rollback pool (format §15.5);
//   - the read views ([ReadView]): a snapshot pinned in the horizon, the Cypher
//     paged read seam (PagedKernel, PagedSnapshot, PagedTokens,
//     PagedCountDeltas, PagedReadFailed) and the graph.View contract.
//
// # Boundaries
//
// Record layouts, version chains, visibility, claims rulings, purge and
// rollback belong to store/record, store/undo and graph/mvcc; index trees and
// their recheck to store/index; counters to graph/index/count; the page cache
// to store/pagecache; the WAL to store/wal; recovery to store/recovery, which
// the open path runs between [Assemble] and [Components.Start]. paged does
// not maintain property indexes (task 3444: the commit fan-out does) and does
// not enforce constraints (the Cypher write surface, task 3450, and the schema
// validator hook, task 3435, call [Graph.Constraints]); it maintains the token
// indexes of labels and relationship types, which every record write implies.
// The durable Op-buffering transaction API stays in store/txn (task 3445),
// which drives a [Tx].
//
// # Concurrency
//
// [Graph] and [Components] are safe for concurrent use by any number of
// goroutines; no global lock sits on a read or write path. A [Tx] is owned by
// one goroutine; its read view ([Tx.View]) may be read by the goroutines of
// its statement (morsel workers). A [ReadView] is safe for concurrent use
// except Close.
//
// Lock order: the write admission (admission.go) comes first. A caller that
// guards its writes with a lock of its own takes the admission slot before that
// lock and never waits for a slot while it holds it: in [Graph.Update] it takes
// the lock inside fn, where the slot is already held; around an explicit
// transaction the module's own callers use internal/admitseam. A caller that
// waits for a slot with a lock held can deadlock: every holder of a slot may be
// waiting for that lock (rmp #4011).
//
// Prior art: Neo4j's kernel transaction over storage cursors
// (docs/research/sprint-382/phase1-neo4j.md §7) and PostgreSQL REL_18_7
// xact.c RecordTransactionCommit (commit record, flush, then visibility) —
// insight only.
package paged
