package proto_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// atEnd calls f once when the reader has nothing left.
type atEnd struct {
	io.Reader
	f func()
}

func (r *atEnd) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF && r.f != nil {
		r.f()
		r.f = nil
	}
	return n, err
}

// inUse returns what of a budget of limit bytes is reserved.
func inUse(b *packstream.InboundBudget, limit int64) int64 {
	lo, hi := int64(0), limit // lo fits, hi+1 does not
	for lo < hi {
		if mid := (lo + hi + 1) / 2; b.TryReserve(mid) {
			b.Release(mid)
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return limit - lo
}

// chunks frames payload in chunks whose sizes size gives, without an end.
func chunks(payload []byte, size func() int) []byte {
	var wire []byte
	for len(payload) > 0 {
		n := min(size(), len(payload))
		wire = binary.BigEndian.AppendUint16(wire, uint16(n))
		wire = append(wire, payload[:n]...)
		payload = payload[n:]
	}
	return wire
}

// TestReadMessage_AllocatesWhatItCharges reads a message that never ends, as an
// attacker sends it: everything allocated for it is in the budget, and that is
// little more than what the client sent.
func TestReadMessage_AllocatesWhatItCharges(t *testing.T) {
	testfw.Begin(t)
	const limit = 64 << 20
	for _, chunk := range []int{65535, 1000} {
		payload := make([]byte, 6<<20)
		wire := chunks(payload, func() int { return chunk })
		budget := packstream.NewInboundBudget(limit)
		var charged int64
		cr := proto.NewChunkedReader(&atEnd{Reader: bytes.NewReader(wire), f: func() { charged = inUse(budget, limit) }})
		cr.SetInboundBudget(budget)

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := cr.ReadMessage()
		runtime.ReadMemStats(&after)

		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("chunks of %d: %v", chunk, err)
		}
		const overhead = 64 << 10 // slice headers, the error
		if got := int64(after.TotalAlloc - before.TotalAlloc); got > charged+overhead {
			t.Errorf("chunks of %d: %d bytes allocated, %d charged", chunk, got, charged)
		}
		if most := int64(len(payload)) + 1<<20 + overhead; charged < int64(len(payload)) || charged > most {
			t.Errorf("chunks of %d: %d bytes charged for %d received, want at most %d", chunk, charged, len(payload), most)
		}
		if n := inUse(budget, limit); n != 0 {
			t.Errorf("chunks of %d: %d bytes stay charged", chunk, n)
		}
	}
}

// TestReadMessage_RandomChunksRoundTrip reads messages of random sizes and chunks
// one after the other: each arrives as it was sent, and stays so while the next
// ones are read, which reuse the memory it was assembled in.
func TestReadMessage_RandomChunksRoundTrip(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const limit = 64 << 20
	var wire []byte
	want := make([][]byte, 8)
	for i := range want {
		want[i] = make([]byte, 1+r.IntN(1<<(10+r.IntN(13)))) // up to 4 MiB
		for j := range want[i] {
			want[i][j] = byte(r.Uint32())
		}
		most := 1 + r.IntN(65535)
		if len(want[i]) < 1<<16 {
			most = 1 + r.IntN(300)
		}
		wire = append(append(wire, chunks(want[i], func() int { return most - r.IntN(most/2+1) })...), 0, 0)
	}
	budget := packstream.NewInboundBudget(limit)
	cr := proto.NewChunkedReader(bytes.NewReader(wire))
	cr.SetInboundBudget(budget)
	got := make([][]byte, len(want))
	for i := range got {
		var err error
		if got[i], err = cr.ReadMessage(); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if n := inUse(budget, limit); n != 0 {
			t.Fatalf("message %d: %d bytes stay charged", i, n)
		}
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("message %d of %d bytes changed", i, len(want[i]))
		}
	}
	if _, err := cr.ReadMessage(); !errors.Is(err, io.EOF) {
		t.Errorf("at the end: %v, want io.EOF", err)
	}
}

// TestReadMessage_BudgetRefusalKeepsTheFraming: a message the budget has no room
// for, while it arrives or when it is joined, is refused with the typed error,
// leaves no charge, and the message after it is read, also when the refused one
// goes on past the message cap. One that is cut says that its end was not reached.
func TestReadMessage_BudgetRefusalKeepsTheFraming(t *testing.T) {
	testfw.Begin(t)
	const limit = 200_000
	full := func() int { return 65535 }
	next := []byte{0, 2, 0xB0, 0x0F, 0, 0}
	for _, tc := range []struct {
		name  string
		wire  []byte
		alive bool
		also  error
	}{
		{"at the join", append(append(chunks(make([]byte, 2*65535), full), 0, 0), next...), true, nil},
		{"while it arrives", append(append(chunks(make([]byte, 7*65535), full), 0, 0), next...), true, nil},
		{"cut", chunks(make([]byte, 7*65535), full), false, io.ErrUnexpectedEOF},
		{"over the cap", append(append(chunks(make([]byte, 9*65535), full), 0, 0), next...), true, nil},
	} {
		budget := packstream.NewInboundBudget(limit)
		cr := proto.NewChunkedReaderWithLimit(bytes.NewReader(tc.wire), 8*65535)
		cr.SetInboundBudget(budget)
		_, err := cr.ReadMessage()
		if !errors.Is(err, packstream.ErrInboundBudgetExceeded) || tc.also != nil && !errors.Is(err, tc.also) {
			t.Errorf("%s: %v, want ErrInboundBudgetExceeded and %v", tc.name, err, tc.also)
		}
		if n := inUse(budget, limit); n != 0 {
			t.Errorf("%s: %d bytes stay charged", tc.name, n)
		}
		if cr.InMessage() == tc.alive {
			t.Errorf("%s: InMessage %v", tc.name, cr.InMessage())
		}
		if !tc.alive {
			continue
		}
		if msg, err := cr.ReadMessage(); err != nil || !bytes.Equal(msg, []byte{0xB0, 0x0F}) {
			t.Errorf("%s: the message after it: %x, %v", tc.name, msg, err)
		}
	}
}

// TestReadMessage_RefusedMessageHoldsNothing: while the rest of a refused message
// is awaited, which the client can delay, the part that was read is neither
// charged nor in memory.
func TestReadMessage_RefusedMessageHoldsNothing(t *testing.T) {
	testfw.Begin(t)
	const limit = 12 << 20
	live := func() int64 {
		runtime.GC()
		runtime.GC() // a sync.Pool lets go of its content in two collections
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	wire := chunks(make([]byte, 14<<20), func() int { return 65535 })
	budget := packstream.NewInboundBudget(limit)
	before := live()
	var charged, held int64
	cr := proto.NewChunkedReader(&atEnd{Reader: bytes.NewReader(wire), f: func() { charged, held = inUse(budget, limit), live()-before }})
	cr.SetInboundBudget(budget)
	if _, err := cr.ReadMessage(); !errors.Is(err, packstream.ErrInboundBudgetExceeded) {
		t.Fatalf("%v, want ErrInboundBudgetExceeded", err)
	}
	if charged != 0 || held > 1<<20 {
		t.Errorf("%d bytes charged and %d live while the rest is awaited, want neither", charged, held)
	}
}
