// Package lpgrestore lets the snapshot loader reach the bulk restore entry
// points of graph/lpg, and lets graph/lpg reach the bulk label-slot write of
// graph/adjlist, without any of them being part of the module's public API
// (rmp #3130, rmp #3133, rmp #3135).
//
// # Why this package exists
//
// Each restore is implemented by an unexported method, because it is a
// load-path primitive, not an operation the module offers its users:
//
//   - [RestoreEdgeProperties]: the per-pair edge property restore of lpg.Graph,
//     called by store/snapshot ApplyPropertiesToGraph (rmp #3130);
//   - [RestoreEdgeRelTypeSlots]: the per-slot relationship type restore of
//     lpg.Graph, called by store/snapshot ApplyLabelsToGraph (rmp #3133);
//   - [SetEdgeLabelSlotsIfFree]: the bulk label-slot write of adjlist.AdjList,
//     called by that relationship type restore (rmp #3133);
//   - [RestoreEdgeHandle]: the per-handle relationship type and property
//     restore of lpg.Graph, called by the edge-handle applier of
//     internal/snaprestore, which store/snapshot ApplyEdgeHandlesToGraph and
//     the streamed restore use (rmp #3135).
//
// Each caller lives in another package and cannot name an unexported method.
// Go's internal-package rule makes this package importable only from inside the
// GoGraph module, so it can carry the entry points between the packages without
// widening the public API. The same reasoning motivates internal/planseam and
// internal/sortseam.
//
// # Mechanism
//
// The implementing package registers each implementation once, from an init
// function. A function value cannot be generic, and this package cannot import
// graph/lpg or graph/adjlist (both import it), so each registered function
// takes the graph or adjacency as an any. The edge property records are
// parameterised by the property-value type: lpg and store/snapshot both use
// [EdgeProperty] and [EdgeHandleProperty] instantiated with lpg.PropertyValue,
// which is one type. [RestoreEdgeProperties] and [RestoreEdgeHandle] recover
// the typed function with one type assertion per call, which does not
// allocate.
//
// # Concurrency
//
// The registrations are written once during package initialisation, before any
// goroutine of the program can call an entry point, and are read-only
// afterwards. Each entry point has the concurrency contract of its registered
// implementation: safe for concurrent use.
package lpgrestore

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// EdgeProperty is one per-pair edge property assignment: Value under Key on the
// directed edge from the call's source node to Dst. V is lpg.PropertyValue.
//
// It is a plain value: safe to copy and to read concurrently, not to mutate
// while another goroutine reads it.
type EdgeProperty[V any] struct {
	Value V
	Key   string
	Dst   graph.NodeID
}

// restore holds the registered implementation, a
// func(g any, src graph.NodeID, props []EdgeProperty[V]) error. Written once by
// [Register] during package initialisation; read-only afterwards.
var restore any

// Register installs fn as the restore implementation. graph/lpg calls it once,
// from an init function. A second registration is a programming error and
// panics. Register is not safe for concurrent use; it is meant for package
// initialisation only.
func Register(fn any) {
	if restore != nil {
		panic("lpgrestore: Register called twice")
	}
	restore = fn
}

// RestoreEdgeProperties applies props, in order, to the edges out of src in g,
// with the result of one lpg.Graph.SetEdgeProperty per element in the same
// order, and publishes them as one write. g must be an *lpg.Graph. It returns
// the implementation's error: a refusal wrapping lpg.ErrDirectWriteConflict
// while another transaction holds an uncommitted write on src's adjacency.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func RestoreEdgeProperties[V any](g any, src graph.NodeID, props []EdgeProperty[V]) error {
	fn, ok := restore.(func(any, graph.NodeID, []EdgeProperty[V]) error)
	if !ok {
		panic(fmt.Sprintf("lpgrestore: no restore registered for value type %T", *new(V)))
	}
	return fn(g, src, props)
}

// EdgeSlotRelType is one per-slot relationship type assignment: Name on the
// slot at canonical ordinal Ordinal among the slots of the directed pair from
// the call's source node to Dst. It is the record of
// lpg.Graph.SetEdgeRelTypeAtSlotByID.
//
// It is a plain value: safe to copy and to read concurrently, not to mutate
// while another goroutine reads it.
type EdgeSlotRelType struct {
	Name    string
	Dst     graph.NodeID
	Ordinal int
}

// RelTypeSlotsFunc is the signature of the registered relationship type
// restore: it applies recs to the slots of src in g and returns how many
// records named no slot.
//
// The registered function is safe for concurrent use; see
// [RestoreEdgeRelTypeSlots].
type RelTypeSlotsFunc func(g any, src graph.NodeID, recs []EdgeSlotRelType) (missing int, err error)

// relTypeSlots holds the registered relationship type restore. Written once by
// [RegisterRelTypeSlots] during package initialisation; read-only afterwards.
var relTypeSlots RelTypeSlotsFunc

// RegisterRelTypeSlots installs fn as the relationship type restore. graph/lpg
// calls it once, from an init function. A second registration is a programming
// error and panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterRelTypeSlots(fn RelTypeSlotsFunc) {
	if relTypeSlots != nil {
		panic("lpgrestore: RegisterRelTypeSlots called twice")
	}
	relTypeSlots = fn
}

