package paged

// contract.go — the storage-backend contract graph/lpg consumes.
//
// graph/lpg imports this package and wraps a *Graph of it; nothing in this
// package's import closure may import graph/lpg (D640). The contract types
// therefore live here, and graph/lpg re-exports each one under its historical
// name (lpg.Backend, lpg.BackendReader, lpg.Snapshot, …) as an alias.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// Backend is the storage engine behind an lpg.Graph. It serves the fallible
// graph contract and the snapshot lifecycle of the graph it backs.
//
// Implementations are safe for concurrent use by any number of goroutines.
type Backend[N comparable, W any] interface {
	graph.GraphV2[N, W]

	// BeginRead opens a read snapshot at the newest committed state and
	// registers it with the backend's reclamation horizon. The result is
	// built with [NewSnapshot] and released with EndRead.
	BeginRead() *Snapshot
	// EndRead releases a snapshot BeginRead returned; nil is ignored.
	EndRead(s *Snapshot)
	// PagedView returns the backend's read view bound to s — a value that
	// implements the Cypher paged read seam — or nil for a nil s. For a
	// snapshot its BeginRead opened it returns the same view at every call.
	PagedView(s *Snapshot) any
	// SharedMemoryBudget returns the backend's one memory budget (D17a), or
	// nil.
	SharedMemoryBudget() *memtrack.Budget
	// Close releases the backend: it stops its goroutines and closes its
	// files. It is idempotent.
	Close(ctx context.Context) error
}

// BackendRevocation is the optional capability of a [Backend] whose read
// snapshots can be revoked by its own retention budget.
//
// Implementations are safe for concurrent use.
type BackendRevocation interface {
	// MarkRevocable opts the reader of s in to revocation; it is called by
	// the snapshot's owner before s is shared.
	MarkRevocable(s *Snapshot)
	// CheckSnapshot returns an error matching mvcc.ErrSnapshotTooOld when the
	// reader of s has been revoked, and nil otherwise.
	CheckSnapshot(s *Snapshot) error
}

// BackendFrontier is the optional capability of a [Backend] whose commits
// publish on a frontier of their own: an lpg.Session waits on it for the
// session's commits.
//
// Implementations are safe for concurrent use.
type BackendFrontier interface {
	// AwaitVisible blocks until every commit at or below ts is visible to a
	// snapshot taken next, or until ctx finishes (ctx's error). A ts of zero
	// returns at once.
	AwaitVisible(ctx context.Context, ts uint64) error
}

// BackendValidation is the optional capability of a [Backend] that runs the
// schema validator installed on the lpg.Graph it backs.
//
// Implementations are safe for concurrent use.
type BackendValidation interface {
	// SetValidator installs v (nil clears it).
	SetValidator(v value.SchemaValidator)
	// Validator returns the installed validator, or nil.
	Validator() value.SchemaValidator
}

// Snapshot is a consistent read view of a backend at one instant. Obtain one
// with [Backend.BeginRead] and release it with [Backend.EndRead], exactly
// once.
//
// Safe for concurrent use by readers: it is immutable once returned.
type Snapshot struct {
	startTS uint64
	txID    uint64
	state   any
}

// NewSnapshot returns a snapshot of a storage backend: startTS is the
// instant it reads at, txID the reading transaction (0 for none) and state
// the backend's own snapshot state, returned by [Snapshot.BackendState].
func NewSnapshot(startTS, txID uint64, state any) *Snapshot {
	return &Snapshot{startTS: startTS, txID: txID, state: state}
}

// StartTS returns the instant this snapshot reads at.
func (s *Snapshot) StartTS() uint64 { return s.startTS }

// TxID returns the reading transaction's id, 0 for a read-only snapshot.
func (s *Snapshot) TxID() uint64 { return s.txID }

// BackendState returns the backend state of the snapshot, or nil (also for a
// nil s).
func (s *Snapshot) BackendState() any {
	if s == nil {
		return nil
	}
	return s.state
}

// BackendRel is one relationship read from a storage backend: its handle (the
// relationship id, which [Graph.AddEdgeH] returns on such a graph), its
// endpoints and its type name (empty for an untyped edge).
type BackendRel struct {
	Handle uint64
	Source graph.NodeID
	Target graph.NodeID
	Type   string
}

// BackendProp is one property of a relationship created through a
// [BackendWriter].
type BackendProp struct {
	Key   string
	Value value.PropertyValue
}

// BackendReader reads the labels and properties of a storage backend at one
// snapshot. Node ids are the backend's (graph.NodeID); relationships are
// addressed by handle. A missing node or relationship reads as empty (nil),
// never as an error; an error is a failed read.
//
// Implementations are safe for concurrent use when the snapshot they read is
// (a reader's view), and are driven by one goroutine when they belong to a
// write transaction.
type BackendReader[N comparable] interface {
	// NodeIDOf returns the id of the node keyed n.
	NodeIDOf(ctx context.Context, n N) (graph.NodeID, bool, error)
	// NodeLabelsOf returns the label names of node id, nil when none.
	NodeLabelsOf(ctx context.Context, id graph.NodeID) ([]string, error)
	// NodePropertiesOf returns the properties of node id, nil when none.
	NodePropertiesOf(ctx context.Context, id graph.NodeID) (map[string]value.PropertyValue, error)
	// NodePropertyOf returns property key of node id.
	NodePropertyOf(ctx context.Context, id graph.NodeID, key string) (value.PropertyValue, bool, error)
	// RelsBetween returns the relationships from src to dst, in a stable
	// traversal order.
	RelsBetween(ctx context.Context, src, dst graph.NodeID) ([]BackendRel, error)
	// RelsFrom returns the outgoing relationships of src, in a stable
	// traversal order.
	RelsFrom(ctx context.Context, src graph.NodeID) ([]BackendRel, error)
	// RelsTo returns the incoming relationships of dst, in a stable
	// traversal order.
	RelsTo(ctx context.Context, dst graph.NodeID) ([]BackendRel, error)
	// NodeExists reports whether node id exists.
	NodeExists(ctx context.Context, id graph.NodeID) (bool, error)
	// NodeKeyOf returns the user key of node id, stored or derived; ok is false
	// when it has none.
	NodeKeyOf(ctx context.Context, id graph.NodeID) (N, bool, error)
	// RelPropertiesOf returns the properties of relationship rel, nil when
	// none.
	RelPropertiesOf(ctx context.Context, rel uint64) (map[string]value.PropertyValue, error)
	// LabelsInUse returns the sorted names of the labels some node carries;
	// the result is non-nil.
	LabelsInUse(ctx context.Context) ([]string, error)
	// PropertyKeysInUse returns the sorted names of the property keys some
	// node or relationship carries; the result is non-nil.
	PropertyKeysInUse(ctx context.Context) ([]string, error)
}

