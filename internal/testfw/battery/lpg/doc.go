// Package lpg is the labelled-property-graph facade and query battery of
// GoGraph's test framework: randomised, model-checked tests of graph/lpg,
// graph/lpg/value, graph/lpg/schema, graph/query and the internal value
// helpers internal/proptype, internal/temporalprop and internal/synthkey,
// modelled on the Apache Lucene test framework (a random workload replayed on
// two implementations and a model, BaseIndexFileFormatTestCase-style value
// round trips over biased values, queries checked against a brute-force
// evaluation).
//
// # Responsibility and boundaries
//
//   - Facade duel (TestFacadeDuel): one random workload of the lpg.Graph
//     mutators — direct writes and ApplyVersioned batches, rolled back
//     ones included — applied to an lpg.New graph (the in-memory mode), to
//     the lpg.Graph of a storetest store (lpg.NewWithBackend over the
//     durable engine) and to a map model; both graphs return the same error
//     class for every operation and equal the model at intervals.
//   - Snapshot isolation (TestSnapshotStableUnderCommits): every AsOf read of
//     a held Graph.BeginRead snapshot returns the same answer while another
//     goroutine commits ApplyVersioned transactions, and the newest state
//     equals that goroutine's model once it ends.
//   - Values: every PropertyKind round-trips through the store's value
//     encoding (at least 1 000 randgen values per kind, read back before and
//     after a close and reopen); Temporal and Point round-trip through their
//     binary and text encodings, and invalid ones are refused;
//     CompareTemporal is a total order within each ordered kind and reports
//     not-ok across kinds and for Duration; Point == is reflexive exactly
//     when no coordinate is NaN; KeySequence hands out strictly increasing,
//     distinct values under concurrent Add; CheckToken accepts exactly the
//     names of at most MaxTokenLen bytes.
//   - Schema (TestSchemaValidate): Validate and ValidateNode equal a
//     brute-force evaluation of random declarations, requirements and nodes;
//     an installed schema refuses a mistyped write and a node missing a
//     required property.
//   - Query (TestStorePatternModel): random StorePattern chains of Vertex
//     (WithLabel, WithProperty, WithRange) and Out over a populated store,
//     with and without a covering property index, equal a model evaluation
//     of the openCypher equality and comparability rules their godoc states;
//     Predicate.Match agrees; a foreign predicate latches
//     ErrUnsupportedPredicate and a step after Close ErrPatternClosed.
//   - Internal helpers (TestPropType, TestTemporalPropRoundTrip,
//     TestSynthKey, TestDerivedKey): proptype.Parse normalises every accepted spelling to one
//     canonical Type whose text re-parses to it and rejects the documented
//     non-property types, Accepts equals the documented conformance rule;
//     temporalprop.FromExpr(ToExpr(t)) is t; synthkey.Value inverts minting,
//     and ParseDerived inverts Derived.String.
//
// Durable stores come from internal/testfw/storetest, whose epilogue crashes,
// recovers and checks each store offline. It holds test files only (and this
// documentation): no exported API.
//
// # Lucene mapping
//
//   - RandomIndexWriter over two Directory implementations with a model →
//     the facade duel over the in-memory and durable modes.
//   - BaseIndexFileFormatTestCase random-value round trips → the value
//     round trips through the store and the encodings.
//   - TestUtil-driven query checks against brute force
//     (BaseRangeFieldQueryTestCase) → the StorePattern model.
//
// Deviations, each for a GoGraph reason: Lucene has no snapshot isolation
// test of this shape, the snapshot row is the ACID contract of
// docs/isolation-design.md; Lucene has no schema or type-constraint language,
// so those rows check graph/lpg/schema and internal/proptype against their
// own documentation.
//
// # Concurrency contract
//
// Tests run sequentially; TestSnapshotStableUnderCommits and TestKeySequence
// spawn goroutines, each with its own generator from testfw.Env.Fork. The
// package holds no mutable package-level state.
package lpg
