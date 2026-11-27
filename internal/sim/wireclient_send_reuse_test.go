package sim

// wireclient_send_reuse_test.go — regression guard for rmp #3173. Layer: short.
//
// WireClient.send used to build a new bytes.Buffer and Encoder (with its 4 KiB
// bufio.Writer) for every request. The client now owns one encoder; this test
// fails if send goes back to allocating one per request, or if the client
// retains an oversized request buffer.

import (
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// TestWireClientSend_ReusesEncoder asserts that a stream of requests through one
// WireClient allocates no encoder storage per request. Encoding PULL and RESET
// through the reused encoder measured 270 B per message (292 B under -race),
// almost all of it the extra map encodePullDiscard builds, whereas a fresh
// encoder per request measured 4 446 B per message (4 468 B under -race), so a
// 512 B per-message bound separates the two with or without the race detector.
func TestWireClientSend_ReusesEncoder(t *testing.T) {
	const (
		messages       = 4096
		maxBytesPerMsg = 512
	)
	c := &WireClient{cw: proto.NewChunkedWriter(io.Discard)}
	pull := &proto.Pull{N: -1, QID: -1}
	reset := &proto.Reset{}
	send := func(i int) {
		var msg any = pull
		if i%4 == 3 {
			msg = reset
		}
		if err := c.send(msg); err != nil {
			t.Fatalf("send message %d: %v", i, err)
		}
	}
	for i := range 8 { // warm up
		send(i)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range messages {
		send(i)
	}
	runtime.ReadMemStats(&after)

	if got := after.TotalAlloc - before.TotalAlloc; got > messages*maxBytesPerMsg {
		t.Fatalf("WireClient.send allocated %d bytes over %d requests (%d B/message); want <= %d B/message (the encoder is not being reused)",
			got, messages, got/messages, maxBytesPerMsg)
	}
}

// TestWireClientSend_ReleasesOversizedBuffer asserts the retention bound: after
// a request larger than maxRetainedSendBufCap the client keeps no buffer above
// the cap, and it still encodes the next request.
func TestWireClientSend_ReleasesOversizedBuffer(t *testing.T) {
	c := &WireClient{cw: proto.NewChunkedWriter(io.Discard)}
	big := &proto.Run{Query: "RETURN $p", Parameters: map[string]any{"p": strings.Repeat("x", 2*maxRetainedSendBufCap)}}
	if err := c.send(big); err != nil {
		t.Fatal(err)
	}
	if got := c.wbuf.Cap(); got > maxRetainedSendBufCap {
		t.Fatalf("WireClient retained a %d-byte request buffer after an oversized request; want <= %d", got, maxRetainedSendBufCap)
	}
	if err := c.send(&proto.Pull{N: 1, QID: -1}); err != nil {
		t.Fatalf("send after release: %v", err)
	}
	if c.wbuf.Len() == 0 {
		t.Fatal("WireClient holds no encoded bytes after a request following the release")
	}
}
