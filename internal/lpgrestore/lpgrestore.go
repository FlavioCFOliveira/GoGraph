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
//     the streamed restore use (rmp #3135);
//   - [RestoreEdgeHandleSlots]: the per-source restore of edgehandles.bin
//     property sets onto adjacency slots (rmp #3137);
//   - [WriteEdgePropertyCompat] and [ClearEdgeSlotProperties]: the writes the
//     replay of a history written before rmp #3138 needs, called by
//     store/recovery (rmp #3138).
//   - [ReplayEdgeLabelByHandle] and [ReplayRemoveEdgeInstanceByHandle]: the
//     by-handle type write and instance removal of the WAL replay, called by
//     store/recovery. They do not refuse a handle no slot carries, as the live
//     writes do with lpg.ErrEdgeHandleNotFound, so a store whose log holds such
//     a frame replays as it did before that refusal existed (rmp #3137).
//   - [TypedAppenderOf]: the fused relationship append of the WAL replay
//     (store/recovery) and of store/txn's apply, which writes an OpAddEdgeH and
//     the OpSetEdgeLabelByHandle that follows it as one append carrying the type
//     in the new slot's label cell (rmp #3305).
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

// SlotTarget selects the slots of a pair a per-pair edge property restore
// writes. The zero value selects every slot of the pair: the v1 rule.
//
// It is a plain value: safe to copy and to read concurrently.
type SlotTarget struct {
	// MintedAbove is the largest stable handle the restored image's csr.bin
	// carries. Restoring a slot that carried no handle, the CSR apply mints a
	// fresh one above every handle of the image, so with HandlelessOnly a slot
	// whose handle exceeds MintedAbove is one that carried none when the
	// snapshot was written.
	MintedAbove uint64
	// HandlelessOnly restricts the restore to the slots that carried no stable
	// handle when the snapshot was written: handle 0, or a handle above
	// MintedAbove. It is the rule of a version-6 properties.bin, whose edge
	// records describe those slots alone (rmp #3138).
	HandlelessOnly bool
}

// restore holds the registered implementation, a
// func(g any, src graph.NodeID, props []EdgeProperty[V], target SlotTarget) error.
// Written once by [Register] during package initialisation; read-only
// afterwards.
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
// order, and publishes them as one write. g must be an *lpg.Graph. An element
// writes the slots of its pair target selects: every slot, or with
// [SlotTarget.HandlelessOnly] only those that carried no stable handle when
// the snapshot was written, the restore of a version-6 properties.bin, which
// holds edge records for those slots alone (rmp #3138). It returns the implementation's
// error: a refusal wrapping lpg.ErrDirectWriteConflict while another
// transaction holds an uncommitted write on src's adjacency.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func RestoreEdgeProperties[V any](g any, src graph.NodeID, props []EdgeProperty[V], target SlotTarget) error {
	fn, ok := restore.(func(any, graph.NodeID, []EdgeProperty[V], SlotTarget) error)
	if !ok {
		panic(fmt.Sprintf("lpgrestore: no restore registered for value type %T", *new(V)))
	}
	return fn(g, src, props, target)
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
	// LabelSlotDemoted: a column Value was written onto a slot whose cell held
	// only another INSTANCE type (rmp #3305), which one cell cannot hold beside
	// a different column label. The slot now carries Value as a plain column
	// label and Prev holds the instance-typed cell it replaced: the caller must
	// record that instance type elsewhere.
	LabelSlotDemoted
)

// LabelSlot is one write of [SetEdgeLabelSlotsIfFree]: Value on the adjacency
// slot Idx of the call's source node, provided that slot's neighbour is Dst.
// Outcome is set by the call.
//
// It is a plain value that [SetEdgeLabelSlotsIfFree] writes Outcome into: a
// slice of LabelSlot belongs to the one goroutine that passes it, and is not
// safe for concurrent use during the call.
//
// A Value with the adjlist instance bit set writes the slot's INSTANCE type
// (rmp #3305); any other Value writes its column label. Both are matched against
// the slot's cell by the rules on the adjlist implementation.
type LabelSlot struct {
	Dst     graph.NodeID
	Idx     int
	Value   uint32
	Prev    uint32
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

// EdgeHandleSlot is the property set of one edgehandles.bin record: Props on
// the slot carrying Handle among the edges from the call's source node to Dst.
// V is lpg.PropertyValue.
//
// It is a plain value: safe to copy and to read concurrently, not to mutate
// while another goroutine reads it.
//
// Labels are the record's relationship types (rmp #3305): the first is restored
// into the slot's cell when the cell can take it, the rest into the per-handle
// store. They are restored for a handle no slot carries too, as the per-record
// restore always did.
type EdgeHandleSlot[V any] struct {
	Props  []EdgeHandleProperty[V]
	Labels []string
	Dst    graph.NodeID
	Handle uint64
}

// edgeHandleSlots holds the registered per-source slot restore, a
// func(g any, src graph.NodeID, recs []EdgeHandleSlot[V], countMixed bool) (int, int, error).
// Written once by [RegisterEdgeHandleSlots] during package initialisation;
// read-only afterwards.
var edgeHandleSlots any

// RegisterEdgeHandleSlots installs fn as the per-source slot restore. graph/lpg
// calls it once, from an init function. A second registration is a programming
// error and panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterEdgeHandleSlots(fn any) {
	if edgeHandleSlots != nil {
		panic("lpgrestore: RegisterEdgeHandleSlots called twice")
	}
	edgeHandleSlots = fn
}

