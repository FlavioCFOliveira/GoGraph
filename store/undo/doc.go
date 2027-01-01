// Package undo is the paged engine's undo store: the undo pages of undo.bin,
// the per-stream history lists, and the undo records that hold the previous
// version of every record a transaction overwrites in place (sprint 382 task
// 3414; docs/storage-format-v1.md §13, §15; undo design N2).
//
// # Responsibility
//
// undo owns:
//
//   - the byte layout of undo pages (§13.1), stream-directory entries (§13.2)
//     and undo records (§13.3: TXHDR, UPDATE, IDXINS, IDXBIT, CHAINALLOC),
//     with bounds-checked encoders and decoders;
//   - the undo pointer [Ptr] (§1.6) and its validation;
//   - the append path of a writing transaction ([Tx]): its TXHDR (with its first record, or TX_BEGIN),
//     the growth of its stream by one page (UNDO_PAGE_INIT), the undo half of
//     every WRITE record, and the TXHDR state change of COMMIT;
//   - reading a record back ([Store.Read]) and walking a stream backward and
//     forward ([Store.Prev], [Store.Next]): the history list consumed by
//     visibility, rollback, purge and recovery;
//   - purge ([Purger], task 3428): the history lists walked in commit order up
//     to the horizon, the commit-status entries forgotten, the directory head
//     advanced and the undo pages freed (PURGE ADVANCE), with the data-record
//     side delegated to a [RecordPurger] and released ids announced to
//     [PurgeHook]s;
//   - the live undo space bound ([Store.LiveUndoBytes], [ErrUndoSpace]) and
//     the retention budget that revokes the oldest revocable reader
//     ([Retention], task 3429).
//   - rollback ([RollbackPool], task 3427): the backward walk of a runtime
//     abort or a recovery loser, one CLR per undo record ([CLRLogger]), the
//     END record, the ABORTING and ABORTED transitions, and the bounded
//     background pool that finishes cancelled rollbacks and losers, with the
//     data-record side delegated to a [Restorer]; and the chain-allocation
//     recorder of overflow writes ([ChainUndo]).
//
// undo does not own: the data-record layouts (store/record) or the record
// header §7.1, which it stores as three opaque words; the data-record side of
// purge (slot clear, id free bit, chain frees, index entries: the
// [RecordPurger] implementation of the record and index layers); the
// commit-status table and txid minting (graph/mvcc); the commit protocol
// around the COMMIT record (store/txn, task 3445); the data side of rollback
// (the [Restorer] implementation of the record and index layers); the
// active-transaction table and
// checkpoints (tasks 3446, 3447),
// which read [Tx.Last] and [Tx.TxHdr]; page I/O and latches (store/pagecache);
// page allocation (store/pagefile); the WAL (store/wal).
//
// # Write protocol (format §15.1; 3390 C5, C8)
//
// A transaction acquires its stream through mvcc.CommitStatus.Begin, then calls
// [Store.Begin], which appends its TXHDR. For every record write, holding no
// latch, the caller calls [Tx.Reserve] with an upper bound of the undo record
// it is about to write: the stream's tail page gets that much free space (a
// new page is linked in when needed) and is pinned; the caller also takes its
// WAL credits (wal.Writer.AcquireCredits) for the WRITE record and passes them
// to [Tx.LogWrite]. The store takes its own credits, holding no latch, before
// each of its own records (TX_BEGIN, UNDO_PAGE_INIT, COMMIT). Then, under the data
// page's exclusive latch, [Tx.PrepareUpdate] (or another Prepare method)
// latches the tail page exclusively — latch order data page before undo page —
// and returns the record's [Ptr]; the caller writes the data change with that
// pointer in the record header and calls [Tx.LogWrite], which appends the undo
// record and logs one WRITE record covering the data pages and the undo page,
// then releases the undo latch. Nothing is allocated, and no page is read from
// disk, under the data latch. Purge, rollback and recovery copy an undo record
// out ([Store.Read]) and hold no undo latch while they latch data pages.
//
// # Concurrency
//
// [Store] is safe for concurrent use by any number of goroutines. A stream is
// written only by the transaction that holds it, so appends to distinct
// streams share no lock; the only shared pages on the append path are the
// stream-directory and space-map pages, latched briefly once per new undo
// page. Readers copy undo records with optimistic sections (copy, validate,
// decode; format §1.3) and never write.
//
// # Metrics
//
// The package emits these series on the internal/metrics backend (task 3472),
// none of them while a page latch is held:
//
//   - undo.pages.allocated (counter): undo pages linked into a stream.
//   - undo.space.live_bytes (gauge, once per purge pass and per run of the metrics publisher): live undo bytes,
//     [Store.LiveUndoBytes] (idle streams' pages excluded, D652; the bytes
//     undo.bin holds are [Store.HeldUndoBytes]).
//   - undo.purge.pass (latency): one purge pass.
//   - undo.purge.transactions, undo.purge.records, undo.purge.actions,
//     undo.purge.ids_released, undo.purge.pages_freed (counters):
//     transactions purged, undo records visited, [RecordPurger] calls, ids
//     released, undo pages freed.
//   - undo.purge.failures (counter): purge fail-stops.
//   - undo.purge.history (gauge, once per pass): streams whose head
//     transaction has ended and is not yet purged.
//   - undo.purge.lag_ts (gauge, once per pass): visible frontier minus the
//     oldest unpurged commit timestamp, 0 when none ([PurgeStats] LagTS).
//   - undo.retention.revocations (counter): snapshots revoked with
//     mvcc.ErrSnapshotTooOld; undo.retention.held_by_plain_reader_passes and
//     undo.retention.suspended_passes (counters): retention passes held by a
//     plain reader or suspended.
package undo
