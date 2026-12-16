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
// Before #1754 the constraint was enforced only on the property-SET path
// ([exec.ConstraintRegistry.CheckSetProperty] when the value is null). That left
// a gap: CREATE (:Acct {id:1}) under a NOT NULL(Acct.email) constraint never sets
// `email`, so the check never fired and the violating node was wrongly accepted.
// Likewise MATCH (n) SET n:Acct adding the constrained label to a node lacking
// `email` was not caught. Both violate the CLAUDE.md Consistency mandate.
//
// # The enforcement point
//
// Enforcement runs at transaction commit, INSIDE the visibility barrier (visMu),
// BEFORE the writes become durable/visible — the same in-barrier window that the
// WAL fsync and the #1282 undo replay use. It examines ONLY the nodes the
// transaction TOUCHED (created, gained a label, or had a property removed/set to
// null), never the whole graph: a node the transaction did not touch already
// satisfied the constraint when its own transaction committed. For each touched
// node still live in its final state, for every NOT-NULL-constrained label it
// carries, the property is asserted present and non-null. On the first violation
// the WHOLE transaction is rejected atomically: the existing in-barrier undo path
// rolls every eager mutation back and a typed [exec.ConstraintViolationError]
// (Kind "NOT NULL", wrapping [exec.ErrConstraintViolation]) is surfaced, exactly
// like the SET-to-null path and the WAL-fsync-failure rollback.
//
// # Performance
//
// The check is gated: it is a no-op unless the registry holds at least one NOT
// NULL constraint, so a workload with no existence constraints pays only one
// atomic-load-cheap [exec.ConstraintRegistry.HasAnyNotNull] call per commit and
// the touched-node recording is skipped entirely. When active, the cost is
// O(touched nodes × their labels) with no graph scan and no global lock beyond
// the barrier already held. The touched-node set is allocated lazily on the first
// recorded touch, so a transaction that touches no node (or a read misrouted
// here) allocates nothing.
//
// # Concurrency
//
// touchedNodes is NOT safe for concurrent use: like [undoLog], it is owned by a
// single transaction and all recording happens on the executing goroutine inside
// that transaction's write bracket. That much is still true.
//
// # THE SECOND HALF OF THIS PARAGRAPH WAS FALSE, AND THE CODE RESTED ON IT (rmp #2350)
//
// It read: "The commit-time scan also runs under the barrier, so it observes a
// quiescent graph (no concurrent writer, no in-flight View)." Both halves are false —
// since rmp #2320 an ordinary write holds the barrier SHARED so concurrent writers
// exist, and rmp #2344 removed Graph.View outright.
//
// This is NOT merely stale prose: [touchedNodes.checkNotNullConstraints] reads the
// RAW graph's present-time accessors, so it can decide a constraint on another
// transaction's UNCOMMITTED state — accepting a violation the other transaction
// later rolls back, or rejecting a transaction for a violation that exists in no
// committed state. Write-write conflict detection does not cover it, because
// conflicts are per-substore and two transactions touching the same node through
// DIFFERENT substores (one the label, one the property) never conflict.
//
// FIXED by rmp #2350: [touchedNodes.checkNotNullConstraints] now takes the committing
// transaction's [lpg.ReadView] rather than the graph, so every accessor resolves
// through [mvcc.Visible] with that transaction's id — its own eager writes visible,
// every other transaction's unpublished work not. Both call sites pass
// [lpg.Graph.WriterViewOf]. TestConstraint_NotNullCheck_IgnoresUncommittedWrites
// builds the conflict-free interleaving and fails against the old read.
//
// The history is kept here rather than deleted because the next reader of this file
// must not inherit the retracted claim as if it were the contract — and because the
// enforcement POINT is unchanged and still correct. Only the READ was wrong.
//
// # The UNIQUE path does NOT share this, and that was checked rather than assumed
//
// UNIQUE is enforced through [exec.ConstraintRegistry]'s value-sets, reserved
// eagerly at write time and released by a JOURNALED inverse on rollback
// (cypher/exec/constraint_journal.go). It never reads present-time graph state to
// decide, so there is no uncommitted state for it to observe. rmp #2321 already
// established the same thing from the other side: rebuilding those value-sets from
// the graph destroyed CONCURRENT writers' reservations, precisely because a rebuild
// cannot see a commit that is not yet durable.
