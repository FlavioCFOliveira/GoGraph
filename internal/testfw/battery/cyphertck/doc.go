// Package cyphertck runs the scenarios of the openCypher TCK under rewrites that keep
// their result (rmp #3867). The TCK fixes one statement for each rule, and an
// equivalent form of it can still fail: another name, order, clause boundary or access
// path reaches other code of the parser, the semantic analysis, the translation and the
// planner. The technique is that of the Neo4j specification suite; no code comes from
// it.
//
// # Responsibility and boundaries
//
// The battery takes the scenarios of cypher/tck/features that expect rows, or none, and
// compares the rows of each rewritten statement with the table of the scenario. It
// leaves out the scenarios that expect an error, those that declare a procedure of the
// TCK, and the side effects. The conformance itself is asserted by cypher/tck; the
// rewrite "identity" only shows that this battery reads a scenario as that suite does.
// The relations between generated statements belong to
// internal/testfw/battery/cyphereq.
//
// # Rewrites
//
//   - names: every variable renamed; the name of a variable that a WITH drops given to
//     one that comes later;
//   - patterns: a bound relationship against a fresh one with an equality; a property
//     map against a WHERE; a variable length against its fixed lengths; a pattern read
//     from its other end; the parts of a MATCH in another order;
//   - barriers: WITH * between two clauses; the WHERE of a WITH behind one; the rows of
//     a WHERE against the truth of its predicate as a column; IS NULL against keys();
//   - literals given as parameters;
//   - SKIP and LIMIT on an ordered result, against that part of the table;
//   - an index on every property key used, created before or after the data;
//   - the scenario inside one open transaction, committed or rolled back.
//
// Each holds under the conditions its function checks. The statement is taken apart by
// a lexer and a reader of clauses of its own, never by the engine's parser or semantic
// analysis, whose mistakes a rewrite would repeat. Column headers are compared after the
// names and parameters a rewrite wrote are put back. Rows that the ORDER BY leaves tied
// may come in any order, and when a sort key is no column the rows are compared as a
// bag.
//
// # Layers
//
// The soak layer runs every rewrite on every scenario it applies to and logs how many
// that is. The short layer takes a seeded sample of the scenario declarations, one row
// of each outline.
package cyphertck
