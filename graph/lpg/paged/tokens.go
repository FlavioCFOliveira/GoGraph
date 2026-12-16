package paged

import (
	"context"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Tokens maps names to the identifiers the in-memory engine's registries use
// (value.LabelID, value.PropertyKeyID), delegating to the store's token store
// (task 3417, NOTE 4552): token ids start at 1 (record.FirstTokenID) and lpg
// ids at 0, so lpg id = token id − 1. Relationship types use value.LabelID, as
// the in-memory engine's edge labels do. Unlike the in-memory registries,
// every method takes a context and returns the store's errors.
//
// Tokens is a small value, safe for concurrent use.
type Tokens struct {
	s *record.TokenStore
}

// TokenIDs returns the token mapping of the store.
func (g *Graph[N, W]) TokenIDs() Tokens { return Tokens{s: g.c.Tokens} }

// toLPG maps a token id to its lpg id.
func toLPG(id uint32) uint32 { return id - record.FirstTokenID }

// fromLPG maps an lpg id to its token id; ok is false for an id no token can
// have.
func fromLPG(id uint32) (uint32, bool) {
	if id > math.MaxUint32-record.FirstTokenID {
		return 0, false
	}
	return id + record.FirstTokenID, true
}

// lookup returns the lpg id of name of kind.
func (t Tokens) lookup(ctx context.Context, kind record.TokenKind, name string) (uint32, bool, error) {
	id, ok, err := t.s.Lookup(ctx, kind, name)
	if err != nil || !ok {
		return 0, false, err
	}
	return toLPG(id), true, nil
}

// intern returns the lpg id of name of kind, creating the token (D22: never
// undone).
func (t Tokens) intern(ctx context.Context, kind record.TokenKind, name string) (uint32, error) {
	id, err := t.s.Create(ctx, kind, name)
	if err != nil {
		return 0, err
	}
	return toLPG(id), nil
}

// name returns the name of lpg id of kind.
func (t Tokens) name(ctx context.Context, kind record.TokenKind, id uint32) (string, bool, error) {
	tok, ok := fromLPG(id)
	if !ok {
		return "", false, nil
	}
	n, found, err := t.s.Resolve(ctx, kind, tok)
	if err != nil {
		return "", false, fmt.Errorf("paged: resolve %s %d: %w", kind, id, err)
	}
	return n, found, nil
}

// Label returns the lpg id of label name; false when it was never created.
func (t Tokens) Label(ctx context.Context, name string) (value.LabelID, bool, error) {
	id, ok, err := t.lookup(ctx, record.TokenLabel, name)
	return value.LabelID(id), ok, err
}

// InternLabel returns the lpg id of label name, creating it when new.
func (t Tokens) InternLabel(ctx context.Context, name string) (value.LabelID, error) {
	id, err := t.intern(ctx, record.TokenLabel, name)
	return value.LabelID(id), err
}

// LabelName returns the name of label id.
func (t Tokens) LabelName(ctx context.Context, id value.LabelID) (string, bool, error) {
	return t.name(ctx, record.TokenLabel, uint32(id))
}

// RelType returns the lpg id of relationship type name; false when it was
// never created.
func (t Tokens) RelType(ctx context.Context, name string) (value.LabelID, bool, error) {
	id, ok, err := t.lookup(ctx, record.TokenRelType, name)
	return value.LabelID(id), ok, err
}

// InternRelType returns the lpg id of relationship type name, creating it
// when new.
func (t Tokens) InternRelType(ctx context.Context, name string) (value.LabelID, error) {
	id, err := t.intern(ctx, record.TokenRelType, name)
	return value.LabelID(id), err
}

// RelTypeName returns the name of relationship type id.
func (t Tokens) RelTypeName(ctx context.Context, id value.LabelID) (string, bool, error) {
	return t.name(ctx, record.TokenRelType, uint32(id))
}

// PropertyKey returns the lpg id of property key name; false when it was
// never created.
func (t Tokens) PropertyKey(ctx context.Context, name string) (value.PropertyKeyID, bool, error) {
	id, ok, err := t.lookup(ctx, record.TokenPropKey, name)
	return value.PropertyKeyID(id), ok, err
}

// InternPropertyKey returns the lpg id of property key name, creating it when
// new.
func (t Tokens) InternPropertyKey(ctx context.Context, name string) (value.PropertyKeyID, error) {
	id, err := t.intern(ctx, record.TokenPropKey, name)
	return value.PropertyKeyID(id), err
}

// PropertyKeyName returns the name of property key id.
func (t Tokens) PropertyKeyName(ctx context.Context, id value.PropertyKeyID) (string, bool, error) {
	return t.name(ctx, record.TokenPropKey, uint32(id))
}
