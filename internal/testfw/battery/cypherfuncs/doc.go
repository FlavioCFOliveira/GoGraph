// Package cypherfuncs is the Cypher functions, procedures and EXPLAIN battery
// of GoGraph's test framework (rmp #3672): every scalar function and
// aggregator of cypher/funcs against references written from the openCypher 9
// specification and the TCK, the value order and hashing contracts of
// cypher/expr, the db.* procedures of cypher/procs against a catalogue model,
// the determinism and fidelity of cypher/explain, and the documented invariant
// of each internal seam package, asserted through engine runs.
//
// # Responsibility and boundaries
//
//   - Functions: the test enumerates funcs.DefaultRegistry and fails for a
//     function without a row. Each row draws arguments from the test seed and
//     compares the function's result with a reference: Go's math package for
//     the numeric functions (bit-exact, or within the tolerance the row
//     states), unicode strings measured in code points, the time package with
//     ZONEINFO for the temporal functions, the documented formulas for the
//     spatial ones. Null in an argument returns null unless the function's
//     documentation says otherwise; a wrong argument type returns a
//     *funcs.TypeError. Where GoGraph departs from the specification the row
//     names the FINDING that records it and its check runs under
//     testfw.AwaitsFix.
//   - Aggregators: each aggregator of cypher/funcs over random groups (nulls,
//     empty groups, NaN, the integer extremes) against a naive evaluation.
//   - expr: Compare is a total order on random values of every kind
//     (antisymmetric, transitive, NaN and null placed as openCypher orders
//     them), Equivalent agrees with Compare, and HashRow and
//     HashRowEquivalent keep their documented equality contracts.
//   - procs: db.labels, db.relationshipTypes, db.propertyKeys, db.indexes,
//     db.constraints, db.schema.visualization and db.stats.refresh against a
//     catalogue model after random data and DDL.
//   - explain: ExplainTable and ExplainLogical are deterministic and match
//     golden files for ten fixed statements; a PROFILE's row counts equal the
//     rows the statement produces.
//   - seams: the invariant each of internal/edgepropseam, exprseam,
//     reltypeseam, scalarseam and sortseam documents, observed through the
//     engine.
//
// It holds test files only (and this documentation): no exported API.
//
// # Concurrency contract
//
// Every test is serial. The seam test that switches sortseam's process-wide
// control restores it before it returns and runs no other query meanwhile.
// The package holds no mutable package-level state.
package cypherfuncs
