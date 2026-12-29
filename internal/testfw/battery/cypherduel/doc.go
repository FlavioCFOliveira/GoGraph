// Package cypherduel is the battery that gives drawn Cypher statements over drawn graphs to a
// second evaluator and to the engine, and requires one answer (rmp #4142). It follows the
// duels of the Apache Lucene test framework: an optimised reader against a naive one.
//
// # Responsibility and boundaries
//
// The generator draws the text of a statement together with its meaning, a Go function for
// each expression and clause. There is no parser and no tree, and nothing is shared with the
// engine or with the evaluators of package cyphergen. Clauses and expressions nest freely, so
// the battery finds what no list of shapes holds: the battery cypherdiff compares simple
// statements and named shapes of scope, cyphereq compares the engine with itself.
//
// Drawn are MATCH and OPTIONAL MATCH with named paths, variable length and shortest paths,
// WHERE, WITH, UNWIND, aggregates, DISTINCT, ORDER BY, SKIP, LIMIT, UNION, CALL, EXISTS, COUNT,
// COLLECT, comprehensions, quantifiers and CASE; CREATE, SET, REMOVE, MERGE, DELETE, FOREACH and
// CALL that writes; integers, strings, dates, Booleans, lists, entities and null; reads of
// deleted entities. Expressions that give an entity (coalesce, CASE, a list, a map, nodes(p),
// startNode(r)) and a CALL that returns one bring the forms together in which the engine holds
// it. Every graph has a UNIQUE constraint.
//
// Each statement runs at eight sides: without rewrites, with the default options, in parallel
// with a threshold of 1, with small limits, with indexes, with drawn options, over a
// persistent store, and committed there, now and then with a power failure after it; by Run,
// RunStreamed, a reading and an explicit transaction. Compared are the rows, their order when
// the statement defines one, and the whole graph it leaves. TestDuel_Wide reads a graph of
// several thousand nodes, with parallel workers. TestDuel_Bulk reads and writes long strings of
// many nodes under small limits of the memory. TestDuel_Concurrent asks many statements at
// once, beside transactions that are rolled back.
//
// # What is dropped
//
// The reference evaluates a statement with its rows in several orders and drops it when the
// answers differ: the language does not define one. When the engine differs, thousands more
// orders are tried first. Also dropped is what is an error, or may be one that is never
// reached: a property of a deleted entity, a relationship at a null node, a MERGE on null, and a
// UNIQUE value that two nodes hold only for a moment. The summary counts each reason.
//
// Not drawn: maps, floats, points, times, CALL { } IN TRANSACTIONS, a path of shortestPath (only
// its length is defined), schema changes.
//
// # Failures
//
// A statement is a tape of choices. A failure is reduced by cutting the tape and drawing again,
// and by taking nodes and relationships away. The statements run in rounds, each a subtest with
// stores and a seed of its own: the line REPRODUCE of a failure repeats its round.
// GOGRAPH_DUEL_TIME (a Go duration) makes each of TestDuel, TestDuel_Wide, TestDuel_Bulk and TestDuel_Concurrent run
// for that time.
//
// # What it is known to find
//
// On the commit 6f374046, with GOGRAPH_DUEL_TIME=9m and SOAK_FULL=1, the seed A2 finds with
// TestDuel the faults of rmp #4135 (count of a null path), #4139 (values that read the writes of
// their own clause, patterns and property maps over deleted nodes, two variables of one deleted
// node that are unequal) and #4149, and the seed A3 with TestDuel_Wide that of #4136 (a parallel
// scan cut below an operator). A change of the generator changes what a seed draws.
//
// It holds test files only (and this documentation): no exported API.
//
// # Concurrency contract
//
// The tests are serial; TestDuel_Concurrent starts goroutines of its own and joins them. The
// package holds no mutable package-level state.
package cypherduel
