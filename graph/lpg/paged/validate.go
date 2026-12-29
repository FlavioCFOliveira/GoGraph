package paged

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Schema validator hook (task 3435).
//
// The validator is installed with [Graph.SetValidator] (lpg.Graph.SetValidator
// forwards to it). Every property write of a
// [Tx] — SetNodeProperty, SetRelProperty, and the properties of CreateNode
// and CreateRel — runs the per-value check before the transaction writes
// anything for it (writer start, token creation, claim, undo append, in-place
// write), so a refused value leaves nothing to roll back. Whole-node
// invariants (required properties) are checked at node finalisation by
// [Tx.ValidateNode], as lpg.Graph.ValidateNode does.

// validateProp checks one property value at the write boundary: a temporal,
// also inside a list, must lie in the openCypher year range
// (temporalbound.Check, rmp #3767) unless ctx carries temporalbound.KeepStored
// (a migration copying an existing store); then the installed validator runs.
func (t *Tx[N, W]) validateProp(ctx context.Context, key string, v value.PropertyValue) error {
	if err := temporalbound.Check(key, v); err != nil && !temporalbound.Keeping(ctx) {
		return err
	}
	return t.g.validateProperty(key, v)
}

// validateProps runs validateProp on every property of props, in order; the
// first refusal is returned.
func (t *Tx[N, W]) validateProps(ctx context.Context, props []Property) error {
	for _, p := range props {
		if err := t.validateProp(ctx, p.Key, p.Value); err != nil {
			return err
		}
	}
	return nil
}

// ValidateNode enforces the installed validator's whole-node invariants
// (value.NodeValidator, such as required properties) on node id as the
// transaction sees it, own writes included. It is the node-finalisation hook:
// a caller building a node (CreateNode, then any AddLabel and SetNodeProperty)
// calls it once the node is complete and, on a non-nil return, rolls the
// transaction back. It returns nil when no validator is installed, when the
// installed validator does not implement value.NodeValidator, or when the node
// does not exist at the transaction's view. It writes nothing.
func (t *Tx[N, W]) ValidateNode(ctx context.Context, id uint64) (err error) {
	defer func() { err = storeerr.Map(err) }()
	if t.done.Load() {
		return ErrTxDone
	}
	nv, ok := t.g.Validator().(value.NodeValidator)
	if !ok {
		return nil
	}
	if err := t.checkUsable(ctx); err != nil {
		return err
	}
	toks := t.g.c.Tokens
	ids, ok, err := t.labelsOf(ctx, id, nil)
	if err != nil || !ok {
		return err
	}
	labels := make([]string, 0, len(ids))
	for _, l := range ids {
		name, found, err := toks.Resolve(ctx, record.TokenLabel, l)
		if err != nil {
			return fmt.Errorf("paged: resolve label %d of node %d: %w", l, id, err)
		}
		if !found {
			return fmt.Errorf("%w: label token %d of node %d has no name", record.ErrCorrupt, l, id)
		}
		labels = append(labels, name)
	}
	pc := t.g.c.Kernel.PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(ctx, t.Snapshot(), id); err != nil || !ok {
		return err
	}
	props := make(map[string]value.PropertyValue)
	for pc.Next() {
		key := pc.Key()
		name, found, err := toks.Resolve(ctx, record.TokenPropKey, key)
		if err != nil {
			return fmt.Errorf("paged: resolve property key %d of node %d: %w", key, id, err)
		}
		if !found {
			return fmt.Errorf("%w: property key token %d of node %d has no name", record.ErrCorrupt, key, id)
		}
		v, err := pc.Value()
		if err != nil {
			return err
		}
		props[name] = v
	}
	if err := pc.Err(); err != nil {
		return err
	}
	return nv.ValidateNode(labels, props)
}

// validatorHolder boxes a [value.SchemaValidator] for an atomic swap.
type validatorHolder struct{ v value.SchemaValidator }

// SetValidator installs v as the schema validator of every later write; nil
// clears it. It implements [BackendValidation]. Safe for concurrent use.
func (g *Graph[N, W]) SetValidator(v value.SchemaValidator) {
	if v == nil {
		g.validator.Store(nil)
		return
	}
	g.validator.Store(&validatorHolder{v: v})
}

// Validator returns the installed schema validator, or nil. Safe for
// concurrent use.
func (g *Graph[N, W]) Validator() value.SchemaValidator {
	if h := g.validator.Load(); h != nil {
		return h.v
	}
	return nil
}

// validateProperty runs the installed validator on one property value; nil
// when none is installed.
func (g *Graph[N, W]) validateProperty(key string, v value.PropertyValue) error {
	if h := g.validator.Load(); h != nil {
		return h.v.Validate(key, v)
	}
	return nil
}
