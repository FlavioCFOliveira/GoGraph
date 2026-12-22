// Package cyphereq is the Cypher plan-equivalence duel of GoGraph's test
// framework (rmp #3670): the same statement, run under different planner and
// executor configurations, must return the same result and leave the same
// state. It is the counterpart of the Apache Lucene test framework's
// requirement that every execution strategy agree (CheckHits.checkTopScores,
// optimised against exhaustive scoring; QueryUtils.check): an optimisation
// never changes a result.
//
// # Responsibility and boundaries
//
// For each seed the battery opens a randomised store (internal/testfw/storetest),
// loads a random graph (cyphergen.DomainGraph, integers bounded and floats
// kept non-integral so that no float sum depends on the accumulation order
// beyond a tolerance, plus a few temporal and point values), declares random
// node and relationship property indexes and UNIQUE constraints through
// Cypher DDL, and builds one engine per configuration over the same store:
//
//   - the baseline: every Disable* toggle set, EnableCyclicIntersect clear, a
//     plan cache of one entry and the parallel scan threshold at its maximum;
//   - K random toggle sets (K = 4), each optimisation on with probability one
//     half, the cache capacity and the parallel scan threshold drawn;
//   - every optimisation on, with the parallel scan threshold at 1.
//
// Statements come from cyphergen.Gen(Full) and from targeted shapes that each
// optimisation's recogniser admits (range, prefix, equality and relationship
// index seeks, multi-label scans, cycles, disjoint and equi-joined
// components, anchor swaps, variable-length expansions, counts). A read runs
// on every engine against the shared store; a write runs on every engine in
// its own transaction, its state is dumped in that transaction and the
// transaction is rolled back. Results compare as bags, or tie group by tie
// group under a total ORDER BY, floats within a tolerance; states compare
// entity by entity, created entities matched by structure. A statement whose
// result openCypher leaves to the plan is skipped and counted: a SKIP or LIMIT
// over an order that does not cover every column, a collect() whose element
// order a later expression observes, a write whose values come from another
// row's entities.
//
// The plan cache is duelled too: a statement run a second time with changed
// parameters on a warm engine (a cache hit) must match a cold engine.
// Parallel and serial scans are duelled through the threshold (1 against its
// maximum).
//
// Non-vacuity: the soak layer proves that each planner toggle changes the
// physical plan of at least one statement (Engine.ExplainCtx differs from the
// baseline's with only that toggle set) and logs the fired count of every
// toggle. Two toggles cannot be observed from outside package cypher and are
// excluded, as their godoc states: DisableParallelBackfill is ignored by the
// paged engine, and DisableAdjacencyCountRewrites leaves the plan shape
// identical by design.
//
// It holds test files only (and this documentation): no exported API.
//
// # Concurrency contract
//
// Every test is serial: one statement at a time on the test goroutine, the
// engines' and the store's own goroutines behind it. The package holds no
// mutable package-level state.
package cyphereq
