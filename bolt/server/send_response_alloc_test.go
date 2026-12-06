package server

// send_response_alloc_test.go — sendResponse allocates nothing per message in
// steady state, for a non-scalar RECORD and for a SUCCESS (rmp #3174).
//
// The two allocations it removed were invisible in the code: the
// []packstream.Value->any box in encodeRecordFast's baseline branch (heap-bound
// only because packstream.Encoder.writeValue leaked its parameter through
// fmt's %T), and the 2-byte chunk header in proto.ChunkedWriter.WriteMessage
// (moved to heap by bufio.Writer.Write). Either regresses silently, so this
// test counts them.

import (
	"io"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	proto "github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// TestSendResponse_SteadyStateAllocatesNothing does NOT call t.Parallel:
// testing.AllocsPerRun panics in a parallel test.
func TestSendResponse_SteadyStateAllocatesNothing(t *testing.T) {
	cw := proto.NewChunkedWriter(io.Discard)
	cw.SetAutoFlush(false) // as handleConn configures the connection's writer
	rb := newRespBuf()

	cases := []struct {
		name string
		msg  any
	}{
		// Already-converted packstream values (a Null, a list, a map) are not
		// raw expr scalars, so encodeRecordFast takes its baseline branch.
		{"non-scalar record", &proto.Record{Data: []packstream.Value{
			int64(42), "alice@example.com", nil,
			[]packstream.Value{int64(1), "x"},
			map[string]packstream.Value{"k": 3.5},
		}}},
		{"success", &proto.Success{Metadata: map[string]packstream.Value{"t_first": int64(1)}}},
	}
	for _, tc := range cases {
		// Warm the buffers so only the per-message steady state is counted.
		if err := sendResponse(cw, rb, tc.msg); err != nil {
			t.Fatal(err)
		}
		var sendErr error
		got := testing.AllocsPerRun(1000, func() {
			if err := sendResponse(cw, rb, tc.msg); err != nil {
				sendErr = err
			}
			if err := cw.Flush(); err != nil {
				sendErr = err
			}
		})
		if sendErr != nil {
			t.Fatalf("%s: %v", tc.name, sendErr)
		}
		if got != 0 {
			t.Errorf("%s: sendResponse allocates %.0f objects/op, want 0", tc.name, got)
		}
	}
}
