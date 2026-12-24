// Package onerule is the battery that compares every place of the module that decides
// whether two values are equal, or which is less (rmp #4020).
//
// # Responsibility and boundaries
//
// openCypher has one equality, one order of the operators <, <=, >, >= and one
// equivalence (DISTINCT, grouping). The module decides them in many places: the
// operators, IN, CASE, quantifiers, lists and maps; DISTINCT, grouping, ORDER BY, min
// and max; a WHERE decided on a page, a filter over columns, a property map in each kind
// of pattern, a join; a seek in each kind of index and the filter after it; MERGE of a
// node and of a relationship; UNIQUE; and graph/query. Two of them that differ give one
// question two answers, which depend on the plan.
//
// The battery holds the rule once, in rule_test.go, written from the specification and
// not from the module. TestExpressions and TestRows compare the places that need no
// stored value, over all pairs of a table of values chosen at the edges: integers around
// 2^53, 2^62 and 2^63 against floats, NaN, -0.0, long strings, lists, temporal values
// with offsets, points. TestStored stores the table and asks each place for each value
// what it finds, without an index and with each kind of index. TestUnique inserts the
// pairs under a UNIQUE constraint. TestStoreQuery does the same for graph/query.
//
// To change the rule, change rule_test.go only.
//
// The short layer asks TestStored, TestUnique and TestStoreQuery for a seeded sample of
// the values, the soak layer for all of them.
//
// Random statements over such values belong to the battery cypherdiff, other plans of
// one statement to cyphereq, the order and the hash of the value types alone to
// cypherfuncs.
//
// It holds test files only (and this documentation): no exported API.
//
// # Concurrency contract
//
// Every test is serial. The package holds no mutable package-level state.
package onerule