// RestoreEdgeHandleSlots applies recs, all of source src, to g, which must be an
// *lpg.Graph: each record REPLACES the property set of the slot its handle names
// (rmp #3137), and the whole of recs is published as one write. It returns the
// number of records whose handle named no slot of src towards their Dst; with
// countMixed, the number of pairs of src that hold both a slot a record of recs
// named and a slot none named (the mixed pairs of condition C4, rmp #3138),
// else 0; and the implementation's error: a property key longer than
// lpg.MaxTokenLen, refused before any state changes, or a refusal wrapping
// lpg.ErrDirectWriteConflict while another transaction holds an uncommitted
// write on src's adjacency.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// Safe for concurrent use.
func RestoreEdgeHandleSlots[V any](g any, src graph.NodeID, recs []EdgeHandleSlot[V], countMixed bool) (missing, mixed int, err error) {
	fn, ok := edgeHandleSlots.(func(any, graph.NodeID, []EdgeHandleSlot[V], bool) (int, int, error))
	if !ok {
		panic(fmt.Sprintf("lpgrestore: no slot restore registered for value type %T", *new(V)))
	}
	return fn(g, src, recs, countMixed)
}

// compatWrite and compatClear hold the registered compatibility writes, a
// func(g any, srcID, dstID graph.NodeID, key string, value V, del bool,
// recorded func(uint64) bool) error and a
// func(g any, srcID, dstID graph.NodeID, handle uint64) (bool, error). Written
// once by [RegisterCompat] during package initialisation; read-only afterwards.
var compatWrite, compatClear any

// RegisterCompat installs the compatibility writes. graph/lpg calls it once,
// from an init function. A second registration is a programming error and
// panics. It is not safe for concurrent use; it is meant for package
// initialisation only.
func RegisterCompat(write, clearSlot any) {
	if compatWrite != nil {
		panic("lpgrestore: RegisterCompat called twice")
	}
	compatWrite, compatClear = write, clearSlot
}

// WriteEdgePropertyCompat applies the per-pair property write (del false) or
// removal (del true) of key on the edges from srcID to dstID in g, an
// *lpg.Graph, to every slot of the pair except those whose stable handle
// recorded reports true; a slot with handle 0 is always written. It is the
// per-pair frame of the compatibility replay of a history written before rmp
// #3138 (condition C1): recorded is the record bit. It returns the
// implementation's error: a key longer than lpg.MaxTokenLen, refused before any
// state changes.
//
// A missing registration or a mismatched value type is a programming error and
// panics: with graph/lpg linked in, its init has always registered before any
// caller runs.
//
// It is meant for a single-threaded recovery on a graph nothing else can reach.
func WriteEdgePropertyCompat[V any](g any, srcID, dstID graph.NodeID, key string, value V, del bool, recorded func(handle uint64) bool) error {
	fn, ok := compatWrite.(func(any, graph.NodeID, graph.NodeID, string, V, bool, func(uint64) bool) error)
	if !ok {
		panic(fmt.Sprintf("lpgrestore: no compatibility write registered for value type %T", *new(V)))
	}
	return fn(g, srcID, dstID, key, value, del, recorded)
}

// ClearEdgeSlotProperties removes every property of the relationship handle on
// the directed pair (srcID, dstID) in g, an *lpg.Graph, leaving every slot in
// place, and reports whether a slot of srcID towards dstID carries handle.
//
// A missing registration is a programming error and panics.
//
// It is meant for a single-threaded recovery on a graph nothing else can reach.
func ClearEdgeSlotProperties(g any, srcID, dstID graph.NodeID, handle uint64) (bool, error) {
	fn, ok := compatClear.(func(any, graph.NodeID, graph.NodeID, uint64) (bool, error))
	if !ok {
		panic("lpgrestore: no compatibility clear registered")
	}
	return fn(g, srcID, dstID, handle)
}

