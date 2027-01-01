package server

import (
	"reflect"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// SetClockForTest overrides the server's wall-clock source (used by the
// explicit-transaction timeout reaper) so a test can drive a session timeout by
// virtual time deterministically. It must be called before Serve starts
// accepting connections, since each session captures the clock at construction.
//
// It is retained for the in-package tests that already call it. Callers OUTSIDE
// this package use [Server.SetClock], the module-internal seam, because an
// identifier declared in a _test.go file exists only in this package's own test
// binary — which is why the DST harness could not use this one however its godoc
// once described it (rmp #2482).
func (s *Server) SetClockForTest(clk clock.Clock) { s.setClock(clk) }

// SetHandshakeTimeoutForTest overrides the package-level handshake deadline and
// returns a function that restores the previous value. It exists solely so the
// external (package server_test) Slowloris regression can drive the
// unauthenticated-handshake reclaim path quickly and deterministically without
// growing the Options struct with a configurable handshake field. Production
// code never mutates handshakeTimeout; only tests do, through this seam.
func SetHandshakeTimeoutForTest(d time.Duration) (restore func()) {
	prev := handshakeTimeout.Load()
	handshakeTimeout.Store(int64(d))
	return func() { handshakeTimeout.Store(prev) }
}

// SetReaderPanicHookForTest installs a hook invoked once at the top of each
// per-connection reader-goroutine read iteration, and returns a function that
// clears it. It exists solely so the reader-panic-boundary regression (#1491)
// can drive a recoverable panic onto the reader goroutine — a panic that is not
// reachable from adversarial bytes today (the read/framing path is panic-free),
// so there is no production seam for it. Production code never reads a non-nil
// value here; only tests install one, through this function.
func SetReaderPanicHookForTest(h func()) (restore func()) {
	prev := readerPanicHookForTest
	readerPanicHookForTest = h
	return func() { readerPanicHookForTest = prev }
}

// The bounds of readTurn: a message that runs for WatchAfterForTest may lose the turn to the
// reader, which then delivers LongMessagesForTest messages before the loop takes it back. On
// a new connection it delivers CalmMessagesForTest.
const (
	WatchAfterForTest   = watchAfter
	LongMessagesForTest = longMessages
	CalmMessagesForTest = calmMessages
)

// SetDrainTimeoutForTest shortens the time a stopping server gives its
// connections to end. It must be called before Serve.
func (s *Server) SetDrainTimeoutForTest(d time.Duration) { s.drainTimeout = d }

// InboundFreeForTest reports whether the whole inbound budget of limit bytes is
// available, so a test can prove that nothing kept a charge.
func (s *Server) InboundFreeForTest(limit int64) bool { return s.InboundRemainingForTest() == limit }

// InboundRemainingForTest returns how much of the inbound budget is available.
func (s *Server) InboundRemainingForTest() int64 {
	// Read, not reserved for a moment: a message that arrives in that moment is refused.
	remaining := reflect.ValueOf(s.inbound).Elem().FieldByName("remaining")
	return (*atomic.Int64)(remaining.Addr().UnsafePointer()).Load()
}
