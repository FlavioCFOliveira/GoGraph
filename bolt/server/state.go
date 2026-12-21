// Package server implements the Bolt v5 TCP server for the GoGraph Cypher
// engine. It handles connection acceptance, Bolt protocol negotiation, session
// lifecycle, and authentication.
//
// # Concurrency
//
// Server is safe for concurrent use by multiple goroutines. Session and State
// are NOT safe for concurrent use; each connection owns exactly one Session.
package server

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// State represents the Bolt v5 per-connection protocol state machine state.
type State uint8

const (
	// StateConnected is the initial state: TCP connection established, no
	// protocol negotiation has occurred yet.
	StateConnected State = iota

	// StateNegotiation is reached after version negotiation; the server awaits
	// the client's HELLO message.
	StateNegotiation

	// StateAuthentication is the pre-LOGON state reached after a successful
	// credential-less HELLO on Bolt >= 5.1. Bolt 5.1 split authentication out of
	// HELLO into a dedicated LOGON message, so a 5.1+ client sends a HELLO
	// carrying only driver metadata and then a LOGON carrying the credentials.
	// In this state the connection is not yet authenticated; only LOGON, RESET,
	// and GOODBYE are legal, and a successful LOGON transitions to StateReady.
	// A successful LOGOFF from StateReady also enters it (Bolt 5.1 server-state
	// specification, §"Server state AUTHENTICATION", rmp #3188). On Bolt <= 5.0
	// (and the white-box tests, which run at the zero-value version) HELLO
	// authenticates inline and goes straight to StateReady, so only LOGOFF
	// enters this state there. (task #1470)
	StateAuthentication

	// StateReady is the idle state after a successful HELLO or after a result
	// set has been fully consumed, committed, or rolled back.
	StateReady

	// StateStreaming is active when a query has been run (auto-commit) and
	// records are available to pull.
	StateStreaming

	// StateTxReady is reached after BEGIN; the server awaits RUN, COMMIT, or
	// ROLLBACK within an explicit transaction.
	StateTxReady

	// StateTxStreaming is active while at least one result stream of an
	// explicit transaction is open. A RUN here opens a further stream and stays
	// in StateTxStreaming (bolt/server-state.adoc §TX_STREAMING, rmp #3716);
	// the connection returns to StateTxReady once every stream is finished.
	StateTxStreaming

	// StateFailed is entered when a legal request fails; the server ignores
	// further requests until RESET is received. A request illegal in the
	// current state is a protocol error and enters StateDefunct instead.
	StateFailed

	// StateDefunct is the terminal state: the connection is closed and no
	// further messages are processed.
	StateDefunct
)

// String returns the name of the state for logging and diagnostics.
func (s State) String() string {
	switch s {
	case StateConnected:
		return "CONNECTED"
	case StateNegotiation:
		return "NEGOTIATION"
	case StateAuthentication:
		return "AUTHENTICATION"
	case StateReady:
		return "READY"
	case StateStreaming:
		return "STREAMING"
	case StateTxReady:
		return "TX_READY"
	case StateTxStreaming:
		return "TX_STREAMING"
	case StateFailed:
		return "FAILED"
	case StateDefunct:
		return "DEFUNCT"
	default:
		return "UNKNOWN"
	}
}

// ErrInvalidTransition is returned by Transition when the given message type
// is not permitted in the current state.
var ErrInvalidTransition = errors.New("bolt: invalid state transition")

