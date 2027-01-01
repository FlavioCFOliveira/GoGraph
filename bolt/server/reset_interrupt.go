package server

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// codeRequestInterrupted is the FAILURE code of a request whose execution was
// stopped: a cancelled context, or a RESET that jumped the queue.
const codeRequestInterrupted = "Neo.TransientError.General.RequestInterrupted"

// resetBytes is the complete PackStream encoding of a RESET request: a
// TINY_STRUCT marker with no fields (0xB0) and the RESET tag.
var resetBytes = [2]byte{0xB0, proto.TagReset}

// resetInterrupt is the RESET jump-ahead state of one connection (rmp #3718,
// ruling rmp #3709 DECISION 6632). bolt/message.adoc, "Request message RESET":
// "on arrival at the server, it jumps ahead in the message queue, stopping any
// unit of work that happens to be executing. All the queued messages
// originally in front of the RESET message will then be IGNORED until the
// RESET position is reached." Neo4j does it on the I/O thread once the
// connection is authenticated (ResetMessageHandler, AtomicSchedulingConnection
// #interrupt).
//
// Whoever reads the connection ([readTurn]) calls [resetInterrupt.observe] on every
// framed message before the message loop gets it. While the loop runs a message that is
// the reader goroutine, from [watchAfter] on; a RESET that comes earlier interrupts then. A RESET on an authenticated
// connection increments pending and, when the loop is executing a message,
// cancels the loop's work context, which every running statement and open
// transaction derives from; the RESET itself is still delivered in its place.
// While pending is positive the session answers the messages ahead of it
// without executing them ([Session.interruptedResponse]); the loop decrements
// pending when it takes each RESET that observe counted.
//
// The reader can be at most two messages ahead of the loop (one in msgCh, one
// in hand), so it sees a RESET early only when at most one message sits
// between it and the one executing — the shape drivers send (RUN, PULL, then
// RESET). A RESET further back is processed in order. A loop that reads for itself
// counts the RESETs that wait in the read buffer behind the message it has read
// ([resetsBuffered]); [resetInterrupt.observe] is not asked about those again.
//
// Ordering: the reader does pending.Add, then busy.Load, then cancel.Load;
// the loop stores cancel, then busy, then reads pending. With Go's
// sequentially consistent atomics either the loop's read sees the increment
// (the message is IGNORED) or the reader sees busy and cancels the context the
// message runs under.
//
// Concurrency: shared by the connection's reader goroutine and its message
// loop. Every field is atomic; it needs no lock.
type resetInterrupt struct {
	// cancel cancels the message loop's current work context.
	cancel atomic.Pointer[context.CancelFunc]
	// pending counts the RESETs observe counted that the loop has not yet
	// taken: at most 2, and those that one read buffer holds (see above).
	pending atomic.Int32
	// armed reports that the connection is authenticated, so RESET jumps the
	// queue. Before authentication RESET is processed in order (rmp #3713).
	armed atomic.Bool
	// busy reports that the message loop is executing a message.
	busy atomic.Bool
}

// isReset reports whether raw is a RESET request.
func isReset(raw []byte) bool {
	return len(raw) == len(resetBytes) && raw[0] == resetBytes[0] && raw[1] == resetBytes[1]
}

// setCancel installs the cancel function of the loop's current work context.
func (ri *resetInterrupt) setCancel(c context.CancelFunc) { ri.cancel.Store(&c) }

// observe inspects one framed message on the reader goroutine. For a RESET on
// an authenticated connection it counts the RESET, interrupts the running
// work, and returns true; the caller tags the message so the loop decrements
// the count when it takes it. Any other message returns false.
func (ri *resetInterrupt) observe(raw []byte) bool {
	if !isReset(raw) || !ri.armed.Load() {
		return false
	}
	ri.pending.Add(1)
	ri.stop()
	return true
}

// stop cancels the context of the message the loop is executing, if any. The
// reader goroutine calls it.
func (ri *resetInterrupt) stop() {
	if ri.busy.Load() {
		if c := ri.cancel.Load(); c != nil {
			(*c)()
		}
	}
}

// interruptedResponse answers msg while a RESET that jumped the queue is
// pending, and reports whether it did. The specification's INTERRUPTED state
// (bolt/server-state.adoc, appendix/version-5.adoc) answers RUN, PULL,
// DISCARD, BEGIN, COMMIT and ROLLBACK with IGNORED; ROUTE and TELEMETRY are
// ignored likewise (Neo4j: isIgnoredWhenFailed true). HELLO, LOGON and LOGOFF
// are protocol errors, as in Neo4j (isIgnoredWhenFailed false): FAILURE, then
// the connection closes. RESET and GOODBYE are dispatched as usual.
func (s *Session) interruptedResponse(msg any) ([]any, bool) {
	switch msg.(type) {
	case *proto.Run, *proto.Pull, *proto.Discard, *proto.Begin,
		*proto.Commit, *proto.Rollback, *proto.Route, *proto.Telemetry:
		return []any{&proto.Ignored{}}, true
	case *proto.Hello, *proto.Logon, *proto.Logoff:
		s.enterFailed()
		s.state = StateDefunct
		return []any{s.failure(&proto.Failure{
			Code:    "Neo.ClientError.Request.Invalid",
			Message: fmt.Sprintf("illegal message %T while a RESET is pending", msg),
		})}, true
	default:
		return nil, false
	}
}

// syncInterruptArm publishes the authentication state to the reader goroutine:
// RESET jumps the queue only on an authenticated connection. It runs after
// every dispatched message, and stores only on a change.
func (s *Session) syncInterruptArm() {
	if s.interrupt.armed.Load() != s.authenticated {
		s.interrupt.armed.Store(s.authenticated)
	}
}

// interruptedRun returns the cancellation a RUN's Result carries when a RESET
// that jumped the queue interrupted the statement, and nil otherwise. The
// engine reports an error raised mid-pipeline through the Result, for the PULL
// to deliver (Tx.Run, cypher's materialised writes); while a RESET is pending
// that PULL is IGNORED, so the interruption is reported at RUN instead.
func (s *Session) interruptedRun(result *cypher.Result) error {
	if s.interrupt.pending.Load() == 0 {
		return nil
	}
	if err := result.Err(); err != nil && errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// errFailure builds the FAILURE for an error a statement, a stream, or a
// COMMIT returned. A cancellation caused by a RESET that jumped the queue is
// reported as RequestInterrupted (rmp #3709 DECISION 6632); [FailureCode]
// alone would report Transaction.Terminated, the code of an operator
// termination. An error that leaves writes behind keeps the code that no driver
// repeats (rmp #4147).
func (s *Session) errFailure(err error) *proto.Failure {
	if s.interrupt.pending.Load() > 0 && errors.Is(err, context.Canceled) && !mayBeStored(err) {
		return s.failure(&proto.Failure{Code: codeRequestInterrupted, Message: "the request was interrupted by a RESET"})
	}
	return s.failure(&proto.Failure{Code: FailureCode(err), Message: s.sanitiseErr(err)})
}
