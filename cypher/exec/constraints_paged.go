package exec

// constraints_paged.go — the Cypher face of the paged engine's constraints
// (sprint 382 task 3441, catalogue need N58).
//
// The paged engine enforces UNIQUE, NOT NULL and PROPERTY TYPE in
// store/index (Constraints.InsertUnique, CheckSet, CheckEntity) and reports a
// violation as a *store/index.ConstraintError, which names tokens by id. This
// file renders that error as the *ConstraintViolationError the current engine
// returns for the same violation — same Kind, same Detail text, the same
// "constraint %q: …" wrapping of a property-type violation — so the error a
// client sees (Neo.ClientError.Schema.ConstraintValidationFailed,
// bolt/server/errors.go) and its message do not depend on the engine. The
// current engine's registry and enforcement are unchanged (D16a); the write
// surface that calls this is task 3450.

import (
	"errors"
	"fmt"

	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
)

// PagedConstraintNames resolves the token ids a paged-engine constraint
// violation carries to the names a client sees.
//
// Implementations must be safe for concurrent use: violations are rendered
// on the goroutines of the transactions that hit them.
type PagedConstraintNames interface {
	// TokenName returns the name of label (EntityNode) or relationship type
	// (EntityRel) token, and false when the id is unknown.
	TokenName(e pagedindex.Entity, token uint32) (string, bool)
	// PropertyKeyName returns the name of property-key token key, and false
	// when the id is unknown.
	PropertyKeyName(key uint32) (string, bool)
}

// Detail texts shared with the current engine's violations.
const (
	// pagedNullValueDetail is the write-time NOT NULL detail
	// (checkSetPropertyLocked).
	pagedNullValueDetail = "value is null"
	// pagedMissingDetail is the commit-time NOT NULL detail
	// (cypher/constraint_check.go, checkNotNullConstraints).
	pagedMissingDetail = "property is null on a node carrying the constrained label in its committed state"
)

// FromPagedConstraintError returns err with a *store/index.ConstraintError in
// its chain rendered as the current engine renders the same violation: a
// *ConstraintViolationError (wrapping [ErrConstraintViolation]) of Kind
// "UNIQUE" with detail "value <v> already exists", "NOT NULL" with the
// write-time detail, or with the commit-time detail wrapped with the
// constraint's name, or "PROPERTY TYPE" wrapped with the constraint's name,
// exactly as [ConstraintRegistry.CheckPropertyType] builds it. A token id names cannot resolve is shown as "#<id>". Any other error,
// nil included, is returned unchanged.
//
// FromPagedConstraintError is safe for concurrent use when names is.
func FromPagedConstraintError(err error, names PagedConstraintNames) error {
	var ce *pagedindex.ConstraintError
	if !errors.As(err, &ce) || ce.Constraint == nil {
		return err
	}
	k := ce.Constraint
	label := pagedTokenName(names, k.Entity, k.Token)
	prop := pagedPropertyKeyName(names, k.PropKey)
	switch ce.Reason {
	case pagedindex.ReasonDuplicate:
		return &ConstraintViolationError{
			Label: label, Property: prop, Kind: "UNIQUE",
			Detail: fmt.Sprintf("value %s already exists", humanConstraintValue(ce.Value)),
		}
	case pagedindex.ReasonNullValue:
		return &ConstraintViolationError{Label: label, Property: prop, Kind: "NOT NULL", Detail: pagedNullValueDetail}
	case pagedindex.ReasonMissing:
		// A commit-time refusal names the constraint, as the current engine's
		// refusal of a transaction that straddles the constraint's creation does
		// (rmp #3532, FINDING 5782): the committing statement may not be the
		// one that wrote the node, so the name is what tells the client which
		// rule refused the commit.
		cv := &ConstraintViolationError{Label: label, Property: prop, Kind: "NOT NULL", Detail: pagedMissingDetail}
		if k.Name == "" {
			return cv
		}
		return fmt.Errorf("constraint %q: %w", k.Name, cv)
	case pagedindex.ReasonType:
		return propertyTypeViolation(k.Name, label, prop, k.Type, ce.Value)
	}
	return &ConstraintViolationError{Label: label, Property: prop, Kind: k.Kind.String(), Detail: ce.Error()}
}

// pagedTokenName resolves a label or relationship-type token id.
func pagedTokenName(names PagedConstraintNames, e pagedindex.Entity, token uint32) string {
	if names != nil {
		if s, ok := names.TokenName(e, token); ok {
			return s
		}
	}
	return fmt.Sprintf("#%d", token)
}

// pagedPropertyKeyName resolves a property-key token id.
func pagedPropertyKeyName(names PagedConstraintNames, key uint32) string {
	if names != nil {
		if s, ok := names.PropertyKeyName(key); ok {
			return s
		}
	}
	return fmt.Sprintf("#%d", key)
}

// ConstraintKindFromPaged maps a paged-engine constraint kind (the schema
// record's subKind, store/index.ConstraintKind) to the registry's
// [ConstraintKind]; false for an unknown kind.
func ConstraintKindFromPaged(k pagedindex.ConstraintKind) (ConstraintKind, bool) {
	switch k {
	case pagedindex.ConstraintUnique:
		return ConstraintUnique, true
	case pagedindex.ConstraintNotNull:
		return ConstraintNotNull, true
	case pagedindex.ConstraintPropertyType:
		return ConstraintPropertyType, true
	}
	return 0, false
}