// replayLabel and replayRemove hold the registered replay writes, a
// func(g any, srcID, dstID graph.NodeID, handle uint64, name string) error and
// a func(g any, srcID, dstID graph.NodeID, handle uint64) error. Written once by
// [RegisterReplay] during package initialisation; read-only afterwards.
var replayLabel, replayRemove func(g any, srcID, dstID graph.NodeID, handle uint64, name string) error

// RegisterReplay installs the replay writes: label records a relationship type
// by handle, remove drops a handle's types and properties (its name argument is
// unused). graph/lpg calls it once, from an init function. A second
// registration is a programming error and panics. It is not safe for
// concurrent use; it is meant for package initialisation only.
func RegisterReplay(label, remove func(g any, srcID, dstID graph.NodeID, handle uint64, name string) error) {
	if replayLabel != nil {
		panic("lpgrestore: RegisterReplay called twice")
	}
	replayLabel, replayRemove = label, remove
}

// ReplayEdgeLabelByHandle records the relationship type name for handle on the
// directed pair (srcID, dstID) in g, an *lpg.Graph, as one direct write. It is
// lpg.Graph.SetEdgeLabelByHandleID except that a handle no slot of the pair
// carries is recorded, not refused: the replay of an OpSetEdgeLabelByHandle
// frame. Handle 0 is a no-op. It returns the implementation's error: a name
// longer than lpg.MaxTokenLen, or a direct-write refusal.
//
// A missing registration is a programming error and panics.
//
// Safe for concurrent use.
func ReplayEdgeLabelByHandle(g any, srcID, dstID graph.NodeID, handle uint64, name string) error {
	if replayLabel == nil {
		panic("lpgrestore: no replay registered")
	}
	return replayLabel(g, srcID, dstID, handle, name)
}

// ReplayRemoveEdgeInstanceByHandle drops every relationship type and every
// property of handle on the directed pair (srcID, dstID) in g, an *lpg.Graph,
// as one direct write, leaving the slot in place. It is
// lpg.Graph.RemoveEdgeInstanceByHandle except that a handle no slot carries is
// not refused: its types are dropped and no property changes. It replays an
// OpRemoveEdgeInstanceByHandle frame. Handle 0 is a no-op.
//
// A missing registration is a programming error and panics.
//
// Safe for concurrent use.
func ReplayRemoveEdgeInstanceByHandle(g any, srcID, dstID graph.NodeID, handle uint64) error {
	if replayRemove == nil {
		panic("lpgrestore: no replay registered")
	}
	return replayRemove(g, srcID, dstID, handle, "")
}

// TypedAppender is the fused relationship append of the WAL replay and of
// store/txn's apply (rmp #3305): an OpAddEdgeH frame immediately followed by the
// OpSetEdgeLabelByHandle of the same relationship is applied as one append that
// carries the type in the new slot, instead of an append and a second write of
// the slot's cell.
type TypedAppender[N comparable, W any] interface {
	// AddEdgeHTyped is AddEdgeHIfAbsent(src, dst, w, handle) followed by the
	// by-handle type write of relType — the replay primitive for a graph, the
	// live write for a write view — fused when the append inserts. It reports
	// whether the append inserted.
	AddEdgeHTyped(src, dst N, w W, handle uint64, relType string) (inserted bool, err error)
}

// typedAppender holds the registered constructor of a [TypedAppender]. Written
// once by [RegisterTypedAppender] during package initialisation; read-only
// afterwards.
var typedAppender func(x any) any

// RegisterTypedAppender installs fn, which returns the [TypedAppender] of an
// *lpg.Graph or an lpg.WriteView. graph/lpg calls it once, from an init
// function; a second call panics. Not safe for concurrent use.
func RegisterTypedAppender(fn func(x any) any) {
	if typedAppender != nil {
		panic("lpgrestore: RegisterTypedAppender called twice")
	}
	typedAppender = fn
}

// TypedAppenderOf returns the [TypedAppender] of x, an *lpg.Graph[N, W] or an
// lpg.WriteView[N, W]. A missing registration or a mismatched instantiation is
// a programming error and panics. The appender has the concurrency contract of
// x.
func TypedAppenderOf[N comparable, W any](x any) TypedAppender[N, W] {
	if typedAppender == nil {
		panic("lpgrestore: no typed appender registered")
	}
	a, ok := typedAppender(x).(TypedAppender[N, W])
	if !ok {
		panic(fmt.Sprintf("lpgrestore: %T has no typed appender for this instantiation", x))
	}
	return a
}
