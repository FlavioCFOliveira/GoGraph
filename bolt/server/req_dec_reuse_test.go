package server

// req_dec_reuse_test.go — regression guard for rmp #3173. Layer: short.
//
// Request decoders used to come from a package-level sync.Pool (reqDecPool).
// Under the race detector sync.Pool.Put drops one value in four by design, so a
// race-enabled run built a fresh Decoder and its 4 KiB bufio.Reader for about
// one request in four. Each connection now owns one reqDecoder; this test fails
// if the request read path goes back to allocating a decoder per message.

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	proto "github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// encodeRequestBytes returns the PackStream bytes of one Bolt request.
func encodeRequestBytes(t *testing.T, msg any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	if err := proto.EncodeRequest(enc, msg); err != nil {
		t.Fatalf("encode %T: %v", msg, err)
	}
	if err := enc.Flush(); err != nil {
		t.Fatalf("flush %T: %v", msg, err)
	}
	return buf.Bytes()
}

// TestReqDecoder_ReusesConnectionDecoder asserts that a stream of requests
// through one connection's reqDecoder allocates no decoder storage per message.
// The bound is on bytes per message: decoding PULL and RESET materialises only
// the small decoded message (measured: 36 B per message, 72 B under -race),
// whereas every decoder miss allocates at least the Decoder's 4 KiB
// bufio.Reader. With the former sync.Pool under -race the loop measured
// 1 151 B per message, so the 512 B bound separates the two by a wide margin.
// Without -race the former pool reused its decoders, so this guard catches a
// pool regression only in the race run (make ci runs -race); a fresh decoder
// per message fails in both modes.
func TestReqDecoder_ReusesConnectionDecoder(t *testing.T) {
	const (
		messages         = 4096
		maxBytesPerMsg   = 512
		maxTotalAllocLen = messages * maxBytesPerMsg // 2 MiB
	)
	pull := encodeRequestBytes(t, &proto.Pull{N: -1, QID: -1})
	reset := encodeRequestBytes(t, &proto.Reset{})
	const budgetLimit = 1 << 20
	budget := packstream.NewInboundBudget(budgetLimit)
	rq := newReqDecoder()

	decode := func(i int) {
		raw := pull
		if i%4 == 3 {
			raw = reset
		}
		if _, err := rq.decodeRequestBudgeted(raw, budget); err != nil {
			t.Fatalf("decode message %d: %v", i, err)
		}
	}
	for i := range 8 { // warm up
		decode(i)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range messages {
		decode(i)
	}
	runtime.ReadMemStats(&after)

	if got := after.TotalAlloc - before.TotalAlloc; got > maxTotalAllocLen {
		t.Fatalf("reqDecoder allocated %d bytes over %d requests (%d B/message); want <= %d B/message (the decoder is not being reused)",
			got, messages, got/messages, maxBytesPerMsg)
	}
	// Every decode must return what it reserved: the whole budget is free again.
	if !budget.TryReserve(budgetLimit) {
		t.Fatal("inbound budget is not fully released after the decodes")
	}
	budget.Release(budgetLimit)
}
