package cypher

// constraint_check.go — commit-time enforcement of NOT NULL (property-existence)
// constraints (#1754, ACID Consistency).
//
// # The invariant
//
// A NOT NULL constraint — CREATE CONSTRAINT <n> FOR (m:Label) REQUIRE m.prop IS
// NOT NULL — is a COMMIT-TIME, how-agnostic invariant (confirmed against the
// Neo4j Cypher Manual / openCypher semantics): at transaction commit, every node
// that carries the constrained label in its FINAL committed state must have the
// property present and non-null. The means by which the node reached that state
// (CREATE, MERGE, SET n:Label, REMOVE n.prop, SET n.prop = null) is irrelevant —
// only the final state matters.
//
// # Where it is enforced
//
// This file holds no code. The touched-node check it used to hold
// (touchedNodes.checkNotNullConstraints) belonged to the former in-memory engine
// and was removed with it. On the paged engine, [pagedCommitChecks]
// (paged_write.go) runs before every commit: it checks each NOT NULL and
// PROPERTY TYPE constraint on the entities the transaction wrote
// (`store/index` `Constraints.CheckEntity`) and returns the first violation, and
// the transaction is then rolled back as a whole.
//
// A paged node record carries its labels and properties in one version, and the
// node is the unit of write-write conflict, so two transactions cannot each
// write one half of a NOT NULL invariant without conflicting
// (store/index/constraint.go, "Why the current engine's machinery has no
// counterpart here").
