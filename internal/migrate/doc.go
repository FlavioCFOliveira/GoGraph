// Package migrate converts a store of the previous engine (a published
// store/snapshot directory and a logical write-ahead log of frame versions 2-4)
// into a store of the paged engine, offline (sprint 382, decision D26).
//
// # Responsibility and boundaries
//
// This package owns the migration's orchestration. Today that is the WAL tail
// step (task 3464): [ScanTail] checks the tail written after the old snapshot
// without applying it — the gate of the migration — and [ReplayTail] replays
// its committed transactions, in log order, into a paged store already built
// from the snapshot. It owns no record layout: frames and op bodies are
// decoded by store/recovery ([recovery.ScanTail]), and every transaction is
// applied and made durable by the paged commit path
// (store/txn/pagedcommit, graph/lpg/paged). Snapshot components are read by
// internal/snapstream and bulk-built by store/bulk, which this package does
// not reach. It is internal, so it adds no public API, and it retires with the
// previous engine (D16a).
//
// # Resource bounds
//
// A scan or replay holds one old transaction at a time: its buffered frames
// (at most the old store's per-transaction op cap) and its decoded ops. The
// replay also keeps one map entry per relationship created by the tail and
// still live, mapping the old store's edge handle to the paged relationship
// id; it is bounded by the tail, never by the snapshot.
//
// # Concurrency
//
// The functions of this package are safe to call from any goroutine, each call
// owning its own state; a replay must be the only writer of its paged store
// while it runs (it raises the store's commit-timestamp floor, which requires
// that no commit be in flight).
package migrate
