package server_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestImpossibleMessage_4152: a message that not even an empty pool has room for is refused with an
// error of the client, alone and while others hold the pool. One that fits an empty pool is refused
// with a code to repeat while others hold it, and passes afterwards.
func TestImpossibleMessage_4152(t *testing.T) {
	testfw.Begin(t)
	const pool = 32 << 20
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: pool, ConnTimeout: time.Minute})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	// ask returns the code of the refusal of v as a parameter, or "" when the statement runs.
	ask := func(v any) string {
		t.Helper()
		c.sendRequest(t, &proto.Run{Query: "RETURN size($v) AS n", Parameters: map[string]packstream.Value{"v": v}, Extra: map[string]any{}})
		f, refused := c.recvResponse(t).(*proto.Failure)
		if !refused {
			c.pullAll(t)
			return ""
		}
		c.sendRequest(t, &proto.Reset{})
		c.recvSuccess(t)
		if named := strings.Contains(f.Message, "MaxInboundDecodeBytes"); named != strings.Contains(f.Code, "ClientError") {
			t.Errorf("%s: %s", f.Code, f.Message)
		}
		return f.Code
	}
	text := func(n int) any { return strings.Repeat("x", n) }
	small := make([]packstream.Value, 600_000) // 600 KB, and 48 bytes for each once decoded
	for i := range small {
		small[i] = int64(1)
	}
	want := func(when, what string, v any, code string) {
		t.Helper()
		for range 3 {
			if got := ask(v); got != code {
				t.Errorf("%s, %s: %q, want %q", when, what, got, code)
			}
		}
	}
	const never, later = "Neo.ClientError.Request.Invalid", "Neo.TransientError.General.OutOfMemoryError"
	want("alone", "15 MiB", text(15<<20), never)
	want("alone", "many small values", small, never)
	want("alone", "8 MiB", text(8<<20), "")

	chunk := append([]byte{0xFF, 0xFF}, make([]byte, 0xFFFF)...)
	held := make([]*boltTestClient, 40)
	for i := range held {
		held[i] = openReady(t, addr, 5, 4)
		if _, err := held[i].conn.Write(bytes.Repeat(chunk, 15)); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(20 * time.Second); srv.InboundRemainingForTest() > pool/2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d of %d bytes are free", srv.InboundRemainingForTest(), pool)
		}
	}
	want("beside others", "15 MiB", text(15<<20), never)
	want("beside others", "8 MiB", text(8<<20), later)
	for _, h := range held {
		h.close(t)
	}
	waitInboundFree(t, srv, pool)
	want("afterwards", "8 MiB", text(8<<20), "")
	waitInboundFree(t, srv, pool)
}
