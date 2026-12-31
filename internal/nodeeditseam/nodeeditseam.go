// Package nodeeditseam lets store/txn/pagedcommit write several changes of one node as one
// version of it, without that step being part of the module's public API.
//
// # Why this package exists
//
// A buffered transaction knows all changes of a node before it writes the first one.
// graph/lpg/paged offers one write for a node's labels and another for its properties, so a
// buffer with both would write the whole node twice. The combined write is an unexported method
// of every paged.Tx instantiation; graph/lpg/paged registers it here from an init function, and
// Go's internal-package rule keeps this package importable only from inside the module (as
// internal/admitseam does).
//
// # Concurrency
//
// The registrations are written once during package initialisation, before any goroutine of the
// program can call [Apply] or [KeyCodec], and are read-only afterwards. Apply has the contract of the
// transaction it is given: one goroutine at a time.
package nodeeditseam

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// Property is a property to set. It is a plain value.
type Property struct {
	Key   string
	Value value.PropertyValue
}

// Edit is a change of one node, applied in the order of its fields: labels removed,
// properties removed and set, labels added. A name is in one field at most, except that a
// label may be repeated in its own. An Edit is a plain value.
type Edit struct {
	RemoveLabels []string
	RemoveProps  []string
	SetProps     []Property
	AddLabels    []string
	// LabelFirst reports that the first change is one of a label: a write conflict of the
	// edit is then reported as one of the node's labels.
	LabelFirst bool
}

// The registered steps. Written once by [Register] during package initialisation; read-only
// afterwards.
var (
	apply    func(ctx context.Context, tx any, id uint64, e *Edit) error
	keyCodec func(g any) any
)

// Register installs write as the combined write and key as [KeyCodec]. graph/lpg/paged calls it
// once, from an init function. A second registration is a programming error and panics.
func Register(write func(ctx context.Context, tx any, id uint64, e *Edit) error, key func(g any) any) {
	if apply != nil {
		panic("nodeeditseam: Register called twice")
	}
	apply, keyCodec = write, key
}

// KeyCodec returns the codec.Codec[N] of the user keys of g, a *paged.Graph[N, W]. Two keys name
// one node when their encoded forms are equal, which == does not tell for every key type.
func KeyCodec(g any) any { return keyCodec(g) }

// Apply writes e on node id of tx, a *paged.Tx of any instantiation, as one record version. Its
// effect is that of the single writes of the transaction, one after the other. It writes nothing
// when e changes nothing. An error that came after a part of the edit was logged leaves a
// transaction that can only roll back, as any write does.
func Apply(ctx context.Context, tx any, id uint64, e *Edit) error { return apply(ctx, tx, id, e) }
