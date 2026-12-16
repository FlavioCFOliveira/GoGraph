package exec

// constraint_property_type.go — property-type constraints in the
// ConstraintRegistry (rmp #2202, docs/design-schema-indexes-376.md §3).
//
// A property-type constraint CREATE CONSTRAINT … FOR (n:L) REQUIRE n.p IS :: T
// requires every node that carries L and HAS p to hold a value of type T. It
// does not require existence: an absent property satisfies it (Neo4j Cypher
// Manual 5, constraints/syntax). Like NOT NULL it is a COMMIT-TIME invariant
// over the transaction's final state, checked by the engine over the nodes the
// transaction touched ([ConstraintRegistry.CheckPropertyType]) and, for a
// transaction that straddles the constraint's registration, by the
// commit-time checks of the paged write path (cypher, pagedCommitChecks). The
// type language lives in
// internal/proptype.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
)

// RegisterPropertyType adds a property-type constraint on (label, prop)
// requiring propertyType, which is parsed and normalised; the canonical text
// is what [ConstraintRegistry.PropertyTypeOf] and SHOW report. A malformed
// propertyType is an error and registers nothing. Re-registering the same key
// replaces the type without a new generation.
//
// RegisterPropertyType is safe for concurrent use.
func (r *ConstraintRegistry) RegisterPropertyType(label, prop, propertyType string) error {
	t, err := proptype.Parse(propertyType)
	if err != nil {
		return err
	}
	r.mu.Lock()
	key := constraintKey(label, prop)
	if _, existed := r.propType[key]; !existed {
		r.propTypeActive.Add(1)
		r.propTypeSince[key] = r.gen.Add(1)
	}
	r.propType[key] = t
	addLabelProp(r.propTypeByLabel, label, prop)
	r.rebuildScopeLocked()
	r.mu.Unlock()
	return nil
}

// UnregisterPropertyType removes the property-type constraint on (label,
// prop). No-op if absent.
//
// UnregisterPropertyType is safe for concurrent use.
func (r *ConstraintRegistry) UnregisterPropertyType(label, prop string) {
	r.mu.Lock()
	key := constraintKey(label, prop)
	if _, existed := r.propType[key]; existed {
		r.propTypeActive.Add(-1)
	}
	delete(r.propType, key)
	delete(r.propTypeNames, key)
	delete(r.propTypeSince, key)
	removeLabelProp(r.propTypeByLabel, label, prop)
	r.rebuildScopeLocked()
	r.mu.Unlock()
}

// PropertyTypeOf returns the canonical type text of the property-type
// constraint on (label, prop), or ("", false) when there is none.
//
// PropertyTypeOf is safe for concurrent use.
func (r *ConstraintRegistry) PropertyTypeOf(label, prop string) (string, bool) {
	r.mu.RLock()
	t, ok := r.propType[constraintKey(label, prop)]
	r.mu.RUnlock()
	if !ok {
		return "", false
	}
	return t.String(), true
}

// HasAnyPropertyType reports whether at least one property-type constraint is
// registered, WITHOUT taking the registry lock. It is the write path's gate for
// recording property-set touches and running the commit-time check; it is
// sound for the reason [ConstraintRegistry.HasAnyNotNull] is.
//
// HasAnyPropertyType is safe for concurrent use.
func (r *ConstraintRegistry) HasAnyPropertyType() bool { return r.propTypeActive.Load() > 0 }

// PropertyTypeProperties returns the property keys carrying a property-type
// constraint on label, or nil. The result is the registry's own copy-on-write
// slice and is READ-ONLY, exactly as [ConstraintRegistry.NotNullProperties]'s.
//
// PropertyTypeProperties is safe for concurrent use.
func (r *ConstraintRegistry) PropertyTypeProperties(label string) []string {
	r.mu.RLock()
	out := r.propTypeByLabel[label]
	r.mu.RUnlock()
	return out
}

// CheckPropertyType checks value, the final-state value of prop on a node that
// carries label, against the property-type constraint on (label, prop). It
// returns nil when there is no such constraint or the value conforms (an
// absent value always conforms), and otherwise a *ConstraintViolationError of
// Kind "PROPERTY TYPE", which wraps [ErrConstraintViolation].
//
// CheckPropertyType is safe for concurrent use.
func (r *ConstraintRegistry) CheckPropertyType(label, prop string, value lpg.PropertyValue) error {
	r.mu.RLock()
	t, ok := r.propType[constraintKey(label, prop)]
	name := r.propTypeNames[constraintKey(label, prop)]
	r.mu.RUnlock()
	if !ok || t.Accepts(value) {
		return nil
	}
	return propertyTypeViolation(name, label, prop, t, value)
}

// propertyTypeViolation builds the typed violation of the constraint named
// name, wrapped with the name when there is one.
func propertyTypeViolation(name, label, prop string, t proptype.Type, value lpg.PropertyValue) error {
	cv := &ConstraintViolationError{
		Label: label, Property: prop, Kind: "PROPERTY TYPE",
		Detail: fmt.Sprintf("value of type %s is not %s", proptype.ValueTypeName(value), t.String()),
	}
	if name == "" {
		return cv
	}
	return fmt.Errorf("constraint %q: %w", name, cv)
}

// SetConstraintNameOfKind is [ConstraintRegistry.SetConstraintName] for any
// constraint kind, property type included.
//
// SetConstraintNameOfKind is safe for concurrent use.
func (r *ConstraintRegistry) SetConstraintNameOfKind(kind ConstraintKind, label, prop, name string) {
	if name == "" {
		return
	}
	r.mu.Lock()
	key := constraintKey(label, prop)
	switch kind {
	case ConstraintUnique:
		r.uniqueNames[key] = name
	case ConstraintNotNull:
		r.notNullNames[key] = name
	case ConstraintPropertyType:
		r.propTypeNames[key] = name
	}
	r.mu.Unlock()
}
