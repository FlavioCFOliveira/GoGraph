package exec

// label_constraints.go — UNIQUE enforcement on the LABEL-set path (rmp #2352).
//
// # The hole this closes
//
// A UNIQUE constraint binds a (label, property) PAIR, so a node comes under it by
// acquiring EITHER half. Every reservation call site was a property-set path —
// [CreateNode], [SetProperty], [SetAllProperties], the MERGE property paths — and
// none of them is reached by `SET n:Label`. The value-set therefore never learned
// that the node had joined the constrained label, and this committed clean:
//
//	CREATE CONSTRAINT person_email_uq ON (n:Person) ASSERT n.email IS UNIQUE
//	CREATE (a:Person {email:'dup@example.com'})
//	CREATE (b:Plain  {email:'dup@example.com'})   -- unconstrained: not a :Person
//	MATCH (b:Plain) SET b:Person                  -- accepted, committed
//
// leaving two :Person nodes sharing one supposedly unique email. No concurrency is
// involved; it is a plain Consistency violation on a single-threaded path.
//
// # Both directions are enforced, and the second one is the easy one to forget
//
// `REMOVE n:Label` takes the node back OUT of the constraint, so it must give the
// value back. Omitting that leaves a phantom reservation that refuses a later
// legitimate write of the same value for ever — the failure mode #1342 records and
// the one a captured alias of per-row state produces.
//
// # Two guards that are not optional
//
// Both are about a write that changes nothing:
//
//   - SET of a label the node ALREADY carries reserves nothing. Its value is
//     already in the value-set — reserved when the property was written — so
//     reserving again would report the node as a duplicate of ITSELF.
//   - REMOVE of a label the node does NOT carry releases nothing. The value-set is
//     keyed by (label, value) and not by node, so releasing on behalf of a node
//     that never held the label would hand away ANOTHER node's live reservation and
//     admit a genuine duplicate afterwards.
//
// # Null is not constrained
//
// A node with no value for the constrained property is outside the constraint
// entirely, so acquiring the label reserves nothing and any number of such nodes
// may carry the label together. This is the same rule [propertyValueToString]
// already applies on the property path (it reports no key for the zero
// PropertyValue) and that [ConstraintRegistry.SeedUniqueValues] applies at
// constraint-creation time. Requiring the property is the NOT NULL constraint's
// job, enforced separately at commit time (cypher/constraint_check.go).
//
// # The zero-constraint path must stay free
//
// [ConstraintRegistry.HasAnyUnique] is a lock-free atomic load and is the caller's
// gate. With it false NOTHING here runs: no registry lock, no graph read, no
// allocation. That is not a nicety — [ConstraintRegistry.uniqueActive] records
// that this registry's lock was 57 % of ALL lock delay at sixteen writers on a
// schema with no constraints at all, once rmp #2306 let writers overlap.

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// txVisibleNodeReader is implemented by a mutator that can read a node's label
// membership and property values through its OWN write transaction's view.
//
// It exists because the mutator's ordinary [GraphMutator.NodeLabels] /
// [GraphMutator.NodeProperties] read the RAW graph at present time. GoGraph
// updates a stored value IN PLACE and keeps the inverse in the version chain, so
// an accessor that resolves no version returns the NEWEST value — another
// transaction's uncommitted work included. Deciding a constraint on that is the
// defect rmp #2350 fixed for the commit-time NOT NULL check, and the label path
// would reintroduce it: it reads the node's property to decide what to reserve,
// so a peer's unpublished property write would be reserved (or a peer's
// unpublished label write would suppress the reservation) on this transaction's
// behalf.
//
// It is an OPTIONAL interface asserted at the call site. The fallback is not a degradation: a mutator
// that does not implement it carries no transaction at all (the read-only and
// test stubs), and for such a caller the present IS its view.
type txVisibleNodeReader interface {
	// HasNodeLabelInTx reports whether n carries label in this transaction's view.
	HasNodeLabelInTx(n, label string) bool
	// NodePropertyInTx returns the value n carries under key in this
	// transaction's view, and whether it carries one at all.
	NodePropertyInTx(n, key string) (lpg.PropertyValue, bool)
	// NodeLabelsInTx returns n's FULL label set in this transaction's view.
	//
	// The label path needed only the single-label probe above, because it already
	// knows which label it is attaching. The PROPERTY path does not: it must ask
	// which constraints the node is currently subject to, which means enumerating
	// its labels — and enumerating them from the raw graph is the defect rmp #2355
	// fixed. See [labelsInTx].
	NodeLabelsInTx(n string) []string
}

