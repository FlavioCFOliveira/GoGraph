package server

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// inbound.go — what the parameters of a statement hold of the inbound budget
// ([Options.MaxInboundDecodeBytes]) after their message was decoded (rmp #4051).
// The engine keeps them, converted, for as long as the result is open, and a
// client decides how long that is.

// The FAILURE of a message or a statement the inbound budget has no room for now. It
// is transient: a driver retries it.
const (
	codeInboundMemory    = "Neo.TransientError.General.OutOfMemoryError"
	inboundMemoryMessage = "server inbound decode memory limit reached; retry later"
)

// inboundFailure is the FAILURE of a message, or of the parameters of a statement, that budget
// refused and that needs need bytes: transient when it can pass once others give memory back, and an
// error of the client, which no driver repeats, when not even an empty pool has room for it.
func inboundFailure(budget *packstream.InboundBudget, need int64) *proto.Failure {
	if most := budget.MaxHeld(); need > most {
		return &proto.Failure{
			Code: "Neo.ClientError.Request.Invalid",
			Message: fmt.Sprintf("message too large for the inbound memory of the server: it needs at least %d bytes, and one connection can hold %d (MaxInboundDecodeBytes)",
				need, most),
		}
	}
	return &proto.Failure{Code: codeInboundMemory, Message: inboundMemoryMessage}
}

// Upper bounds of what a decoded value occupies, on 64-bit. They follow the
// charges of the PackStream decoder, which TestDecoder_ChargeUpperBoundsGoAllocation
// holds against the Go allocator.
const (
	paramSlotBytes  = 48  // an element of a list or field of a structure, boxed
	paramListBytes  = 32  // the list or structure itself
	paramEntryBytes = 112 // an entry of a map
	paramMapBytes   = 512 // the map itself
)

// setInboundBudget makes the session charge the parameters of its open results to
// b. A nil b charges nothing.
func (s *Session) setInboundBudget(b *packstream.InboundBudget) { s.inbound = b }

// runCharge returns what m holds of the inbound budget while its result is open:
// 0 when that is less than minInboundCharge.
func runCharge(m *proto.Run) int64 {
	n := int64(len(m.Query))
	if len(m.Parameters) > 0 {
		n += paramBytes(m.Parameters)
	}
	if n < minInboundCharge {
		return 0
	}
	return n
}

// paramBytes returns an upper bound of the memory v occupies beyond the slot that
// holds it. The decoder bounds the nesting of v, and with it the recursion.
func paramBytes(v packstream.Value) int64 {
	switch v := v.(type) {
	case string:
		return int64(len(v))
	case []byte:
		return int64(len(v))
	case []packstream.Value:
		n := paramListBytes + paramSlotBytes*int64(len(v))
		for _, e := range v {
			n += paramBytes(e)
		}
		return n
	case packstream.Struct:
		return paramBytes(v.Fields)
	case map[string]packstream.Value:
		n := paramMapBytes + paramEntryBytes*int64(len(v))
		for k, e := range v {
			n += int64(len(k)) + paramBytes(e)
		}
		return n
	default:
		return 0
	}
}