// Transition computes the next state given the current state, the incoming
// message, and whether the operation succeeded.
//
// msg must be one of the pointer types from the proto package (e.g. *proto.Run,
// *proto.Pull, etc.). success indicates whether the server-side operation
// succeeded; on failure the next state is StateFailed (unless the transition
// itself is illegal).
//
// Returns (StateDefunct, ErrInvalidTransition) for a state/message combination
// the state table does not define. Such a request is a protocol error:
// bolt/message.adoc, §"Protocol errors", says "Protocol errors are fatal and
// should immediately transition the server state to DEFUNCT, closing any open
// connections". The session answers it with FAILURE
// Neo.ClientError.Request.Invalid, rolls back any open transaction, drains any
// cursor, and closes the connection (see [Session.failTransition]); Neo4j does
// the same (IllegalTransitionException is ConnectionTerminating). FAILED, which
// RESET recovers, is reserved for a legal request that fails on its own terms
// (rmp #3709 DECISION 6626, rmp #3717).
//
// A failed legal request enters StateFailed also when it was refused because a
// bounded resource is momentarily full: [Session.handleBegin]'s
// open-transaction-quota refusal enters StateFailed (rmp #3187, superseding the
// READY of rmp #2561), so a RUN a driver
// pipelined behind the refused BEGIN is IGNORED instead of executing in
// autocommit. Its FAILURE keeps a TRANSIENT code, so the driver still retries,
// after a RESET.
//
// Bolt v5 state machine has O(states×messages) branches; splitting it would obscure the protocol spec.
func Transition(current State, msg any, success bool) (State, error) {
	// GOODBYE and RESET are universal transitions from any non-DEFUNCT state.
	switch msg.(type) {
	case *proto.Goodbye:
		if current == StateDefunct {
			return StateDefunct, ErrInvalidTransition
		}
		return StateDefunct, nil
	case *proto.Reset:
		if current == StateDefunct {
			return StateDefunct, ErrInvalidTransition
		}
		if !success {
			return StateFailed, nil
		}
		// RESET before the connection has reached READY — the pre-HELLO states
		// (CONNECTED/NEGOTIATION) and, on Bolt >= 5.1, the pre-LOGON
		// StateAuthentication — is illegal: bolt/message.adoc, "Request message
		// RESET", requires "a FAILURE followed by immediate closure of the
		// connection", so the next state is DEFUNCT. [Session.handleReset]
		// applies it; this keeps the transport state machine itself from minting
		// READY out of the pre-authentication phase. (tasks #1345, #3713)
		if current == StateConnected || current == StateNegotiation || current == StateAuthentication {
			return StateDefunct, ErrInvalidTransition
		}
		return StateReady, nil
	}

	switch current {
	case StateConnected:
		// No application-level messages are valid in CONNECTED; negotiation is
		// handled at the transport layer before any proto message is decoded.
		return StateDefunct, ErrInvalidTransition

	case StateNegotiation:
		switch msg.(type) {
		case *proto.Hello:
			if !success {
				return StateFailed, nil
			}
			// HELLO on Bolt <= 5.0 authenticates inline and goes straight to
			// READY. On Bolt >= 5.1 the version-aware [HelloTransition] routes a
			// successful credential-less HELLO into StateAuthentication instead,
			// and the session does not call this path for that case. This branch
			// therefore preserves the <= 5.0 behaviour. (task #1470)
			return StateReady, nil
		default:
			return StateDefunct, ErrInvalidTransition
		}

	case StateAuthentication:
		// Pre-LOGON state: only LOGON, RESET, and GOODBYE are legal (RESET and
		// GOODBYE are handled at the top of this function). A successful LOGON
		// authenticates and advances to READY. LOGOFF is legal only in READY
		// (Bolt 5.1 message specification, §"Request message LOGOFF"), so it is an
		// illegal transition here, as are RUN/BEGIN/ROUTE/PULL, reinforcing the
		// session-layer [Session.authenticated] gates. (tasks #1470, #3188)
		switch msg.(type) {
		case *proto.Logon:
			if !success {
				return StateFailed, nil
			}
			return StateReady, nil
		default:
			return StateDefunct, ErrInvalidTransition
		}

	case StateReady:
		switch msg.(type) {
		case *proto.Run:
			if !success {
				return StateFailed, nil
			}
			return StateStreaming, nil
		case *proto.Begin:
			if !success {
				return StateFailed, nil
			}
			return StateTxReady, nil
		// LOGOFF logs the user off and awaits a new LOGON: READY → AUTHENTICATION
		// (Bolt 5.1 server-state specification, §"Server state READY", rmp #3188).
		// LOGON is legal only in AUTHENTICATION, so re-authentication is
		// LOGOFF followed by LOGON.
		case *proto.Logoff:
			if !success {
				return StateFailed, nil
			}
			return StateAuthentication, nil
		// TELEMETRY (Bolt 5.4+) causes no transition (bolt/server-state.adoc,
		// §"Server state READY"); the caller gates the version.
		case *proto.Telemetry:
			if !success {
				return StateFailed, nil
			}
			return StateReady, nil
		default:
			return StateDefunct, ErrInvalidTransition
		}

	case StateStreaming:
		switch msg.(type) {
		case *proto.Pull:
			if !success {
				return StateFailed, nil
			}
			// The caller sets success=false when there is more data; we use
			// the metadata has_more flag instead. By convention, success=true
			// here means the stream is exhausted and we return to READY.
			// This function does not inspect the result cursor directly; it
			// relies on the caller passing hasMore information via the
			// dedicated HasMoreTransition helper.
			return StateReady, nil
		case *proto.Discard:
			if !success {
				return StateFailed, nil
			}
			return StateReady, nil
		default:
			return StateDefunct, ErrInvalidTransition
		}

	case StateTxReady:
		switch msg.(type) {
		case *proto.Run:
			if !success {
				return StateFailed, nil
			}
			return StateTxStreaming, nil
		case *proto.Commit:
			if !success {
				return StateFailed, nil
			}
			return StateReady, nil
		case *proto.Rollback:
			if !success {
				return StateFailed, nil
			}
			return StateReady, nil
		default:
			return StateDefunct, ErrInvalidTransition
		}

	case StateTxStreaming:
		switch msg.(type) {
		// RUN opens a further stream of the transaction: TX_STREAMING to
		// TX_STREAMING (bolt/server-state.adoc §TX_STREAMING; Neo4j's
		// IN_TRANSACTION state runs it and stays; rmp #3709 DECISION 6625).
		case *proto.Run:
			if !success {
				return StateFailed, nil
			}
			return StateTxStreaming, nil
		case *proto.Pull:
			if !success {
				return StateFailed, nil
			}
			return StateTxReady, nil
		case *proto.Discard:
			if !success {
				return StateFailed, nil
			}
			return StateTxReady, nil
		default:
			return StateDefunct, ErrInvalidTransition
		}

	case StateFailed:
		// Only RESET escapes FAILED; handled at the top of this function. The
		// session answers the request-phase messages IGNORED before reaching
		// here; whatever remains (HELLO, LOGON) is a protocol error.
		return StateDefunct, ErrInvalidTransition

	case StateDefunct:
		return StateDefunct, ErrInvalidTransition

	default:
		return StateDefunct, ErrInvalidTransition
	}
}