// labelsInTx returns n's labels as THIS transaction sees them: its own eager writes
// included, no other transaction's unpublished work.
//
// # Why every constraint decision on the property path must come through here
//
// A UNIQUE constraint attaches to a LABEL, so deciding what to reserve or release
// for a property write starts by asking which labels the node carries. Asking the
// raw graph gets the newest stored value, which includes other in-flight
// transactions' eager writes — and conflicts are per SUBSTORE, so a peer writing the
// LABEL while this transaction writes the PROPERTY never collides. rmp #2355
// measured both halves of the consequence:
//
//	T1: REMOVE b:Person      (uncommitted; the raw bag now shows no :Person)
//	T2: SET b.email = 'new'  (raw read => "unconstrained" => NO reservation)
//	T1: ROLLBACK             (b is a :Person again)
//	=> a second :Person then took 'new' too, and 'old' was never released,
//	   leaving it reserved with no live node holding it.
//
// ONE helper rather than a corrected read at each of the ~26 decision sites,
// deliberately: the drift between sites is what left the property path behind when
// rmp #2352 hardened the label path, and a single choke point is what stops the next
// site from drifting again.
//
// The fallback is not a degradation. A mutator that does not implement
// [txVisibleNodeReader] carries no transaction at all — the read-only and test stubs
// — and for such a caller the present IS its view.
func labelsInTx(mut GraphMutator, n string) []string {
	if tv, ok := mut.(txVisibleNodeReader); ok {
		return tv.NodeLabelsInTx(n)
	}
	return mut.NodeLabels(n)
}

// nodeStateReader reads the label membership and property values the label
// constraint path needs, through the mutator's transaction view when it has one
// and through the mutator's plain accessors otherwise.
//
// The zero value is unusable; build one with [nodeStateReaderFor]. It is a value
// type carrying two words so a caller can hoist it out of a per-label loop
// without allocating.
type nodeStateReader struct {
	tx  txVisibleNodeReader // nil when the mutator carries no transaction
	mut GraphMutator
}

// nodeStateReaderFor binds a reader to mut, preferring its transaction view.
func nodeStateReaderFor(mut GraphMutator) nodeStateReader {
	tv, _ := mut.(txVisibleNodeReader)
	return nodeStateReader{tx: tv, mut: mut}
}

// hasLabel reports whether n carries label.
func (r nodeStateReader) hasLabel(n, label string) bool {
	if r.tx != nil {
		return r.tx.HasNodeLabelInTx(n, label)
	}
	for _, l := range r.mut.NodeLabels(n) {
		if l == label {
			return true
		}
	}
	return false
}

// property returns n's value for key, and whether it has one.
func (r nodeStateReader) property(n, key string) (lpg.PropertyValue, bool) {
	if r.tx != nil {
		return r.tx.NodePropertyInTx(n, key)
	}
	v, ok := r.mut.NodeProperties(n)[key]
	return v, ok
}

