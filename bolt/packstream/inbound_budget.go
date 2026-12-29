package packstream

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// A [Decoder] draws from a shared [InboundBudget] in steps, not once for each
// collection, so that a message costs a handful of updates of the shared atomic.
// The first step is minReserveChunk, and each later one takes as much again as the
// decoder holds, up to inboundReserveChunk. What is reserved and not used is thus
// at most minReserveChunk or half of what is held: a message of a few bytes does
// not refuse another connection's by holding 1 MiB for a moment (rmp #4115).
const (
	minReserveChunk     = 4 << 10 // 4 KiB
	inboundReserveChunk = 1 << 20 // 1 MiB
)

// ErrInboundBudgetExceeded is returned by the decoder when a message's
// decoded-collection charge would push the engine-wide inbound-decode memory
// total past its ceiling. It is a TRANSIENT backpressure signal, not a
// malformed-message fault: a server should reject the message with a retryable
// status and keep the connection alive.
//
// Every refusal of a message is an [*InboundRefusal], which says what the message needs: more than
// [InboundBudget.MaxHeld] never fits, and is not transient.
var ErrInboundBudgetExceeded = errors.New("packstream: inbound decode memory budget exceeded")

// InboundRefusal is the error of a message the budget had no room for. It matches
// [ErrInboundBudgetExceeded].
type InboundRefusal struct {
	// Need is the least number of bytes that the message has to hold at one moment, as far as it was
	// read. It leaves out what else its connection holds.
	Need int64
}

// Error implements error.
func (e *InboundRefusal) Error() string {
	return fmt.Sprintf("%v: the message needs at least %d bytes", ErrInboundBudgetExceeded, e.Need)
}

// Unwrap returns [ErrInboundBudgetExceeded].
func (e *InboundRefusal) Unwrap() error { return ErrInboundBudgetExceeded }

// InboundBudget is an engine-wide (per-Server) ceiling on the total decoded-
// collection memory in flight across every connection's decoder at once.
//
// The per-message decoded-collection budget (maxDecodedCollectionBytes) bounds
// a SINGLE message; without an aggregate bound, that per-message cap times the
// connection limit is unbounded and pre-authentication-reachable — a
// memory-exhaustion denial of service (CWE-770). One InboundBudget is shared by
// every decoder a Server drives, so a flood of concurrent large messages is
// bounded in aggregate: once the pool is drawn down, further charges fail fast
// with [ErrInboundBudgetExceeded] (backpressure) instead of allocating.
//
// It mirrors the engine-wide result-memory ceiling
// (cypher.EngineOptions.GlobalMaxResultBytes) on the inbound-decode side. A nil
// *InboundBudget, or one with limit <= 0, disables the ceiling (unlimited).
//
// Each connection draws on it through the view that [InboundBudget.ForConnection]
// returns: the more a connection holds, the more it leaves to the others.
//
// InboundBudget is safe for concurrent use: limit and pool are immutable after
// construction, remaining and held are atomic.
type InboundBudget struct {
	limit     int64          // total pool bytes; <= 0 disables the ceiling
	remaining atomic.Int64   // bytes currently available in the shared pool; unused in a view
	pool      *InboundBudget // the budget a view draws on; nil in the budget itself
	held      atomic.Int64   // bytes the connection of a view holds
	share     int64          // bytes a view may hold whatever the others hold
}

// Clients decide how long they hold a message they do not finish, or a result they do not
// read, and 40 of them can hold the default pool. The requests of all others would then be
// refused (rmp #4130). So what a connection takes must leave a part of the pool alone, which
// grows with what the connection holds:
//
//   - 1/sharedFraction of the pool belongs to the shares of the connections, one equal part for
//     each. What a connection holds within its share needs no room beside it, so every
//     connection has its share at any time;
//   - beyond its share a connection leaves that part alone, and beside it stepFactor times what
//     it holds, up to 1/stepFraction of the pool.
//
// Large messages thus have 5/8 of the pool together, and a smaller one still finds room where a
// larger one is refused. All that a connection holds counts alike, as the memory it takes: a row
// of a batch has a few bytes on the wire and close to 1 KiB decoded.
const (
	sharedFraction = 8
	stepFactor     = 16
	stepFraction   = 4
)

// ForConnection returns the view of b for one of at most connections connections, to be used in
// place of b for everything that connection holds. It can always hold 1/(8*connections) of the
// pool. A disabled budget is its own view.
func (b *InboundBudget) ForConnection(connections int) *InboundBudget {
	if !b.enabled() {
		return b
	}
	return &InboundBudget{limit: b.limit, pool: b, share: b.limit / sharedFraction / int64(max(connections, 1))}
}

// leave returns how much of the pool a connection that holds held bytes leaves to the others.
func (b *InboundBudget) leave(held int64) int64 {
	if held <= b.share {
		return 0
	}
	step := b.limit / stepFraction
	return b.limit/sharedFraction + stepFactor*min(held, step/stepFactor)
}