// boltTelemetryVersion is the lowest Bolt version that defines the TELEMETRY
// message (bolt/message.adoc, "Request message TELEMETRY").
var boltTelemetryVersion = proto.Version{Major: 5, Minor: 4}

// telemetrySupported reports whether the negotiated Bolt version v defines
// TELEMETRY (Bolt >= 5.4). On an earlier version the message is unknown.
func telemetrySupported(v proto.Version) bool {
	if v.Major != boltTelemetryVersion.Major {
		return v.Major > boltTelemetryVersion.Major
	}
	return v.Minor >= boltTelemetryVersion.Minor
}

// boltAuthDeferredVersion is the lowest Bolt version that defers authentication
// from HELLO to a dedicated LOGON message. Bolt 5.1 introduced the split
// HELLO/LOGON authentication flow; every 5.1+ driver (including neo4j-go-driver
// v5) sends a credential-less HELLO followed by a credential-bearing LOGON.
var boltAuthDeferredVersion = proto.Version{Major: 5, Minor: 1}

// authDeferredToLogon reports whether the negotiated Bolt version v defers
// authentication from HELLO to LOGON (Bolt >= 5.1). The zero-value Version
// (Major 0, Minor 0) used by the white-box session tests is below the
// threshold, so those tests keep the inline-HELLO authentication path. (task #1470)
func authDeferredToLogon(v proto.Version) bool {
	if v.Major != boltAuthDeferredVersion.Major {
		return v.Major > boltAuthDeferredVersion.Major
	}
	return v.Minor >= boltAuthDeferredVersion.Minor
}

// HelloTransition computes the next state for a successful HELLO given the
// negotiated Bolt version. It is the version-aware variant of the
// NEGOTIATION→HELLO branch of [Transition]:
//
//   - Bolt <= 5.0 (and the zero-value version used by direct white-box tests):
//     HELLO authenticates inline and advances straight to StateReady.
//   - Bolt >= 5.1: HELLO is credential-less by spec, so a successful HELLO
//     advances to the pre-LOGON StateAuthentication, from which a successful
//     LOGON reaches StateReady.
//
// It is only valid in StateNegotiation; any other current state, or a failed
// HELLO, is delegated to [Transition], which returns StateFailed for a failed
// HELLO and (StateDefunct, ErrInvalidTransition) for an illegal current state.
// (task #1470)
func HelloTransition(current State, ver proto.Version, success bool) (State, error) {
	if current != StateNegotiation || !success {
		return Transition(current, &proto.Hello{}, success)
	}
	if authDeferredToLogon(ver) {
		return StateAuthentication, nil
	}
	return StateReady, nil
}

// StreamingTransition is a variant of Transition for PULL in STREAMING or
// TX_STREAMING states when there are more records to deliver (has_more=true).
// In that case the connection remains in the same streaming state instead of
// returning to READY/TX_READY. It considers one stream: the session keeps
// TX_STREAMING while another stream of the transaction is open. Any other
// current state returns
// (StateDefunct, ErrInvalidTransition), as [Transition] does for a protocol
// error.
func StreamingTransition(current State, hasMore bool) (State, error) {
	switch current {
	case StateStreaming:
		if hasMore {
			return StateStreaming, nil
		}
		return StateReady, nil
	case StateTxStreaming:
		if hasMore {
			return StateTxStreaming, nil
		}
		return StateTxReady, nil
	default:
		return StateDefunct, ErrInvalidTransition
	}
}
