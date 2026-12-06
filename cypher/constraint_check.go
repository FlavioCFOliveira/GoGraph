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

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// touchedNodes is the per-transaction set of node keys whose final-state label
// or property set may bring a NOT NULL constraint into play. It accumulates
// across every statement of a transaction (one instance shared by all mutator
// adapters of a RunInTx call or an ExplicitTx), mirroring [undoLog]. The zero
// value is an empty, ready-to-use set; the backing map is allocated on the first
// recorded key.
//
// Only keys that could INTRODUCE a violation are recorded: a freshly created
// node, a node that gained a label, or a node that had a property removed (which
// includes SET n.prop = null, a removal in the Cypher data model). Setting a
// property to a non-null value or removing a label can never introduce an
// existence violation, so those paths record nothing — keeping the set minimal.
type touchedNodes struct {
	// keys holds each touched node key once. A map dedups the common case of a
	// node touched by several clauses in one transaction (CREATE then SET).
	keys map[string]struct{}
	// sets is true while a property-type constraint is active (rmp #2202): a
	// non-null property SET is then recorded too, because it can introduce a
	// type violation where it cannot introduce an existence violation.
	sets bool
}

// touch records node key n as touched. It is a no-op when the receiver is nil,
// which lets callers thread an optional *touchedNodes without nil checks at
// every call site (a nil set means "this adapter does not track touches", e.g. a
// read-only adapter or an engine with no NOT NULL constraint active).
func (t *touchedNodes) touch(n string) {
	if t == nil {
		return
	}
	if t.keys == nil {
		t.keys = make(map[string]struct{}, 8)
	}
	t.keys[n] = struct{}{}
}

// empty reports whether no node key has been recorded.
func (t *touchedNodes) empty() bool { return t == nil || len(t.keys) == 0 }

// checkNotNullConstraints asserts that every touched node still live in its
// final state satisfies every NOT NULL constraint attached to a label it carries.
// It returns the first [exec.ConstraintViolationError] found (wrapping
// [exec.ErrConstraintViolation]), or nil when all touched nodes satisfy their
// constraints.
//
// It MUST be called inside the visibility barrier (the enclosing
// ApplyAtomically / ApplyInsideLocked window), BEFORE the WAL fsync and the index
// commit, so a violation rolls the whole transaction back before any reader can
// observe it. Because the barrier excludes concurrent writers and Views, it reads
// graph state directly via the barrier-safe [lpg.Graph.HasNodeLabel] /
// [lpg.Graph.GetNodeProperty] / [lpg.Graph.IsTombstoned] APIs (the same pattern
// reseedConstraintsInsideBarrier uses), never through a barrier-taking reader.
// (This used to name lpg.Graph.View, which would have deadlocked the
// non-re-entrant barrier; rmp #2344 removed it, so the hazard is gone rather than
// merely avoided — but the direct-API pattern is still the right one here.)
//
// It is gated by the caller on [exec.ConstraintRegistry.HasAnyNotNull]; a nil
// receiver, a nil registry, or an empty touched set all short-circuit to nil.
func (t *touchedNodes) checkNotNullConstraints(reg *exec.ConstraintRegistry, v *lpg.ReadView[string, float64]) error {
	if t.empty() || reg == nil || v == nil {
		return nil
	}
	// THROUGH THE COMMITTING TRANSACTION'S VIEW, never the raw graph (rmp #2350).
	// Every accessor below resolves via [mvcc.Visible] with this transaction's id, so
	// it sees this transaction's own eager writes and NO other transaction's
	// unpublished work. Reading the raw graph instead decided constraints on
	// uncommitted state, in both directions — see the file doc.
	mapper := v.Raw().AdjList().Mapper()
	for key := range t.keys {
		id, ok := mapper.Lookup(key)
		if !ok {
			// The key was never interned (cannot happen for a recorded touch) or
			// has no NodeID — nothing to check.
			continue
		}
		// A node not in the final committed state (deleted / tombstoned) is exempt:
		// the constraint quantifies over nodes that carry the label, and a removed
		// node carries nothing. DETACH DELETE / DELETE therefore need no check.
		if v.IsTombstoned(id) {
			continue
		}
		// Enumerate the node's final-state labels once, then test only those that
		// carry a NOT NULL constraint. NodeLabelsByID avoids the key→ID Mapper
		// lookup we already did above.
		labels := v.NodeLabelsByID(id)
		for _, label := range labels {
			// Property-type constraints (rmp #2202): a present value must have the
			// declared type; an absent one satisfies the constraint.
			if t.sets {
				for _, prop := range reg.PropertyTypeProperties(label) {
					if pv, present := v.GetNodeProperty(key, prop); present {
						if err := reg.CheckPropertyType(label, prop, pv); err != nil {
							return err
						}
					}
				}
			}
			props := reg.NotNullProperties(label)
			for _, prop := range props {
				pv, present := v.GetNodeProperty(key, prop)
				// Absent property and an explicit null are identical in the Cypher
				// data model: both fail IS NOT NULL. GetNodeProperty reports absent
				// via present=false; a stored value is never the zero PropertyValue,
				// but guard Kind()==0 too so the check matches CheckSetProperty.
				if !present || pv.Kind() == 0 {
					return &exec.ConstraintViolationError{
						Label:    label,
						Property: prop,
						Kind:     "NOT NULL",
						Detail:   "property is null on a node carrying the constrained label in its committed state",
					}
				}
			}
		}
	}
	return nil
}