// MaxHeld returns the most that one connection can hold when no other holds anything: 5/8 of the
// pool. A disabled budget has no bound.
//
// Safe for concurrent use.
func (b *InboundBudget) MaxHeld() int64 {
	if !b.enabled() {
		return math.MaxInt64
	}
	return b.limit - b.leave(b.limit)
}

// Utilisation gauges of an enabled budget (rmp #2201), in bytes: in_use is
// limit − remaining after the reservation or release that published it, and
// capacity is the ceiling, published once when the budget is constructed (it
// never changes, and publishing it per operation doubled the measured cost of a
// reserve/release pair). A disabled budget publishes nothing. Process-wide: with
// several Servers in one process the most recent writer's values are shown.
const (
	metricInboundInUse    = "bolt.packstream.inbound_budget.in_use"
	metricInboundCapacity = "bolt.packstream.inbound_budget.capacity"
)

// publish records the budget's in-use bytes from the pool level an operation
// just produced.
func (b *InboundBudget) publish(remaining int64) {
	metrics.SetGauge(metricInboundInUse, float64(b.limit-remaining))
}

// NewInboundBudget returns a budget with the given ceiling in bytes. A value
// <= 0 disables the ceiling (the returned budget is a permanent no-op).
func NewInboundBudget(limit int64) *InboundBudget {
	b := &InboundBudget{limit: limit}
	if limit > 0 {
		b.remaining.Store(limit)
		metrics.SetGauge(metricInboundCapacity, float64(limit))
		b.publish(limit)
	}
	return b
}

// enabled reports whether the budget imposes a ceiling.
func (b *InboundBudget) enabled() bool { return b != nil && b.limit > 0 }

// tryReserve atomically removes n bytes from the pool, returning true on
// success. It never blocks: an insufficient pool returns false (fail-fast
// backpressure). A disabled budget always succeeds without touching state.
func (b *InboundBudget) tryReserve(n int64) bool {
	switch {
	case !b.enabled() || n <= 0:
		return true
	case b.pool == nil:
		return b.take(n, 0)
	}
	taken := false
	defer func() {
		if !taken { // refused, or the metrics backend of the host panicked
			b.held.Add(-n)
		}
	}()
	taken = b.pool.take(n, b.leave(b.held.Add(n)))
	return taken
}

// take removes n bytes from the pool unless fewer than leave would remain.
func (b *InboundBudget) take(n, leave int64) bool {
	for {
		cur := b.remaining.Load()
		if cur-n < leave {
			return false
		}
		if b.remaining.CompareAndSwap(cur, cur-n) {
			b.publishReserved(n, cur-n)
			return true
		}
	}
}

// publishReserved publishes the level after a reservation of n bytes. When the
// metrics backend of the host panics, the caller never learns that it holds them,
// so they are given back.
func (b *InboundBudget) publishReserved(n, remaining int64) {
	published := false
	defer func() {
		if !published {
			b.remaining.Add(n)
		}
	}()
	b.publish(remaining)
	published = true
}

// release returns n bytes to the pool. A disabled budget is a no-op.
func (b *InboundBudget) release(n int64) {
	if !b.enabled() || n <= 0 {
		return
	}
	if b.pool != nil {
		b.held.Add(-n)
		b = b.pool
	}
	b.publish(b.remaining.Add(n))
}

// Enabled reports whether the budget imposes a ceiling. A nil *InboundBudget, or
// one constructed with limit <= 0, is disabled and reports false.
//
// It is the exported form of the internal enabled check, so a framing-layer
// charger outside this package (the Bolt message-reassembly reader,
// [github.com/FlavioCFOliveira/GoGraph/bolt/proto.ChunkedReader]) can skip all
// accounting — and its per-charge atomic — when the operator has not opted into
// an inbound-memory ceiling. The default configuration therefore pays nothing.
//
// Safe for concurrent use.
func (b *InboundBudget) Enabled() bool { return b.enabled() }

// TryReserve atomically removes n bytes from the shared pool, returning true on
// success and false when the pool cannot satisfy the charge (fail-fast
// backpressure, no side effect on failure). It never blocks.
//
// It is the exported entry point through which the Bolt message-reassembly
// buffer charges its transient bytes against the SAME engine-wide ceiling as the
// decoder, so aggregate inbound memory (reassembly + decode) is bounded
// centrally rather than only implicitly by MaxConnections × MaxMessageBytes.
// Pair every successful reservation with a matching [InboundBudget.Release]. A
// disabled budget always succeeds without touching state.
//
// Safe for concurrent use.
func (b *InboundBudget) TryReserve(n int64) bool { return b.tryReserve(n) }

// Release returns n bytes previously taken with [InboundBudget.TryReserve] to
// the shared pool, also when it panics in the metrics backend of the host. It is the symmetric counterpart of TryReserve: a
// reassembly-buffer charger releases exactly what it reserved once the message
// is assembled (or its read aborts). A disabled budget is a no-op.
//
// Safe for concurrent use.
func (b *InboundBudget) Release(n int64) { b.release(n) }
