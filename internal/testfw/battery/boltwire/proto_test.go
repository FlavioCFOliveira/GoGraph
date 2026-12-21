package boltwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// slot is one handshake version offer: [reserved, range, minor, major]
// (bolt/handshake.adoc, Bolt 4.3 style).
type slot [4]byte

// slotMatches reports whether s offers sv: same major, minor within
// [minor-range, minor] (a range wider than the minor reaches minor 0). An
// all-zero version (major and minor 0) offers nothing.
func slotMatches(s slot, sv proto.Version) bool {
	major, minor, rng := s[3], s[2], s[1]
	if major == 0 && minor == 0 || sv.Major != major {
		return false
	}
	lo := max(int(minor)-int(rng), 0)
	return int(sv.Minor) >= lo && sv.Minor <= minor
}

// specSelect is the reference version selection of bolt/handshake.adoc: the
// client's slots are in order of preference and "if a match occurs for more
// than one version, the first match should be selected"; inside a range slot
// the highest supported version of the range is chosen. ok is false when no
// slot matches.
func specSelect(slots [4]slot) (proto.Version, bool) {
	for _, s := range slots {
		for _, sv := range proto.SupportedVersions { // highest first
			if slotMatches(s, sv) {
				return sv, true
			}
		}
	}
	return proto.Version{}, false
}

// serverSelect is the selection proto.Negotiate documents: the highest
// supported version matched by any slot.
func serverSelect(slots [4]slot) (proto.Version, bool) {
	for _, sv := range proto.SupportedVersions {
		for _, s := range slots {
			if slotMatches(s, sv) {
				return sv, true
			}
		}
	}
	return proto.Version{}, false
}

// handshakeResult is what one Negotiate run produced, seen from both ends.
type handshakeResult struct {
	version proto.Version
	err     error
	reply   []byte
}

// runNegotiate sends hs (possibly short, then closed) to proto.Negotiate over
// a net.Pipe and returns the server's result and the client-side reply bytes.
func runNegotiate(t *testing.T, hs []byte) handshakeResult {
	t.Helper()
	srv, cli := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan []byte, 1)
	go func() {
		defer close(done)
		if _, err := cli.Write(hs); err != nil {
			return
		}
		if len(hs) < 20 {
			_ = cli.Close() // a short handshake ends the client side; the error path is under test
			return
		}
		reply := make([]byte, 4)
		n, _ := io.ReadFull(cli, reply)
		done <- reply[:n]
	}()
	v, err := proto.Negotiate(ctx, srv)
	_ = srv.Close() // the server end is finished; Close on a net.Pipe end cannot fail meaningfully
	reply := <-done
	_ = cli.Close() // idempotent second close of the client end
	return handshakeResult{version: v, err: err, reply: reply}
}

func handshakeBytes(slots [4]slot) []byte {
	b := binary.BigEndian.AppendUint32(nil, proto.Magic)
	for _, s := range slots {
		b = append(b, s[:]...)
	}
	return b
}

// checkHandshake runs one handshake and compares it with want.
func checkHandshake(t *testing.T, slots [4]slot, want proto.Version, ok bool) {
	t.Helper()
	res := runNegotiate(t, handshakeBytes(slots))
	if !ok {
		if !errors.Is(res.err, proto.ErrNoCommonVersion) || !bytes.Equal(res.reply, []byte{0, 0, 0, 0}) {
			t.Fatalf("slots % x: version %v err %v reply % x; want no version (00 00 00 00, ErrNoCommonVersion)", slots, res.version, res.err, res.reply)
		}
		return
	}
	wantReply := []byte{0, 0, want.Minor, want.Major}
	if res.err != nil || res.version != want || !bytes.Equal(res.reply, wantReply) {
		t.Fatalf("slots % x: version %v err %v reply % x; spec %v (% x)", slots, res.version, res.err, res.reply, want, wantReply)
	}
}

// interestingSlot draws a version offer biased to supported versions, ranges
// that straddle them, unsupported majors, the 5.7 manifest marker 00 00 01 FF,
// and ranges wider than their minor.
func interestingSlot(r *rand.Rand) slot {
	switch r.IntN(8) {
	case 0:
		return slot{}
	case 1:
		sv := testfw.Pick(r, proto.SupportedVersions)
		return slot{0, 0, sv.Minor, sv.Major}
	case 2:
		return slot{0, byte(r.IntN(8)), byte(r.IntN(10)), byte(4 + r.IntN(2))}
	case 3:
		return slot{0, 0, 1, 0xFF} // manifest v1 request
	case 4:
		return slot{0, 0, 0, byte(testfw.Pick(r, []int{1, 2, 3, 6, 7}))}
	case 5:
		return slot{0, byte(10 + r.IntN(246)), byte(r.IntN(8)), byte(4 + r.IntN(2))}
	case 6:
		return slot{byte(r.IntN(256)), byte(r.IntN(4)), byte(r.IntN(8)), 5}
	default:
		return slot{byte(r.IntN(256)), byte(r.IntN(256)), byte(r.IntN(256)), byte(r.IntN(256))}
	}
}

