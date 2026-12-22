// Package cyphergen is the random Cypher query generator of GoGraph's test
// framework, the counterpart of the random queries and documents with which
// the Apache Lucene test framework feeds its search tests
// (SearchEquivalenceTestBase, RandomIndexWriter): it turns a seed and a graph
// schema into Cypher statements that parse, mostly execute, and reach the
// clauses, expressions and patterns a hand-written test would not combine.
//
// # Responsibility
//
// cyphergen owns the text of generated queries and their parameters:
//
//   - Gen returns one statement in a Profile: Fragment (the subset a model
//     evaluator implements: MATCH, WHERE, RETURN with DISTINCT, aggregation,
//     a total ORDER BY, SKIP, LIMIT, and single-pattern CREATE, SET, REMOVE,
//     DELETE, DETACH DELETE and MERGE), Full (every openCypher 9 clause
//     GoGraph supports: OPTIONAL MATCH, WITH, UNWIND, UNION, CASE, function
//     calls, list and pattern comprehensions, quantifiers, shortestPath and
//     allShortestPaths, and CALL of the db.* procedures) or Adversarial (the
//     Full grammar with deep nesting, long Unicode identifiers in backticks and
//     literals at their numeric and string extremes);
//   - GenInvalid returns a statement with one deliberate defect and its label
//     (Defect), for front-end tests that check the error a query must raise;
//   - SchemaOf derives the Schema a query is generated against (labels,
//     relationship types, property keys with their value kinds, property
//     indexes) from a model version.
//
// It does not parse, plan or run a query and does not compare results: the
// tests that use it do. It is used by test packages only.
//
// # Grammar sources
//
// The generated forms follow the openCypher 9 grammar and the scenarios of
// the openCypher TCK (cypher/tck/features); the function names are those of
// GoGraph's built-in registry (cypher/funcs), the procedures and their YIELD
// columns those of cypher/procs. The Dinkel generator vendored under
// tools/neo4jdiff was studied for structure (scope-tracking, typed expression
// generation) and is neither imported nor copied.
//
// # Determinism
//
// Gen and GenInvalid are pure functions of the *rand.Rand state, the Schema
// and the Profile: the same generator state yields the same text and the same
// parameters on every run and platform. They never read the clock, the
// environment or a global random source, and never emit a non-deterministic
// function (rand, randomUUID, timestamp, or a temporal constructor without an
// argument). Draw the generator from testfw.Env.Rand so a failure reproduces
// from its seed.
//
// # Concurrency contract
//
// Every function of the package is safe for concurrent use with distinct
// *rand.Rand values; a *rand.Rand is not safe for concurrent use. A Schema is
// read, never modified, by Gen and GenInvalid, so one Schema may be shared by
// goroutines that do not modify it. Returned queries and parameter maps are
// owned by the caller.
package cyphergen
