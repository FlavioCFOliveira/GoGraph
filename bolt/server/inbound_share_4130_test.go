package server_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestInboundShare_4130: while other connections hold large messages they do not finish, every
// small request of an honest client goes through; it was refused for want of memory. A large
// message passes once there is room.
func TestInboundShare_4130(t *testing.T) {
	testfw.Begin(t)
	const pool = 8 << 20
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: pool, ConnTimeout: time.Minute})
	honest := openReady(t, addr, 5, 4)
	defer honest.close(t)

	// hold sends a message of so many full chunks without its end.
	chunk := append([]byte{0xFF, 0xFF}, make([]byte, 0xFFFF)...)
	hold := func(chunks int) *boltTestClient {
		t.Helper()
		c := openReady(t, addr, 5, 4)
		if _, err := c.conn.Write(bytes.Repeat(chunk, chunks)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	free := func(want int64, within time.Duration) bool {
		for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if srv.InboundFreeForTest(want) {
				return true
			}
		}
		return false
	}
	// The segments of 33 chunks take 32 chunks and 1 MiB, those of 17 take 32 chunks, those
	// of 9 take 16. Three messages leave 1 MiB and 96 bytes.
	holders := make([]*boltTestClient, 0, 4)
	left := int64(pool)
	for _, m := range []struct {
		chunks int
		takes  int64
	}{{33, 32*0xFFFF + 1<<20}, {17, 32 * 0xFFFF}, {17, 32 * 0xFFFF}} {
		holders = append(holders, hold(m.chunks))
		if left -= m.takes; !free(left, 5*time.Second) {
			t.Fatalf("a message of %d chunks does not leave %d bytes", m.chunks, left)
		}
	}
	// The fourth took all but 112 bytes. Now it is refused, which nothing shows.
	holders = append(holders, hold(9))
	free(left-16*0xFFFF, 200*time.Millisecond)

	text := map[string]any{"s": strings.Repeat("x", 8<<10)}
	for range 20 {
		honest.run(t, "RETURN size($s) AS n", text)
		if rows, _ := honest.pullAll(t); len(rows) != 1 || rows[0][0] != int64(8<<10) {
			t.Fatalf("rows %v", rows)
		}
	}

	for _, c := range holders {
		c.close(t)
	}
	waitInboundFree(t, srv, pool)
	honest.run(t, "RETURN size($s) AS n", map[string]any{"s": strings.Repeat("x", 2<<20)})
	if rows, _ := honest.pullAll(t); len(rows) != 1 || rows[0][0] != int64(2<<20) {
		t.Fatalf("rows %v of a large message", rows)
	}
	waitInboundFree(t, srv, pool)
}
