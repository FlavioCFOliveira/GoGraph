// Package model is the reference labelled-property-graph model of GoGraph's
// test framework and the duel that checks a paged store against it, modelled
// on the Apache Lucene test framework's model oracles: TestDuelingCodecs with
// assertReaderEquals (a complete structural diff of two readers),
// TestStressNRT (a plain map model with a committed view) and
// RandomPostingsTester (expected data regenerated from a seed instead of
// stored).
//
// # Responsibility
//
// model owns:
//
//   - the reference model (Graph, Tx, View): nodes with an optional user key,
//     a label set and properties; relationships with endpoints, a type,
//     a weight and properties; the declared property indexes and UNIQUE
//     constraints. Its write semantics follow the paged.Tx godoc, operation
//     by operation, and its errors wrap the engine's sentinels so that an
//     outcome compares by error class. Every commit is a new immutable
//     version, readable at any time through Graph.At, as an MVCC reader of
//     that version would see it;
//   - the driver (Driver): it applies a randgen workload to a paged.Graph and
//     to the model in lockstep and fails on the first operation whose outcome
//     differs between the engine, the model and the workload's
//     randgen.Op.ExpectError label;
//   - the duel (AssertEqual): it reads a paged.Graph at a snapshot through
//     its read surfaces — the store/kernel cursors, the paged.ReadView reads,
//     the count store and every declared property index — and lists the
//     differences from a model version;
//   - seed-regenerated expectations (Regen): property values that are a pure
//     function of a seed, a node index and a version, so a test verifies a
//     store of millions of nodes holding no per-node model.
//
// It does not open, configure or crash a store (the store factory and
// internal/testfw/engcfg do), generate workloads (internal/testfw/randgen
// does) or check on-disk structure. It is used by test packages only.
//
// # Equality
//
// Property values compare exactly: same kind, floats by bit pattern, times by
// instant, temporals and points with ==. UNIQUE constraints and index
// seeks use openCypher equality as the store defines it,
// index.AppendFoldedKey (1 = 1.0, −0.0 = 0); an equality seek matches nothing
// for NaN and is unsupported for a list holding numbers
// (index.PropIndex.SeekEqual).
//
// # Concurrency contract
//
// A Graph is safe for concurrent use: Graph.At, Graph.Version and Graph.Begin
// may be called from any goroutine, and a View is immutable and safe for
// concurrent reads. A Tx belongs to one goroutine, and at most one Tx of a
// Graph may be open at a time, as the model serialises its writers: Begin
// panics while another Tx is open. A Driver belongs to one goroutine.
// AssertEqual reads the engine at the caller's snapshot and is safe to call
// concurrently with other readers and writers of the engine. A Regen is an
// immutable value, safe for concurrent use.
package model
