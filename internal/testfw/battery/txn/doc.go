// Package txn is the undo, purge and commit battery of GoGraph's test
// framework: randomised, seeded, model-checked tests of atomic commit and
// rollback and of version retention, modelled on the Apache Lucene test
// framework (random workloads duelled against a plain model, random engine
// configurations, crash consistency checked on every store, reproducible
// failures).
//
// # Responsibility and boundaries
//
// The battery drives stores from internal/testfw/storetest (each closed by its
// epilogue: a drawn crash, recovery, a model comparison and storecheck at
// level 3) and checks:
//
//   - rollback: random transactions with deletes, label changes and schema
//     changes between them, rolled back after a random prefix of their
//     operations, leave the store equal to the model before the transaction
//     (model.AssertEqual);
//   - the op buffer of store/txn through store/txn/pagedcommit: a buffer whose
//     k-th op the backend refuses commits nothing; a buffer above the
//     per-transaction cap is refused with txn.ErrTransactionTooLarge; the store
//     stays usable;
//   - the undo bounds paged.Options.MaxTxUndoBytes and UndoSpaceLimit, set low
//     here only: undo.ErrTxUndoLimit and undo.ErrUndoSpace, after which the
//     store stays usable and the refused transactions leave no trace;
//   - purge and retention: snapshots opened at random points read, across
//     many purge passes, exactly the model version they were opened at;
//     mvcc.ErrSnapshotTooOld reaches only snapshots marked revocable
//     (paged.Graph.MarkRevocable);
//   - recovery losers: transactions open at a host crash are exactly the
//     active-transaction table's entries before it and the recovery's losers
//     after it, the undo rollback pool drains them, and the recovered store
//     holds none of their writes;
//   - internal/commithold.Hooks.AfterDurable: called once per writing commit,
//     with its txid and commit timestamp, after durability and before
//     publication (no snapshot sees the commit inside the hook, and a held
//     commit holds the visibility of every later one);
//   - misuse: every operation after Commit or Rollback, and a second Commit,
//     returns paged.ErrTxDone or txn.ErrTxFinished, never a panic;
//   - conflicts: writers on disjoint keys all commit; on one shared key the
//     first updater wins and the others get mvcc.ErrSerializationConflict
//     within mvcc.DefaultWaitBudget, with no lost update.
//
// It holds test files only (and this documentation): no exported API, no
// production change. Isolation anomalies over concurrent histories are the
// isolation battery's (internal/testfw/battery/isolation); crash-point
// recovery cycles are the crash battery's (internal/testfw/battery/crash).
//
// # Concurrency contract
//
// Tests are not parallel. The conflict tests own the goroutines they start
// (internal/testfw/stress or a bounded fan-out of eight); every other test is
// serial on the test goroutine. The package holds no mutable package-level
// state.
package txn