// TestNegotiateSingleSlotPatterns negotiates every single-slot offer over a
// grid of majors, minors and ranges, which has one possible match, so client
// and server preference agree.
func TestNegotiateSingleSlotPatterns(t *testing.T) {
	testfw.Begin(t)
	vals := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 10, 0x7F, 0xFF}
	for _, major := range []byte{0, 1, 3, 4, 5, 6, 0xFF} {
		for _, minor := range vals {
			for _, rng := range vals {
				slots := [4]slot{{0, rng, minor, major}}
				want, ok := specSelect(slots)
				checkHandshake(t, slots, want, ok)
			}
		}
	}
}

// TestNegotiateMultiSlotOffers negotiates random four-slot offers. Offers whose
// spec choice (first matching slot) equals the highest match are checked here;
// the others are checked by TestNegotiateClientPreference.
func TestNegotiateMultiSlotOffers(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 400) {
		var slots [4]slot
		for i := range slots {
			slots[i] = interestingSlot(r)
		}
		want, ok := specSelect(slots)
		if got, _ := serverSelect(slots); ok && got != want {
			continue
		}
		checkHandshake(t, slots, want, ok)
	}
}

// TestNegotiateClientPreference offers versions in an order where the first
// matching slot is not the highest match: bolt/handshake.adoc requires the
// first match ("the versions ... have been sent in order of preference.
// Therefore, if a match occurs for more than one version, the first match
// should be selected"); proto.Negotiate selects the highest match.
func TestNegotiateClientPreference(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3711: proto.Negotiate picks the highest match, not the client's first match")
	for _, slots := range [][4]slot{
		{{0, 0, 4, 4}, {0, 0, 6, 5}},
		{{0, 0, 0, 5}, {0, 6, 6, 5}},
		{{0, 0, 2, 5}, {0, 0, 4, 4}, {0, 0, 6, 5}},
	} {
		want, ok := specSelect(slots)
		checkHandshake(t, slots, want, ok)
	}
}

// TestNegotiateBadInput sends wrong magic preambles and short handshakes: each
// must fail without agreeing a version.
func TestNegotiateBadInput(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	good := handshakeBytes([4]slot{{0, 0, 6, 5}})
	magics := [][]byte{{0x17, 0xB0, 0x60, 0x60}, []byte("GET "), {0, 0, 0, 0}, {0x60, 0x60, 0xB0, 0x16}}
	for range 8 {
		m := binary.BigEndian.AppendUint32(nil, r.Uint32())
		if binary.BigEndian.Uint32(m) != proto.Magic {
			magics = append(magics, m)
		}
	}
	for _, m := range magics {
		hs := append(append([]byte{}, m...), good[4:]...)
		if res := runNegotiate(t, hs); !errors.Is(res.err, proto.ErrBadMagic) {
			t.Fatalf("magic % x: version %v err %v, want ErrBadMagic", m, res.version, res.err)
		}
	}
	for _, n := range []int{0, 1, 4, 19} {
		if res := runNegotiate(t, good[:n]); res.err == nil {
			t.Fatalf("%d-byte handshake negotiated %v", n, res.version)
		}
	}
}

// chunkLen draws a chunk payload size in [1, 65535], biased to both ends.
func chunkLen(r *rand.Rand) int {
	switch r.IntN(4) {
	case 0:
		return 1 + r.IntN(3)
	case 1:
		return 65535 - r.IntN(3)
	default:
		return 1 + r.IntN(65535)
	}
}

// messageLen draws a message length biased to the chunk boundaries.
func messageLen(r *rand.Rand) int {
	return testfw.Pick(r, []int{1, 2, 65534, 65535, 65536, 65537, 131070, 131071, 131072, 1 + r.IntN(300000)})
}

// TestChunkedReaderRandomSplits frames random messages into random chunks of
// 1–65 535 bytes, with NOOP chunks (00 00) between messages, and requires
// proto.ChunkedReader to return every message intact, then io.EOF.
func TestChunkedReaderRandomSplits(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 6) {
		var stream []byte
		count := 1 + r.IntN(6)
		msgs := make([][]byte, 0, count)
		for range count {
			for range r.IntN(3) {
				stream = append(stream, 0, 0) // NOOP keep-alive (Bolt 4.1+)
			}
			msg := make([]byte, messageLen(r))
			for i := range msg {
				msg[i] = byte(r.Uint32())
			}
			msgs = append(msgs, msg)
			for rest := msg; len(rest) > 0; {
				n := min(chunkLen(r), len(rest))
				stream = binary.BigEndian.AppendUint16(stream, uint16(n))
				stream = append(stream, rest[:n]...)
				rest = rest[n:]
			}
			stream = append(stream, 0, 0)
		}
		cr := proto.NewChunkedReader(bytes.NewReader(stream))
		for i, want := range msgs {
			got, err := cr.ReadMessage()
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("message %d (%d bytes): got %d bytes, err %v", i, len(want), len(got), err)
			}
		}
		if _, err := cr.ReadMessage(); !errors.Is(err, io.EOF) {
			t.Fatalf("after the last message: err %v, want io.EOF", err)
		}
	}
}

