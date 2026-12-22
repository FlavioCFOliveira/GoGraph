// Package records is the transactional record-store battery of GoGraph's test
// framework: randomised, seeded, model-checked tests of the store/record
// components that only exist inside a running paged engine, modelled on the
// Apache Lucene test framework (random workloads checked against a plain
// model, random engine configurations, reproducible failures, detected
// corruption).
//
// # Responsibility and boundaries
//
// The battery drives a real paged.Graph, opened with engcfg-drawn options,
// and checks, through paged.Graph.Components:
//
//   - record.ChainStore: random workloads of large property values, chained
//     property blocks (PROPS_CHAIN), chained label lists (LABELS_CHAIN) and
//     long user keys, with chain lengths biased to the page, packed-head and
//     inline boundaries of docs/storage-format-v1.md §10.3 and §10.5. Every
//     chain is read back (ChainStore.ReadChain) and walked
//     (ChainStore.WalkChain) against the model, a read under another owner is
//     refused, and committed and rolled-back updates leave the model's values;
//   - record.DenseCursor: random relationship workloads that push nodes past
//     the dense threshold T(t) (record.Threshold, §8.6), with deletes,
//     reweights and rolled-back transactions; every cursor form (SeekAll,
//     Seek, SeekNbr, each traversal direction) and DenseStore.Get is compared
//     with the model's live relationships, in canonical key order, with the
//     weight copy (D18) when the store keeps one;
//   - record.Claims.CheckDenseDelete: its rulings against claimants built
//     over the store's commit status — entries committed at or before the
//     snapshot and the transaction's own entries pass; entries committed after
//     the snapshot or written by a transaction in flight doom the claimant;
//   - corruption: a chain page of props.bin and a dense leaf of dense.bin of a
//     cleanly closed durable store are damaged on disk — a raw bit flip, and
//     field damage with the page CRC recomputed so that the record layer's own
//     checks must catch it — and every read of the damaged structure fails
//     with an error satisfying errors.Is(err, pagefile.ErrCorrupt).
//
// It holds test files only (and this documentation): no exported API.
// Byte layouts and decoders without an engine are the page and record
// battery's (internal/testfw/battery/pagerecord).
//
// # Concurrency contract
//
// Every test is serial: the engine's own goroutines run behind it, and the
// concurrent transactions the claim tests need are interleaved on the test
// goroutine. The package holds no mutable package-level state.
package records
