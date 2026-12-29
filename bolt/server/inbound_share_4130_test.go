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

// TestInboundShare_4130: while 40 logged-in connections hold half of a large message each, or as
// many results with large parameters, every ordinary request of an honest client is answered; it
// was refused for want of memory, a batch of 80 small maps still after the first correction. A
// large message passes once there is room, and nothing stays charged.
func TestInboundShare_4130(t *testing.T) {
	testfw.Begin(t)
	const (
		pool    = 32 << 20 // the audit had 256 MiB, and eight times as much in each message
		holders = 40
		half    = 15 // chunks of 64 KiB: they take 16 while they arrive
	)
	batch := func(n int) map[string]any {
		rows := make([]packstream.Value, n)
		for i := range rows {
			rows[i] = map[string]packstream.Value{"id": int64(1), "name": "name of the row", "age": int64(30)}
		}
		return map[string]any{"v": rows}
	}
	text := func(n int) map[string]any { return map[string]any{"v": strings.Repeat("x", n)} }
	chunk := append([]byte{0xFF, 0xFF}, make([]byte, 0xFFFF)...)
	for _, tc := range []struct {
		name string
		hold func(t *testing.T, c *boltTestClient)
	}{
		{"unfinished messages", func(t *testing.T, c *boltTestClient) {
			if _, err := c.conn.Write(bytes.Repeat(chunk, half)); err != nil {
				t.Error(err)
			}
		}},
		{"open results", func(t *testing.T, c *boltTestClient) {
			c.sendRequest(t, &proto.Run{Query: "UNWIND range(1, 100000) AS i RETURN i, size($v) AS n", Parameters: text(half << 16), Extra: map[string]any{}})
			c.recvResponse(t) // some are refused
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: pool, ConnTimeout: time.Minute})
			honest := openReady(t, addr, 5, 4)
			defer honest.close(t)
			ask := func(what string, params map[string]any, want int64) {
				t.Helper()
				honest.run(t, "RETURN size($v) AS n", params)
				if rows, _ := honest.pullAll(t); len(rows) != 1 || rows[0][0] != want {
					t.Fatalf("%s: rows %v, want %d", what, rows, want)
				}
			}
			held := make([]*boltTestClient, holders)
			for i := range held {
				held[i] = openReady(t, addr, 5, 4)
				tc.hold(t, held[i])
			}
			// Half of the pool must be held, else this proves nothing.
			for end := time.Now().Add(20 * time.Second); srv.InboundRemainingForTest() > pool/2; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%d of %d bytes are free", srv.InboundRemainingForTest(), pool)
				}
			}
			for range 20 {
				for _, n := range []int{1, 80, 400} {
					ask("a batch of small maps", batch(n), int64(n))
				}
				ask("a text of 100 KiB", text(100<<10), 100<<10)
			}

			for _, c := range held {
				c.close(t)
			}
			waitInboundFree(t, srv, pool)
			ask("a text of 4 MiB", text(4<<20), 4<<20)
			waitInboundFree(t, srv, pool)
		})
	}
}

// TestInboundShareOfEach_4130: 400 connections that each hold 64 KiB beside large ones do not keep a
// new client out, nor its ordinary requests (comment 9524).
func TestInboundShareOfEach_4130(t *testing.T) {
	testfw.Begin(t)
	const pool = 16 << 20
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: pool, ConnTimeout: time.Minute})
	chunk := append([]byte{0xFF, 0xFF}, make([]byte, 0xFFFF)...)
	held := make([]*boltTestClient, 0, 420)
	for i := range cap(held) {
		c := openReady(t, addr, 5, 4) // each login is one of the requests that must pass
		n := 1
		if i < 20 {
			n = 9
		}
		if _, err := c.conn.Write(bytes.Repeat(chunk, n)); err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	honest := openReady(t, addr, 5, 4)
	defer honest.close(t)
	for range 20 {
		honest.run(t, "RETURN size($s) AS n", map[string]any{"s": strings.Repeat("x", 8<<10)})
		if rows, _ := honest.pullAll(t); len(rows) != 1 || rows[0][0] != int64(8<<10) {
			t.Fatalf("rows %v", rows)
		}
	}
	if free := srv.InboundRemainingForTest(); free > pool/2 {
		t.Errorf("%d of %d bytes are free: this proves nothing", free, pool)
	}
	for _, c := range held {
		c.close(t)
	}
	waitInboundFree(t, srv, pool)
}