// TestChunkedWriterFraming writes random messages with proto.ChunkedWriter and
// parses the stream with a reference de-chunker: every chunk is 1–65 535 bytes,
// the payloads concatenate to the message, and a 00 00 marker ends it.
func TestChunkedWriterFraming(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 12) {
		msg := make([]byte, messageLen(r))
		for i := range msg {
			msg[i] = byte(r.Uint32())
		}
		var buf bytes.Buffer
		cw := proto.NewChunkedWriter(&buf)
		if err := cw.WriteMessage(msg); err != nil {
			t.Fatal(err)
		}
		got, rest, err := dechunk(buf.Bytes())
		if err != nil || !bytes.Equal(got, msg) || len(rest) != 0 {
			t.Fatalf("%d-byte message: reassembled %d bytes, %d trailing, err %v", len(msg), len(got), len(rest), err)
		}
	}
}

var errFraming = errors.New("framing")

// dechunk parses one chunked message from b per bolt/message.adoc §Chunking.
func dechunk(b []byte) (msg, rest []byte, err error) {
	for {
		if len(b) < 2 {
			return nil, nil, fmt.Errorf("%w: truncated header", errFraming)
		}
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		if n == 0 {
			if msg == nil {
				return nil, nil, fmt.Errorf("%w: end marker before any chunk", errFraming)
			}
			return msg, b, nil
		}
		if len(b) < n {
			return nil, nil, fmt.Errorf("%w: chunk of %d bytes, %d left", errFraming, n, len(b))
		}
		msg = append(msg, b[:n]...)
		b = b[n:]
	}
}

// TestChunkedReaderLimitAndTruncation checks the reassembly cap at its boundary
// and that a stream cut inside a message is an error, not a clean io.EOF.
func TestChunkedReaderLimitAndTruncation(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	limit := testfw.IntBetween(r, 1, 200000)
	frame := func(n int) []byte {
		var buf bytes.Buffer
		if err := proto.NewChunkedWriter(&buf).WriteMessage(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if _, err := proto.NewChunkedReaderWithLimit(bytes.NewReader(frame(limit)), limit).ReadMessage(); err != nil {
		t.Fatalf("message of exactly the %d-byte limit: %v", limit, err)
	}
	if _, err := proto.NewChunkedReaderWithLimit(bytes.NewReader(frame(limit+1)), limit).ReadMessage(); !errors.Is(err, proto.ErrMessageTooLarge) {
		t.Fatalf("message one byte over the %d-byte limit: err %v, want ErrMessageTooLarge", limit, err)
	}
	f := frame(testfw.IntBetween(r, 1, 70000))
	for _, cut := range truncationCuts(f) {
		if _, err := proto.NewChunkedReader(bytes.NewReader(f[:cut])).ReadMessage(); err == nil || err == io.EOF { //nolint:errorlint // the bare sentinel is the documented clean-close value
			t.Fatalf("stream cut at %d of %d bytes: err %v, want an error other than the clean-close io.EOF", cut, len(f), err)
		}
	}
}

// truncationCuts are the cut points inside frame f: after the header, inside
// the payload, and just before and inside the end marker.
func truncationCuts(f []byte) []int { return []int{2, 3, len(f) / 2, len(f) - 2, len(f) - 1} }

// TestChunkedReaderTruncationIsUnexpected cuts a stream inside a message — at
// its first byte as well — and requires an error that does not match io.EOF:
// the ChunkedReader godoc reserves io.EOF for a close "before any bytes of the
// next message have arrived", and io.ReadFull reports a mid-value cut as
// io.ErrUnexpectedEOF.
func TestChunkedReaderTruncationIsUnexpected(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3712: ChunkedReader reports truncation inside a message as io.EOF")
	var buf bytes.Buffer
	if err := proto.NewChunkedWriter(&buf).WriteMessage(make([]byte, 70000)); err != nil {
		t.Fatal(err)
	}
	f := buf.Bytes()
	for _, cut := range append([]int{1}, truncationCuts(f)...) {
		if _, err := proto.NewChunkedReader(bytes.NewReader(f[:cut])).ReadMessage(); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("stream cut at %d of %d bytes: err %v, want an error not matching io.EOF", cut, len(f), err)
		}
	}
}
