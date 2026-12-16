package cypher

// index_binding.go — bound hash indexes for CREATE INDEX (task #1340).
//
// CREATE INDEX used to register an empty, unbound hash.Index[string]: nothing
// backfilled the pre-existing nodes and hash.Index.Apply was a no-op, so the
// index stayed permanently empty while the planner happily rewrote the
// matching equality predicate into a NodeByIndexSeek — every query on the
// indexed (label, property) pair returned zero rows with no error, for both
// pre-existing and future data.
//
// The fix has three legs, all in this file plus graph/index/hash:
//
//  1. The engine now creates a BOUND hash index (hash.NewBound) whose
//     binding closures give hash.Index.Apply enough context — interned
//     property/label IDs, value projection, and final-state liveness/label
//     gates — to maintain itself from the index.Manager change fan-out the
//     write path already emits at commit time.
//  2. CREATE INDEX backfills the index from the live graph BEFORE
//     registering it, all under the engine's writer serialisation, so no
//     write transaction can slip between the scan and the registration.
//  3. The index content is exactly the live nodes of the bound label whose
//     bound property holds a plain string — the same population Apply
//     maintains — so the planner's NodeByIndexSeek rewrite stays a
//     transparent optimisation.

import (
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	indexbtree "github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	indexhash "github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// projectStringPropValue projects an index.Change value payload (an
// lpg.PropertyValue on the engine's write path) to a hash-index string key.
// ok is false for absent payloads and non-string property kinds. A temporal
// is a PropTemporal (rmp #3186), so a string payload is always a string.
func projectStringPropValue(v any) (string, bool) {
	pv, ok := propValueOf(v)
	if !ok || pv.Kind() != lpg.PropString {
		return "", false
	}
	s, ok := pv.String()
	if !ok {
		return "", false
	}
	return s, true
}

// propValueOf unwraps an index value payload: an lpg.PropertyValue, or a pointer
// to one. The commit-time fan-out hands the projections a pointer to a scratch
// value so that resolving a node's current value boxes nothing (rmp #2931); the
// change payloads and the build-log recordings carry the value itself.
func propValueOf(v any) (lpg.PropertyValue, bool) {
	switch x := v.(type) {
	case lpg.PropertyValue:
		return x, true
	case *lpg.PropertyValue:
		if x == nil {
			return lpg.PropertyValue{}, false
		}
		return *x, true
	default:
		return lpg.PropertyValue{}, false
	}
}

// nodeIndexEligible returns the [hash.Binding.Eligible] / [btree.Binding.Eligible]
// predicate for an index scoped to labelID on g: the node must exist and carry
// the label at g's instant, read through a node cursor (task 3456). A read
// failure is recorded on the view and reports the node ineligible.
//
// On the paged engine the bound indexes are planner catalogue descriptors that
// receive no change fan-out (D645), so the predicate is consulted only by a
// caller that reads through a view with a paged seam; a view without one
// reports every node ineligible.
func nodeIndexEligible(g *lpg.ReadView[string, float64], label string) func(graph.NodeID) bool {
	ps := pagedOf(g)
	return func(id graph.NodeID) bool {
		if ps == nil {
			return false
		}
		r := pagedReader(ps)
		ok, err := r.nodeHasLabel(uint64(id), label)
		if err != nil {
			_ = r.fail(err) // recorded on the view, which fails the statement
			return false
		}
		return ok
	}
}

// nodeIndexRawValue returns the node's current value of prop on g, BEFORE any
// index-key projection, read through a property cursor at g's snapshot (task
// 3456). ok is false when the node does not exist, carries no such property,
// or g has no paged seam; a read failure is recorded on the view.
func nodeIndexRawValue(
	g *lpg.ReadView[string, float64], prop string,
) func(graph.NodeID) (lpg.PropertyValue, bool) {
	ps := pagedOf(g)
	return func(id graph.NodeID) (lpg.PropertyValue, bool) {
		if ps == nil {
			return lpg.PropertyValue{}, false
		}
		r := pagedReader(ps)
		pv, found, _, err := r.nodeProperty(uint64(id), prop)
		if err != nil {
			_ = r.fail(err) // recorded on the view, which fails the statement
			return lpg.PropertyValue{}, false
		}
		return pv, found
	}
}

// indexTokens refuses an index's label or property longer than
// [lpg.MaxTokenLen] bytes (rmp #2748). The DDL boundary caps both far below
// that, so the refusal is reachable only through a definition that did not
// pass that boundary. The binding's interned ids are zero: a catalogue
// descriptor receives no change fan-out on the paged engine, so they are never
// compared (D645).
func indexTokens(label, prop string) error {
	if err := lpg.CheckToken("label", label); err != nil {
		return err
	}
	return lpg.CheckToken("property key", prop)
}

// newBoundNodeHashIndex builds a hash.Index[string] bound to (label, prop) on
// g. The binding closures read g's FINAL state — Apply runs at commit time,
// after the transaction's eager mutations — which is the state the index must
// converge to (see hash.Binding).
func newBoundNodeHashIndex(
	g *lpg.ReadView[string, float64], label, prop string,
) (*indexhash.Index[string], error) {
	if err := indexTokens(label, prop); err != nil {
		return nil, err
	}
	rawValue := nodeIndexRawValue(g, prop)
	return indexhash.NewBound(indexhash.Binding[string]{
		Label:    label,
		Property: prop,
		Project:  projectStringPropValue,
		Eligible: nodeIndexEligible(g, label),
		CurrentValue: func(id graph.NodeID) (string, bool) {
			pv, ok := rawValue(id)
			if !ok {
				return "", false
			}
			return projectStringPropValue(pv)
		},
	})
}

// numericCompanionSuffix is the reserved name suffix of the internal numeric
// btree companion (#1652). A user index name never carries it (the DDL parser
// assigns no such suffix), so it unambiguously identifies the companion. The
// procs package duplicates this constant (it must not import cypher) to filter
// the companion out of db.indexes(); the two must stay in sync.
const numericCompanionSuffix = "_btree_num"

// numericBTreeName is the deterministic internal name of the numeric companion
// btree built alongside the user-named string btree on every btree CREATE
// INDEX (#1652). It mirrors the string auto-name "<label>_<prop>_btree" that
// findBoundStringBTree probes, with a "_num" suffix, so findBoundNumericBTree
// can locate it without the user ever naming or seeing it. The companion is
// internal: db.indexes() / SHOW INDEXES filter the suffix so the user observes
// exactly the one index they created (see procs.dbIndexes).
func numericBTreeName(label, prop string) string {
	return strings.ToLower(label) + "_" + strings.ToLower(prop) + numericCompanionSuffix
}

// projectNumericPropValue projects an index.Change value payload (an
// lpg.PropertyValue on the engine's write path) to a unified float64 numeric
// btree key (#1652). BOTH PropInt64 and PropFloat64 are indexed under one
// float64 order, because openCypher orders integers and floats in a single
// numeric order and a numeric range seek must be a SUPERSET of every numeric
// match — an int64-only index would silently drop the float-valued matches and
// be a non-superset.
//
// ok is false for absent payloads, non-numeric kinds (string, bool, list, and
// the SOH-tagged temporal encodings carried as PropString), and for a NaN
// float. NaN is never indexed: under the btree total order it would sort below
// every real value and a non-NaN range never returns it, but excluding it at
// projection keeps the index free of a key the predicate `n.x > 30` can never
// match, and the residual Filter is the final backstop regardless. A large
// int64 whose float64 widening loses precision is still indexed — the residual
// Filter removes any boundary false positive (cypher-expert-consultant).
func projectNumericPropValue(v any) (float64, bool) {
	pv, ok := propValueOf(v)
	if !ok {
		return 0, false
	}
	switch pv.Kind() {
	case lpg.PropInt64:
		i, ok := pv.Int64()
		if !ok {
			return 0, false
		}
		return float64(i), true
	case lpg.PropFloat64:
		f, ok := pv.Float64()
		if !ok || math.IsNaN(f) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// newBoundNodeBTreeIndexNumeric builds a btree.Index[float64] bound to
// (label, prop) on g, the UNIFIED numeric companion to the string btree
// [newBoundNodeBTreeIndex] (#1652). It self-maintains from the index.Manager
// change fan-out exactly like the string btree, using projectNumericPropValue
// so a key is created for every integer- or float-valued node and never for a
// non-numeric, temporal, or NaN value. The companion shares the same Binding
// shape, so the engine's CREATE INDEX wiring builds it from the same closures.
func newBoundNodeBTreeIndexNumeric(
	g *lpg.ReadView[string, float64], label, prop string,
) (*indexbtree.Index[float64], error) {
	if err := indexTokens(label, prop); err != nil {
		return nil, err
	}
	rawValue := nodeIndexRawValue(g, prop)
	return indexbtree.NewBound(indexbtree.Binding[float64]{
		Label:    label,
		Property: prop,
		Project:  projectNumericPropValue,
		Eligible: nodeIndexEligible(g, label),
		CurrentValue: func(id graph.NodeID) (float64, bool) {
			pv, ok := rawValue(id)
			if !ok {
				return 0, false
			}
			return projectNumericPropValue(pv)
		},
	})
}

// newBoundNodeBTreeIndex builds a btree.Index[string] bound to (label, prop)
// on g, mirroring [newBoundNodeHashIndex]. The bound btree self-maintains from
// the index.Manager change fan-out (btree.Apply) and uses the SAME
// projectStringPropValue gate as the hash index, so a btree key is never
// created for a non-string or SOH-tagged temporal value — load-bearing for an
// ORDERED index, where a raw temporal encoding would otherwise sort into the
// string key space and a range scan could return nodes the scan+filter path
// rejects (#1505, confirmed by storage-engine-auditor).
func newBoundNodeBTreeIndex(
	g *lpg.ReadView[string, float64], label, prop string,
) (*indexbtree.Index[string], error) {
	if err := indexTokens(label, prop); err != nil {
		return nil, err
	}
	rawValue := nodeIndexRawValue(g, prop)
	return indexbtree.NewBound(indexbtree.Binding[string]{
		Label:    label,
		Property: prop,
		Project:  projectStringPropValue,
		Eligible: nodeIndexEligible(g, label),
		CurrentValue: func(id graph.NodeID) (string, bool) {
			pv, ok := rawValue(id)
			if !ok {
				return "", false
			}
			return projectStringPropValue(pv)
		},
	})
}

// indexDefEntry is one user secondary-index definition tracked by the engine's
// [indexDefRegistry]: its label (or relationship type), property and kind.
type indexDefEntry struct {
	label    string
	property string
	hash     bool // true: hash index; false: btree index (node indexes)
	// bsi marks a bit-sliced node index (rmp #3200); hash is then false.
	bsi bool
	// rel is the flavour of a relationship index (rmp #2166), zero for a node
	// index; label then holds the relationship type.
	rel relprop.Kind
}

// indexDefRegistry is the engine's registry of USER secondary-index
// definitions in its planner catalogue, keyed by index name. The numeric
// companion and the UNIQUE backing indexes never enter it, so it holds exactly
// the user-named indexes a plain CREATE INDEX declares. The paged store holds
// the durable definitions; [Engine.reconcilePagedSchema] keeps this registry
// in step with them.
//
// It is internally synchronised: every access takes the mutex.
type indexDefRegistry struct {
	byName map[string]indexDefEntry
	mu     sync.Mutex
}

// newIndexDefRegistry returns an empty registry.
func newIndexDefRegistry() *indexDefRegistry {
	return &indexDefRegistry{byName: make(map[string]indexDefEntry)}
}

// record registers e under name, replacing any previous definition.
func (r *indexDefRegistry) record(name string, e indexDefEntry) {
	r.mu.Lock()
	r.byName[name] = e
	r.mu.Unlock()
}

// get returns the definition recorded for name.
func (r *indexDefRegistry) get(name string) (indexDefEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byName[name]
	return e, ok
}

// forget removes the definition for name; a name never recorded is a no-op.
func (r *indexDefRegistry) forget(name string) {
	r.mu.Lock()
	delete(r.byName, name)
	r.mu.Unlock()
}

// names returns the recorded index names in ascending order.
func (r *indexDefRegistry) names() []string {
	r.mu.Lock()
	out := make([]string, 0, len(r.byName))
	for name := range r.byName {
		out = append(out, name)
	}
	r.mu.Unlock()
	slices.Sort(out)
	return out
}

// recordIndexDef records a user node index definition in the engine registry.
// Callers hold the engine's schema serialisation. The numeric companion and
// UNIQUE backing index are NOT recorded through this method.
func (e *Engine) recordIndexDef(name string, hash bool, label, property string) {
	e.indexDefReg.record(name, indexDefEntry{hash: hash, label: label, property: property})
}

// forgetIndexDef drops a user index definition from the engine registry.
// Callers hold the engine's schema serialisation.
func (e *Engine) forgetIndexDef(name string) {
	e.indexDefReg.forget(name)
}
