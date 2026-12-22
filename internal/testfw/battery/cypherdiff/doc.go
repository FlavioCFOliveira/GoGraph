// Package cypherdiff is the Cypher model differential battery of GoGraph's
// test framework (rmp #3669): random Fragment-profile statements over random
// graphs, run by the engine and by the independent reference evaluator
// (internal/testfw/cyphergen.Evaluate), whose results and final states must
// agree. It is the counterpart of the Apache Lucene test framework's duels of
// optimised implementations against naive references (TestDuelingCodecs,
// CheckHits.checkTopScores): the openCypher TCK fixes specified behaviour on
// small hand-written graphs, this battery finds planner and executor defects
// the TCK does not reach (join orders, index choices, null handling on
// unusual data).
//
// # Responsibility and boundaries
//
// For each seed the battery opens a randomised store (internal/testfw/storetest
// with its reference model), loads a random graph (randgen.Graph's structure,
// with property values restricted to the evaluator's domain: strings,
// integers, floats including NaN and the infinities, booleans and scalar
// lists) into the store and the model in lockstep, declares random property
// indexes, and builds an engine with drawn options (internal/testfw/engcfg).
// It then generates statements with cyphergen.Gen(Fragment) and compares:
//
//   - a read: the engine's rows with the evaluator's (cyphergen.CompareRows:
//     a bag, or tie groups under the total ORDER BY; floats within the rounding
//     bound of any accumulation order), and error parity: the evaluator fails
//     with an *cyphergen.EvalError exactly when the engine fails;
//   - a write: the same, then the created entities are matched by structure
//     (cyphergen.MatchCreated), the evaluator's writes are committed to the
//     model under the engine's identities and keys, and model.AssertEqual
//     compares the whole store with the model.
//
// TestScopeDuel compares the scope profile (cyphergen.GenScope, rmp #3856): one
// statement at a time, over four small graphs, that binds, drops, shadows and
// reuses variables, or writes and then reads, with the graph it leaves compared too. Its evaluator enumerates every binding, and shares neither the
// parser nor the AST with the engine. It requires a least number of statements for
// each shape, reduces each failure, and reports one per family; a family that is
// known and open is a skipped subtest that names its task
// (GOGRAPH_TEST_AWAITSFIX=1 runs it). tools/neo4jdiff -scope gives the same
// statements to a Neo4j server as well.
//
// A statement the evaluator cannot judge (cyphergen.ErrUnsupported,
// cyphergen.ErrOrderDependent) is skipped and counted; a seed must still
// compare at least its quota of statements. The storetest epilogue then
// crashes, recovers and checks the store against the model.
//
// It holds test files only (and this documentation): no exported API.
//
// # Concurrency contract
//
// Every test is serial: one statement at a time on the test goroutine, the
// engine's and the store's own goroutines behind it. The package holds no
// mutable package-level state.
package cypherdiff
