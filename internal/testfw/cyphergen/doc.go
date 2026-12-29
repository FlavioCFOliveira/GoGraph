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
//     indexes) from a model version, and DomainGraph a random graph whose
//     values lie in the evaluator's domain;
//   - Evaluate and EvaluateOpts are the reference evaluator of the Fragment
//     profile (rmp #3669): a naive, independent implementation of the
//     openCypher semantics over a model version, the oracle the model
//     differential (internal/testfw/battery/cypherdiff) duels the engine
//     against, as the Apache Lucene test framework duels optimised readers
//     against naive ones (TestDuelingCodecs, CheckHits.checkTopScores);
//   - GenScope, ScopeQuery and CompareScope are the scope profile (rmp #3856):
//     statements that bind, drop, shadow and reuse variables, in a tree of their
//     own, with a brute-force evaluator, a shrinker and the names of the shapes a
//     statement holds;
//   - FromEngine, CompareRows, MatchCreated, EntitySig and EquivKey are the comparison helpers the
//     differential batteries share: engine values in the evaluator's domain,
//     rows compared as a bag or tie group by tie group, and created entities
//     matched by structure (their identities are the engine's to choose).
//
// It does not plan or run a query against the engine: the tests that use it
// do. It is used by test packages only.
//
// # Reference evaluator
//
// Evaluate reads one model version into a private working graph and evaluates
// the statement clause at a time (CIP2015-10-27 "State visibility between
// clauses", TCK Create3 [3]): a MATCH enumerates every binding of its pattern
// against the graph as the earlier clauses left it, with relationship
// isomorphism inside the clause (openCypher 9 §3.1); an undirected pattern
// traverses a relationship from both ends and a self-loop once (TCK Match2
// [3], CountingSubgraphMatches1 [1]–[6]); a variable-length pattern enumerates
// trails of its bounded length range, zero length included. An updating clause
// processes rows in order. The projection evaluates the items, groups by
// equivalence when an item aggregates, applies DISTINCT, ORDER BY under
// orderability, SKIP and LIMIT.
//
// Values follow CIP2016-06-14 (adopted): equality and comparability are
// three-valued; numbers compare exactly across integer and float, NaN makes
// every ordering test false; strings compare by code point (GoGraph's declared
// collation); lists compare in dictionary order (TCK Comparison1 [6],
// Comparison2 [3]–[6]); orderability is total (map < node < relationship <
// list < path < string < boolean < number, NaN last among numbers, null last);
// equivalence is equality with null ≡ null and NaN ≡ NaN. Aggregates remove
// nulls; min and max order by orderability (TCK Aggregation2); count(*) and
// count of no row is 0, sum of no row 0, avg, min and max of no row null; sum
// and avg skip non-numeric values as GoGraph's aggregators document
// (openCypher leaves summing a non-number implementation-defined).
//
// Where openCypher leaves the outcome to the implementation the evaluator
// returns ErrUnsupported instead of guessing, and the batteries skip the
// statement: a type error in WHERE (a planner may evaluate a pushed conjunct
// on rows no full match keeps), a type error a short-circuit can hide
// (false AND x), an integer sum some order of accumulation overflows, a
// comparison of nodes, relationships or maps by <. A statement whose writes
// depend on row order fails with ErrOrderDependent. Results whose exact form
// openCypher does not fix are expressed so that every correct answer matches:
// a float sum or average is an Approx with a bound on the rounding error of
// any accumulation order (Higham §4.2), a cell where grouping, DISTINCT, min
// or max may keep any of several equivalent representations is an Alt, a
// collect() list has unspecified element order, and the rows an ORDER BY does
// not separate form a tie group (a group a SKIP or LIMIT cuts admits any of
// its rows). Rows whose sort keys an Approx cannot separate also tie, whatever
// keys follow it, and the engine's rows must then be in order by the engine's
// own values.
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
// *rand.Rand values; a *rand.Rand is not safe for concurrent use. Evaluate
// and EvaluateOpts read a model version, which is immutable, and commit
// through a model transaction, so they must not run concurrently with another
// writer of the same model (the model serialises its writers). Returned Rows
// and Outcomes are owned by the caller. A Schema is
// read, never modified, by Gen and GenInvalid, so one Schema may be shared by
// goroutines that do not modify it. Returned queries and parameter maps are
// owned by the caller.
package cyphergen
