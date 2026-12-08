package wire

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
)

// TestCorpusRoundTrip checks the digest the codec tasks verify with: every
// corpus value digests equally after encode and decode, and a changed value
// does not.
func TestCorpusRoundTrip(t *testing.T) {
	t.Parallel()
	vals := Corpus(7, 300)
	want, err := digestAll(vals)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := encodeAll(packstream.NewEncoder(&buf), vals); err != nil {
		t.Fatal(err)
	}
	out := make([]packstream.Value, len(vals))
	if err := decodeAll(buf.Bytes(), out); err != nil {
		t.Fatal(err)
	}
	if err := checkDecoded(out, want); err != nil {
		t.Fatal(err)
	}
	out[17] = "changed"
	if err := checkDecoded(out, want); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a changed value verified: %v", err)
	}
	tags := map[byte]bool{}
	for _, v := range vals {
		if s, ok := v.(packstream.Struct); ok {
			tags[s.Tag] = true
		}
	}
	for _, tag := range []byte{tagNode, tagRelationship, tagPath, tagDate, tagTime, tagLocalTime, tagLocalDateTime, tagDateTime, tagDuration} {
		if !tags[tag] {
			t.Fatalf("corpus lacks structure tag 0x%02X", tag)
		}
	}
}

// TestMessagesRoundTrip checks the framing verification: a multi-chunk
// stream dechunks to the originals, and a corrupted message is caught.
func TestMessagesRoundTrip(t *testing.T) {
	t.Parallel()
	msgs := [][]byte{[]byte("a"), bytes.Repeat([]byte{7}, 150_000), []byte("z")}
	var buf bytes.Buffer
	if err := encodeChunks(&buf, msgs); err != nil {
		t.Fatal(err)
	}
	got := make([][]byte, len(msgs))
	if err := dechunk(buf.Bytes(), got); err != nil {
		t.Fatal(err)
	}
	if err := checkMessages(got, msgs); err != nil {
		t.Fatal(err)
	}
	got[1][100] = 8
	if err := checkMessages(got, msgs); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a corrupted message verified: %v", err)
	}
}

// openAll runs BoltServer.open — BoltRoundTrip's Setup connection step — n
// times at once, keeping every connection open, and returns the connections
// and how many opens failed.
func openAll(t *testing.T, s *BoltServer, transport string, n int) ([]conn, int) {
	t.Helper()
	cs := make([]conn, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { cs[i], errs[i] = s.open(context.Background(), transport) })
	}
	wg.Wait()
	failed := 0
	for _, err := range errs {
		if err != nil {
			failed++
		}
	}
	return cs, failed
}

func closeAll(t *testing.T, cs []conn) {
	t.Helper()
	for _, c := range cs {
		if err := c.close(context.Background()); err != nil {
			t.Error(err)
		}
	}
}

// TestSimTransportHoldsBeyondTopLevel: the sim transport BoltRoundTrip starts
// accepts twice the published top level (1024 workers) of concurrent
// connections. At the server default, roundtrip.bench failed in Setup at 1024
// workers with "sim: handshake read: EOF" (rmp #3276).
func TestSimTransportHoldsBeyondTopLevel(t *testing.T) {
	s, err := NewBoltServer(8)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if s.sim, err = startSim(s.eng); err != nil {
		t.Fatal(err)
	}
	cs, failed := openAll(t, s, TransportSim, 2048)
	closeAll(t, cs)
	if failed != 0 {
		t.Fatalf("%d of 2048 concurrent sim connections were refused", failed)
	}
}

// TestTCPConnectsInSetup: BoltRoundTrip(transport: "tcp") establishes its
// connection in Setup (BoltServer.open), so the round trips Do runs accept no
// connection, the first execution included, and a released connection is
// reused by the next Setup. The driver connects lazily on the first Run; a
// session opened in Setup alone left every connect inside Do (rmp #3277).
func TestTCPConnectsInSetup(t *testing.T) {
	ctx := context.Background()
	s, err := NewBoltServer(80)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if s.tcp, err = startTCP(ctx, s.eng); err != nil {
		t.Fatal(err)
	}
	want, err := s.Expected(ctx, DefaultQuery)
	if err != nil {
		t.Fatal(err)
	}
	const width = 8
	for pass := range 2 {
		cs, failed := openAll(t, s, TransportTCP, width)
		if failed != 0 {
			t.Fatalf("pass %d: %d of %d opens failed", pass, failed, width)
		}
		before := s.tcp.accepts.Load()
		errs := make([]error, width)
		var wg sync.WaitGroup
		for i := range width {
			wg.Go(func() {
				for range 3 {
					rows, err := cs[i].roundTrip(ctx, DefaultQuery, nil)
					if err == nil && int64(len(rows)) != want.Count {
						err = errors.New("wrong row count")
					}
					if err != nil {
						errs[i] = err
						return
					}
				}
			})
		}
		wg.Wait()
		after := s.tcp.accepts.Load()
		closeAll(t, cs)
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("pass %d: the round trips accepted %d connections; Setup must establish them", pass, after-before)
		}
		if after != width {
			t.Fatalf("pass %d: %d connections accepted in total, want %d (one per concurrent execution, reused)", pass, after, width)
		}
	}
}

// TestTCPSetupBurstAtTopLevel: 1024 BoltRoundTrip(transport: "tcp") Setups
// at once — the published top level's first block — all connect. Unserialised
// connects overflowed the listener's accept backlog (somaxconn) and the kernel
// reset the excess: "ConnectivityError: … connection reset by peer"
// (rmp #3276).
func TestTCPSetupBurstAtTopLevel(t *testing.T) {
	ctx := context.Background()
	s, err := NewBoltServer(8)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if s.tcp, err = startTCP(ctx, s.eng); err != nil {
		t.Fatal(err)
	}
	cs, failed := openAll(t, s, TransportTCP, 1024)
	closeAll(t, cs)
	if failed != 0 {
		t.Fatalf("%d of 1024 concurrent tcp Setups failed to connect", failed)
	}
}