// RestoreEdgeRelTypeSlots applies recs, in order, to the slots of the edges out
// of src in g, with the result of one lpg.Graph.SetEdgeRelTypeAtSlotByID per
// element in the same order, and publishes them as one write. g must be an
// *lpg.Graph. It returns the number of records whose ordinal named no slot, and
// the implementation's error: a refusal wrapping lpg.ErrDirectWriteConflict
// while another transaction holds an uncommitted write on src's adjacency.
//
// A missing registration is a programming error and panics: with graph/lpg
// linked in, its init has always registered before any caller runs.
//
// Safe for concurrent use.
func RestoreEdgeRelTypeSlots(g any, src graph.NodeID, recs []EdgeSlotRelType) (missing int, err error) {
	if relTypeSlots == nil {
		panic("lpgrestore: no relationship type restore registered")
	}
	return relTypeSlots(g, src, recs)
}

// LabelSlotOutcome reports what [SetEdgeLabelSlotsIfFree] did with one
// [LabelSlot].
//
// It is an immutable value, safe for concurrent use.
type LabelSlotOutcome uint8

// The outcomes of one [LabelSlot] write.
const (
	// LabelSlotSkipped: Idx is out of range or its neighbour is not Dst; nothing
	// was written.
	LabelSlotSkipped LabelSlotOutcome = iota
	// LabelSlotWritten: the slot carried no label and now carries Value.
	LabelSlotWritten
	// LabelSlotHeld: the slot already carried Value; nothing was written.
	LabelSlotHeld
	// LabelSlotOccupied: the slot carries another label, which was kept.
	LabelSlotOccupied
)

// LabelSlot is one write of [SetEdgeLabelSlotsIfFree]: Value on the adjacency
// slot Idx of the call's source node, provided that slot's neighbour is Dst.
// Outcome is set by the call.
//
// It is a plain value that [SetEdgeLabelSlotsIfFree] writes Outcome into: a
// slice of LabelSlot belongs to the one goroutine that passes it, and is not
// safe for concurrent use during the call.
type LabelSlot struct {
	Dst     graph.NodeID
	Idx     int
	Value   uint32
	Outcome LabelSlotOutcome
}

// LabelSlotsFunc is the signature of the registered bulk label-slot write.
//
// The registered function is safe for concurrent use; see
// [SetEdgeLabelSlotsIfFree].
type LabelSlotsFunc func(adj any, src graph.NodeID, writes []LabelSlot, tx mvcc.Tx) (written int, err error)

// labelSlots holds the registered bulk label-slot write. Written once by
// [RegisterLabelSlots] during package initialisation; read-only afterwards.
var labelSlots LabelSlotsFunc

// RegisterLabelSlots installs fn as the bulk label-slot write. graph/adjlist
// calls it once, from an init function. A second registration is a programming
// error and panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterLabelSlots(fn LabelSlotsFunc) {
	if labelSlots != nil {
		panic("lpgrestore: RegisterLabelSlots called twice")
	}
	labelSlots = fn
}

// SetEdgeLabelSlotsIfFree applies writes, in order, to the label column of src
// in adj, which must be an *adjlist.AdjList, inside transaction tx. Each write
// is evaluated against the column as the earlier writes of the same call left
// it: a slot carrying no label takes Value, and a slot already carrying a label
// keeps it. The outcome of each write is stored in its Outcome field. The
// column is copied at most once and the entry is published at most once. It
// returns the number of slots written and the implementation's error: the
// adjacency's conflict refusal, as for every transactional adjacency write.
//
// A missing registration is a programming error and panics: with graph/adjlist
// linked in, its init has always registered before any caller runs.
//
// Safe for concurrent use.
func SetEdgeLabelSlotsIfFree(adj any, src graph.NodeID, writes []LabelSlot, tx mvcc.Tx) (written int, err error) {
	if labelSlots == nil {
		panic("lpgrestore: no label-slot write registered")
	}
	return labelSlots(adj, src, writes, tx)
}

// EdgeHandleProperty is one per-handle edge property assignment: Value under
// Key on the edge instance the call names. V is lpg.PropertyValue.
//
// It is a plain value: safe to copy and to read concurrently, not to mutate
// while another goroutine reads it.
type EdgeHandleProperty[V any] struct {
	Value V
	Key   string
}

// edgeHandle holds the registered per-handle restore, a
// func(g any, src, dst graph.NodeID, handle uint64, labels []string,
// props []EdgeHandleProperty[V]) error. Written once by [RegisterEdgeHandle]
// during package initialisation; read-only afterwards.
var edgeHandle any

// RegisterEdgeHandle installs fn as the per-handle restore. graph/lpg calls it
// once, from an init function. A second registration is a programming error and
// panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterEdgeHandle(fn any) {
	if edgeHandle != nil {
		panic("lpgrestore: RegisterEdgeHandle called twice")
	}
	edgeHandle = fn
}

// RestoreEdgeHandle applies labels and then props, in order, to the edge
// instance handle of the directed pair (src, dst) in g, with the result of one
// lpg.Graph.SetEdgeLabelByHandleID per label and one
// lpg.Graph.SetEdgePropertyByHandleID per property in the same order, and
// publishes them as one write. g must be an *lpg.Graph. It returns the
// implementation's error: a token longer than lpg.MaxTokenLen, refused before
// any state changes, or a refusal wrapping lpg.ErrDirectWriteConflict while
// another transaction holds an uncommitted write on the instance.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func RestoreEdgeHandle[V any](g any, src, dst graph.NodeID, handle uint64, labels []string, props []EdgeHandleProperty[V]) error {
	fn, ok := edgeHandle.(func(any, graph.NodeID, graph.NodeID, uint64, []string, []EdgeHandleProperty[V]) error)
	if !ok {
		panic(fmt.Sprintf("lpgrestore: no per-handle restore registered for value type %T", *new(V)))
	}
	return fn(g, src, dst, handle, labels, props)
}
