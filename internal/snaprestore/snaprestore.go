// Package snaprestore carries the record sinks of the previous engine's
// snapshot decoder (store/snapshot) to its one consumer, the offline
// migration (internal/migrate, through internal/snapstream), without making
// them part of the module's public API.
//
// # Responsibility and boundaries
//
// It owns the two sink contracts ([PropertySink], [EdgeHandleSink]), the
// record type they carry ([EdgeHandleProperty]) and the open-failure marker
// [ErrOpen]. It decodes nothing and writes no graph: store/snapshot decodes
// the components and calls the sinks; internal/migrate implements them.
//
// # Concurrency
//
// The package holds no state. A sink is used by one goroutine; the interfaces
// promise no safety for concurrent use.
package snaprestore

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// ErrOpen marks a failure to open a snapshot component a stream reads (rmp
// #3143 F5). store/snapshot wraps the open error in it; the underlying error
// stays in the chain (for example fs.ErrNotExist for a missing file).
var ErrOpen = errors.New("snaprestore: open snapshot component")

// PropertySink receives the decoded records of properties.bin in file order.
// Flush is called once after the last record.
//
// Implementations are used by one goroutine; the interface promises no safety
// for concurrent use.
type PropertySink interface {
	// NodeProperty receives v under key for the node id. The error stops the
	// stream.
	NodeProperty(id graph.NodeID, key string, v value.PropertyValue) error
	// EdgeProperty receives v under key for the directed edge (src, dst).
	EdgeProperty(src, dst graph.NodeID, key string, v value.PropertyValue)
	// Flush handles whatever the sink still buffers.
	Flush()
}

// EdgeHandleProperty is one property of an edgehandles.bin record: its key
// and its decoded value.
//
// It is a plain value: safe to copy and to read concurrently, not to mutate
// while another goroutine reads it.
type EdgeHandleProperty struct {
	Value value.PropertyValue
	Key   string
}

// EdgeHandleSink receives the decoded records of edgehandles.bin in file
// order. labels and props are valid only for the duration of the call.
//
// Implementations are used by one goroutine; the interface promises no safety
// for concurrent use.
type EdgeHandleSink interface {
	// EdgeHandle receives one record. The error stops the stream.
	EdgeHandle(src, dst graph.NodeID, handle uint64, labels []string, props []EdgeHandleProperty) error
	// Flush handles whatever the sink still buffers. It is called once after
	// the last record.
	Flush() error
}