// BackendWriter is one write transaction of a storage backend: its reads see
// the transaction's own writes. A failed write may leave the transaction
// unable to commit; the transaction's owner then rolls it back.
//
// The caller of several writes that are one to its own user has to know whether the
// first of them changed anything when a later one fails. An implementation can say so
// with the optional method Writes() uint64, the number of changes the transaction has
// made. For one without it, lpg takes every failed write as one that left a part.
//
// Implementations are driven by one goroutine.
type BackendWriter[N comparable, W any] interface {
	BackendReader[N]
	// MergeNode returns the id of the node keyed n, creating it when absent.
	MergeNode(ctx context.Context, n N) (graph.NodeID, error)
	// CreateNode creates the node keyed n with labels and props in one write and returns its
	// id and true. When a node has the key, it returns the id of that node and false, and
	// changes nothing. A repeated label counts once, a repeated property key keeps its last
	// value. labels and props are read during the call only.
	CreateNode(ctx context.Context, n N, labels []string, props []Property) (graph.NodeID, bool, error)
	// DeleteNode deletes node id, which must have no relationship.
	DeleteNode(ctx context.Context, id graph.NodeID) error
	// AddLabel adds label name to node id; a no-op when present.
	AddLabel(ctx context.Context, id graph.NodeID, name string) error
	// RemoveLabel removes label name from node id; a no-op when absent.
	RemoveLabel(ctx context.Context, id graph.NodeID, name string) error
	// SetNodeProperty sets property key of node id to v.
	SetNodeProperty(ctx context.Context, id graph.NodeID, key string, v value.PropertyValue) error
	// RemoveNodeProperty removes property key of node id; a no-op when absent.
	RemoveNodeProperty(ctx context.Context, id graph.NodeID, key string) error
	// CreateRel creates a relationship of relType from src to dst with weight
	// w and props, and returns its handle. props is read during the call
	// only: the caller may reuse it once CreateRel returns.
	CreateRel(ctx context.Context, src, dst graph.NodeID, w W, relType string, props []BackendProp) (uint64, error)
	// DeleteRel deletes relationship rel.
	DeleteRel(ctx context.Context, rel uint64) error
	// SetRelProperty sets property key of relationship rel to v.
	SetRelProperty(ctx context.Context, rel uint64, key string, v value.PropertyValue) error
	// RemoveRelProperty removes property key of relationship rel; a no-op
	// when absent.
	RemoveRelProperty(ctx context.Context, rel uint64, key string) error
}

// BackendTxInfo is the part of a [BackendTx] that does not depend on the key
// and weight types.
type BackendTxInfo interface {
	// StartTS returns the transaction's snapshot timestamp (0 once ended).
	StartTS() uint64
	// CreatedNodes appends the ids of the nodes the transaction created, in
	// creation order, to dst.
	CreatedNodes(dst []graph.NodeID) []graph.NodeID
	// View returns a [BackendReader] of the transaction that sees every write
	// it made ([Graph.WriterViewOf] reads through it), nil once ended.
	View() any
	// Commit makes the transaction durable and visible and returns its commit
	// timestamp (0 when it wrote nothing); it ends the transaction whatever
	// it returns.
	Commit(ctx context.Context) (uint64, error)
	// Rollback ends the transaction leaving nothing of it.
	Rollback(ctx context.Context) error
}

// BackendTx is an explicit write transaction of a storage backend, ended by
// exactly one Commit or Rollback.
//
// Implementations are driven by one goroutine.
type BackendTx[N comparable, W any] interface {
	BackendWriter[N, W]
	BackendTxInfo
}

// BackendData is the optional capability of a storage [Backend] that stores
// labels and properties and runs keyed write transactions. A Graph whose
// backend implements it routes its label, property and edge mutators, its
// batch brackets and its label and property readers to it (see this file's
// header).
//
// Implementations are safe for concurrent use by any number of goroutines.
type BackendData[N comparable, W any] interface {
	// ReadData runs fn on a reader at s: the backend's view of s when the
	// backend opened s ([Backend.BeginRead]), else the newest committed state,
	// registered for the duration of fn. s may be nil.
	ReadData(ctx context.Context, s *Snapshot, fn func(BackendReader[N]) error) error
	// WriteImplicit runs fn in one implicit transaction that commits when fn
	// returns nil and leaves nothing otherwise. fn may run more than once.
	WriteImplicit(ctx context.Context, fn func(BackendWriter[N, W]) error) error
	// BeginWrite opens an explicit transaction.
	BeginWrite(ctx context.Context) (BackendTx[N, W], error)
}
