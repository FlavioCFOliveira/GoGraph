package server

// resp_buf_reuse_test.go — regression guard for rmp #3171. Layer: short.
//
// The response encoder used to come from a package-level sync.Pool. Under the
// race detector sync.Pool.Put drops one value in four by design, so a
// race-enabled run allocated a fresh Encoder, a 4 KiB bufio.Writer and a
// regrown buffer for about one message in four (5.5 GB in the production
// profile of the former deterministic simulator (removed in rmp #3723)). Each connection now owns one respBuf; these tests fail
// if sendResponse goes back to allocating per message, or if a respBuf retains
// an oversized buffer.

import (
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	proto "github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// TestSendResponse_ReusesConnectionEncoder asserts that a stream of responses
// through one connection's respBuf allocates no encoder storage per message.
// The bound is on bytes, not objects: the encode path itself allocates a few
// small objects per message that are unrelated to encoder reuse (about 26 B
// per RECORD, measured by BenchmarkSendResponse_Record), whereas every encoder
// miss allocates at least the Encoder's 4 KiB bufio.Writer. At a one-in-four
// miss rate — the race-mode sync.Pool drop rate — the loop below allocates
// over 4 MiB; with reuse it allocates about 0.1 MiB, so the 1 MiB bound
// separates the two by a wide margin either way.
func TestSendResponse_ReusesConnectionEncoder(t *testing.T) {
	const (
		messages      = 4096
		maxAllocBytes = messages * 256 // 1 MiB
	)
	cw := proto.NewChunkedWriter(io.Discard)
	rb := newRespBuf()
	rec := &proto.Record{Data: []packstream.Value{int64(42), "alice@example.com", 3.14159, true}}
	succ := &proto.Success{Metadata: map[string]packstream.Value{"t_first": int64(1)}}

	// Warm up: let the buffer reach its steady-state capacity.
	for range 4 {
		if err := sendResponse(cw, rb, rec); err != nil {
			t.Fatal(err)
		}
		if err := sendResponse(cw, rb, succ); err != nil {
			t.Fatal(err)
		}
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range messages {
		msg := any(rec)
		if i%8 == 7 {
			msg = succ
		}
		if err := sendResponse(cw, rb, msg); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)

	if got := after.TotalAlloc - before.TotalAlloc; got > maxAllocBytes {
		t.Fatalf("sendResponse allocated %d bytes over %d messages on one connection's respBuf; want <= %d (the encoder is not being reused)",
			got, messages, maxAllocBytes)
	}
}

// TestSendResponse_ReleasesOversizedBuffer asserts the per-connection retention
// bound: after a message larger than maxRetainedRespBufCap, the respBuf keeps no
// buffer above the cap, and it still encodes the next message correctly.
func TestSendResponse_ReleasesOversizedBuffer(t *testing.T) {
	cw := proto.NewChunkedWriter(io.Discard)
	rb := newRespBuf()
	big := &proto.Record{Data: []packstream.Value{strings.Repeat("x", 2*maxRetainedRespBufCap)}}
	if err := sendResponse(cw, rb, big); err != nil {
		t.Fatal(err)
	}
	if c := rb.buf.Cap(); c > maxRetainedRespBufCap {
		t.Fatalf("respBuf retained a %d-byte buffer after an oversized message; want <= %d", c, maxRetainedRespBufCap)
	}
	small := &proto.Record{Data: []packstream.Value{int64(1)}}
	if err := sendResponse(cw, rb, small); err != nil {
		t.Fatalf("encode after release: %v", err)
	}
	if rb.buf.Len() == 0 {
		t.Fatal("respBuf holds no encoded bytes after a message following the release")
	}
}