// reserveLabelUnique enforces every UNIQUE constraint that attaching label to
// nodeKey brings into play, reserving the node's current value for each
// constrained property so no concurrent or subsequent writer can take it.
//
// It returns a *ConstraintViolationError wrapping [ErrConstraintViolation] when
// the node's value for a constrained property is already held under that label.
// Nothing records an inverse here: no mutator of the module owns a
// [ConstraintTxn], and on the paged engine a UNIQUE reservation is an entry of
// the constraint's B+tree, which the storage transaction's abort removes
// (store/index Constraints.InsertUnique).
//
// It MUST be called BEFORE [GraphMutator.SetNodeLabel]: the already-carries-it
// guard reads the node's labels, and after the write that guard would suppress
// the very check it is meant to admit.
//
// Callers gate on [ConstraintRegistry.HasAnyUnique]; reg must be non-nil.
func reserveLabelUnique(
	reg *ConstraintRegistry, mgr *index.Manager,
	rd nodeStateReader, nodeKey, label string,
) error {
	props := reg.UniqueProperties(label)
	if len(props) == 0 {
		return nil // this label is not part of any uniqueness constraint
	}
	if rd.hasLabel(nodeKey, label) {
		// Already a member: its values are already reserved under this label, so
		// re-reserving would reject the node as its own duplicate. This also makes
		// a repeated label in one statement (SET n:A:A) idempotent, because the
		// first iteration's write is visible to the second's read.
		return nil
	}
	for _, prop := range props {
		value, ok := rd.property(nodeKey, prop)
		if !ok || value.Kind() == 0 {
			continue // null: not constrained by UNIQUE
		}
		if err := reg.ReserveSetProperty(nil, []string{label}, prop, value, mgr); err != nil {
			return err
		}
	}
	return nil
}

// releaseLabelUnique gives back every UNIQUE reservation that detaching label
// from nodeKey frees, so a later legitimate write of the same value is not
// refused by a phantom.
//
// It MUST be called BEFORE [GraphMutator.RemoveNodeLabel]: it reads both the
// node's membership and its property values, and after the write neither is
// available to read.
//
// Callers gate on [ConstraintRegistry.HasAnyUnique]; reg must be non-nil.
func releaseLabelUnique(
	reg *ConstraintRegistry,
	rd nodeStateReader, nodeKey, label string,
) {
	props := reg.UniqueProperties(label)
	if len(props) == 0 {
		return // this label is not part of any uniqueness constraint
	}
	if !rd.hasLabel(nodeKey, label) {
		// Not a member: this REMOVE frees nothing. Releasing anyway would hand
		// away whichever OTHER node genuinely holds this value under this label.
		return
	}
	for _, prop := range props {
		value, ok := rd.property(nodeKey, prop)
		if !ok || value.Kind() == 0 {
			continue // null: nothing was ever reserved
		}
		reg.ReleasePropertyValue(nil, []string{label}, prop, value)
	}
}

// EnforceUniqueOnLabelSet and EnforceUniqueOnLabelRemove are the LABEL half of the
// choke point (rmp #2358): the mutator adapter calls them from inside its own
// SetNodeLabel / RemoveNodeLabel, so an operator that writes a label cannot skip
// enforcement by forgetting to call anything.
//
// # Why enforcement moved here, and what it is worth
//
// GoGraph used to enforce UNIQUE at each write SITE. Nothing in that design forced
// a NEW site to enforce anything: an operator that wrote a label and forgot to
// reserve compiled, passed every existing test, and silently admitted duplicates.
// That happened twice in one sprint — the SetLabels operator (rmp #2352), then both
// MERGE action paths — which is why the placement, not the semantics, was the
// defect.
//
// Both reference engines enforce at the single write surface every operator must
// traverse. Memgraph's VertexAccessor::AddLabel does both halves itself
// (src/storage/v2/vertex_accessor.cpp:232, commit 343f7fe); Neo4j's
// Operations.nodeAddLabel validates through checkConstraintsAndAddLabelToNode BEFORE
// txState().nodeDoAddLabel, and nodeRemoveLabel is symmetric
// (community/kernel/.../newapi/Operations.java:791-850, commit eccd584). GoGraph
// already used this shape for its own NOT NULL enforcement — the touch lives in the
// adapters — so UNIQUE was the outlier.
//
// # The zero-constraint path stays free
//
// [ConstraintRegistry.HasAnyUnique] is a lock-free atomic load and it is the gate
// here, so a schema with no UNIQUE constraint pays one nil check and one atomic load
// per label write and nothing else: no registry lock, no graph read, no allocation.
// That matters — [ConstraintRegistry.uniqueActive] records this registry's lock at
// 57 % of ALL lock delay at sixteen writers on a schema with no constraints at all.
//
// The caller passes ITSELF as mutator, which is what makes the transaction-visible
// reads ([labelsInTx], [txVisibleNodeReader]) resolve through the writing
// transaction rather than the raw graph.
func EnforceUniqueOnLabelSet(
	reg *ConstraintRegistry, mutator GraphMutator, mgr *index.Manager, nodeKey, label string,
) error {
	if reg == nil || !reg.HasAnyUnique() {
		return nil
	}
	return reserveLabelUnique(reg, mgr, nodeStateReaderFor(mutator), nodeKey, label)
}

