// Package catalogue holds the deterministic MVCC scenario catalogue
// (docs/mvcc-scenario-catalogue.md, rmp #2933) as exported fixtures of
// internal/isolationtest: 158 isolationtest specs, each run over every
// order-preserving interleaving it declares and pinned by a golden transcript
// in internal/isolationtest/testdata (the files named <row id>-<scenario>).
//
// The specs were recovered from example 37 (examples/37_mvcc_write_contention,
// removed in commit 678ffd0e) with their behaviour unchanged; only the graph
// constructor was re-targeted at the current lpg API, and the vacuum drain
// step became a no-op (see the section "The vacuum drain (H1)" in
// catalogue.go). The four specs that own the unprefixed goldens (lost-update,
// write-skew, bank-transfer, read-only-anomaly-named) are not here: they live in
// internal/isolationtest's own tests.
//
// # Contract
//
// Snapshot isolation as docs/isolation-design.md defines it: one snapshot per
// transaction, first-updater-wins with mvcc.ErrSerializationConflict, write
// skew permitted except on UNIQUE values; DML never blocks, and DDL waits only
// for older snapshots (D590, checked by [CheckGoldens]).
//
// # Use
//
// The isolation battery (internal/testfw/battery/isolation) runs every
// [Scenario] with [Scenario.Run] and checks the goldens with [CheckGoldens].
//
// # Concurrency
//
// [Scenarios] and [CheckGoldens] are safe for concurrent use. Each
// [Scenario.Run] builds its own world and runner, so distinct scenarios may run
// in parallel; the permutations of one scenario run sequentially.
package catalogue
