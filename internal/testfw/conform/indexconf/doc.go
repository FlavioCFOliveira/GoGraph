// Package indexconf holds the conformance suites of GoGraph's in-memory
// secondary indexes, the Go form of the Apache Lucene test framework's
// Base*TestCase classes: an index package proves it honours its contract by
// calling the suite from its own conform_test.go.
//
// # Responsibility and boundaries
//
// indexconf owns one suite per index kind of graph/index:
//
//   - RunHash, RunBTree and RunBSI check the node indexes bound to one
//     (label, property) pair (hash.Index, btree.Index, bsi.Index) against a
//     brute-force evaluation of a randomised labelled-property model whose
//     values come from randgen (every value.PropertyKind, biased to extremes).
//     The model's transactions are committed through an index.Manager exactly
//     as the engine's commit path does (EnterCommit, ApplyBatchInState with
//     the committed state as the index.NodeState, publish, FinishApplied,
//     ExitCommit; a batch the Manager reports unconcerned is dropped).
//   - RunLabel checks label.Index, including its node and edge scopes.
//   - RunRelProp checks relprop.Index of each kind, parallel instances,
//     self-loops and unresolved instances included.
//   - RunCounts checks the durable count.Counts (exact counts at every
//     snapshot, own deltas, deltas applied only at commit, concurrent
//     publication); RunCountStore checks the in-memory count.Store.
//   - RunStats checks stats.HLL, stats.Histogram, stats.MCVList and the
//     statistics bundle codec.
//
// Every bound and label index also runs the shared contract tests: build-log
// replay (Manager.BeginBoundBuild, BeginBuild or BeginEdgeBuild, then
// FinishBuild) rebuilds an index equal to the brute force and to an index
// built from the final state; registering a name twice fails with
// index.ErrIndexExists and leaves the second index unmaintained; when
// Caps.Serializable is claimed, a Serialize/Deserialize round trip restores
// the content and every corrupted payload is refused with
// index.ErrIndexCorrupted leaving the receiver's older state intact; and
// readers concurrent with a writer, whenever Manager.DescribesSnapshot proves
// the index described their snapshot, read exactly that snapshot's content,
// with stress.SameAsSerial at the final commit.
//
// The suite reads each implementation through a small interface of the
// methods it checks, so a test can hand it a deliberately broken wrapper.
// The brute-force evaluations derive only from the model and the projections
// the suite itself supplies (StringKeys, NumericKeys, the BSI and relationship
// projections), never from the implementation. Each failure names the read,
// the observed and expected values and the last transactions applied; the
// testfw REPRODUCE line replays the same seeded sequence.
//
// It does not construct implementations: the caller's factory does.
//
// # Concurrency contract
//
// The Run functions must be called on the test goroutine; their contract
// tests run serially as subtests, and the factories are called on the
// subtest's goroutine. The concurrent-readers tests, RunCounts and the
// SameAsSerial checks drive the index from up to stress.MaxShortLevel
// goroutines in the short layer, which the implementations under test
// document as safe. Nothing in the package holds mutable package-level state.
package indexconf