// EnforceUniqueOnLabelRemove gives back what detaching label frees. It MUST run
// before the label is actually detached — it reads both the membership and the
// property values, and after the write neither is available. See
// [EnforceUniqueOnLabelSet] for the placement rationale.
func EnforceUniqueOnLabelRemove(
	reg *ConstraintRegistry, mutator GraphMutator, nodeKey, label string,
) {
	if reg == nil || !reg.HasAnyUnique() {
		return
	}
	releaseLabelUnique(reg, nodeStateReaderFor(mutator), nodeKey, label)
}

// EnforceUniqueOnPropertySet is the PROPERTY half of the choke point (rmp #2358):
// the mutator adapter calls it from inside its own SetNodeProperty, so an operator
// that writes a property cannot skip enforcement.
//
// # The release must precede the check, and it is not an optimisation
//
// The node's OWN old value is released first, even when it equals the new one.
// Without that, an idempotent self-set — SET n.k = n.k, and every statement that
// rewrites a value unchanged — would be rejected as a duplicate of ITSELF. Releasing
// first cannot mask a real cross-node duplicate, because a UNIQUE constraint
// guarantees at most one holder of a value: whatever is released was this node's.
//
// # Which labels
//
// [labelsInTx], never the raw label set: a UNIQUE constraint attaches to a label, so
// deciding what to reserve starts by asking which labels the node carries, and
// asking the raw graph would include another in-flight transaction's uncommitted
// label writes. That is the defect rmp #2355 fixed at each site individually, and
// having ONE site is what stops the next one from drifting.
//
// The old value is likewise read through the transaction's view rather than the raw
// store — for the same reason, and because a value this transaction has already
// written is the one it must give back.
//
// Callers gate on nothing: the zero-constraint check is here, and it is a lock-free
// atomic load.
func EnforceUniqueOnPropertySet(
	reg *ConstraintRegistry, mutator GraphMutator, mgr *index.Manager,
	nodeKey, key string, value lpg.PropertyValue,
) error {
	if reg == nil || !reg.HasAnyUnique() {
		return nil
	}
	labels := labelsInTx(mutator, nodeKey)
	if len(labels) == 0 {
		return nil // an unlabelled node is under no UNIQUE constraint
	}
	rd := nodeStateReaderFor(mutator)
	if old, had := rd.property(nodeKey, key); had && old.Kind() != 0 {
		reg.ReleasePropertyValue(nil, labels, key, old)
	}
	return reg.ReserveSetProperty(nil, labels, key, value, mgr)
}

// EnforceUniqueOnPropertyDelete gives back what removing a property frees, so a
// later legitimate write of the same value is not refused by a phantom.
//
// It MUST run before the property is removed: it reads the value it is releasing.
// SET n.k = null is a removal and reaches here through the same door.
func EnforceUniqueOnPropertyDelete(
	reg *ConstraintRegistry, mutator GraphMutator, nodeKey, key string,
) {
	if reg == nil || !reg.HasAnyUnique() {
		return
	}
	labels := labelsInTx(mutator, nodeKey)
	if len(labels) == 0 {
		return
	}
	rd := nodeStateReaderFor(mutator)
	if old, had := rd.property(nodeKey, key); had && old.Kind() != 0 {
		reg.ReleasePropertyValue(nil, labels, key, old)
	}
}

// isConstraintViolation reports whether err is (or wraps) a constraint violation.
//
// It exists because enforcement moved INSIDE the mutator (rmp #2358): a write
// method now returns either a genuine write failure, which its caller wraps with
// operator context, or a violation, which must reach the caller UNWRAPPED so
// errors.As can recover the typed *ConstraintViolationError the Bolt layer reports.
// Wrapping a violation in an operator's own message is not cosmetic — it changes the
// error TYPE a driver sees, and the TCK asserts on that type.
func isConstraintViolation(err error) bool {
	return errors.Is(err, ErrConstraintViolation)
}
