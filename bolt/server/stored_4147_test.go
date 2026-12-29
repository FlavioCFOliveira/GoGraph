package server_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestShutdownUnderWrites_4147: a server is shut down under clients that write, in autocommit and in
// transactions, with RUN and PULL in one write as drivers send them. No write that is answered with a
// failure which a driver repeats is stored; each write that is answered with a success is.
func TestShutdownUnderWrites_4147(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	eng := newEngine(t)
	var last atomic.Int64
	var mu sync.Mutex
	stored, lost := map[int64]bool{}, map[int64]string{} // must, and must not, be there
	interrupted := 0
	write := func(c *boltTestClient, explicit bool) bool {
		id := last.Add(1)
		run := &proto.Run{Query: "CREATE (:F {id: $id})", Parameters: map[string]packstream.Value{"id": id}, Extra: map[string]packstream.Value{}}
		msgs := []any{run, &proto.Pull{N: -1, QID: -1}}
		if explicit {
			msgs = []any{&proto.Begin{Extra: map[string]packstream.Value{}}, run, &proto.Pull{N: -1, QID: -1}, &proto.Commit{}}
		}
		var wire bytes.Buffer
		w := proto.NewChunkedWriter(&wire)
		for _, m := range msgs {
			if err := w.WriteMessage(encoded(t, m)); err != nil {
				t.Error(err)
				return false
			}
		}
		if _, err := c.conn.Write(wire.Bytes()); err != nil {
			return false
		}
		for range msgs {
			raw, err := c.cr.ReadMessage()
			if err != nil {
				return false // no answer: the client knows nothing
			}
			m, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(raw)))
			if err != nil {
				t.Error(err)
				return false
			}
			if f, bad := m.(*proto.Failure); bad {
				if strings.Contains(f.Code, "TransientError") {
					mu.Lock()
					interrupted++
					lost[id] = f.Code + " " + f.Message
					mu.Unlock()
				}
				return false
			}
		}
		mu.Lock()
		stored[id] = true
		mu.Unlock()
		return true
	}
	for range 40 {
		srv, err := server.NewServer(eng, server.Options{Auth: server.NoAuthHandler{}})
		if err != nil {
			t.Fatal(err)
		}
		ln := listen(t)
		done := make(chan error, 1)
		go func() { done <- srv.Serve(context.Background(), ln) }()
		var wg sync.WaitGroup
		for i := range 8 {
			c := openReady(t, ln.Addr().String(), 5, 4)
			wg.Go(func() {
				defer func() { _ = c.conn.Close() }()
				for write(c, i%4 == 0) {
				}
			})
		}
		time.Sleep(time.Duration(r.IntN(10_000)) * time.Microsecond)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		if err := srv.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		cancel()
		if err := waitServe(t, done); err != nil {
			t.Error(err)
		}
		wg.Wait()
	}
	there := map[int64]int{}
	res, err := eng.Run(t.Context(), "MATCH (n:F) RETURN n.id", nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
		var id int64
		if _, err := fmt.Sscan(res.ValueAt(0).String(), &id); err != nil {
			t.Fatal(err)
		}
		there[id]++
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	_ = res.Close() // read to its end
	for id := range stored {
		if there[id] != 1 {
			t.Errorf("write %d had its success and is there %d times", id, there[id])
		}
	}
	for id, f := range lost {
		if there[id] != 0 {
			t.Errorf("write %d is stored, and its client was told %s", id, f)
		}
	}
	t.Logf("%d writes, %d with a success, %d answered with a failure to repeat", last.Load(), len(stored), interrupted)
}

// TestStoredWriteWithoutMemory_4147: a write with large parameters is committed, and other
// connections then take the inbound memory. Its PULL and its DISCARD are served.
func TestStoredWriteWithoutMemory_4147(t *testing.T) {
	testfw.Begin(t)
	const pool = 4 << 20
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: pool, ConnTimeout: time.Minute})
	params := map[string]any{"s": strings.Repeat("x", 600<<10)}
	chunk := append([]byte{0x7F, 0xFF}, make([]byte, 0x7FFF)...) // of a message that does not end
	for _, end := range []any{&proto.Pull{N: -1, QID: -1}, &proto.Discard{N: -1, QID: -1}} {
		c := openReady(t, addr, 5, 4)
		c.run(t, "CREATE (n:M) RETURN size($s) AS n", params)
		held := make([]*boltTestClient, 0, 100)
		for range cap(held) {
			h := openReady(t, addr, 5, 4)
			if _, err := h.conn.Write(chunk); err != nil {
				t.Fatal(err)
			}
			held = append(held, h)
		}
		// What is left does not let c take one byte more.
		for deadline := time.Now().Add(20 * time.Second); srv.InboundRemainingForTest() > pool*5/16; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d of %d bytes are free", srv.InboundRemainingForTest(), pool)
			}
		}
		c.sendRequest(t, end)
		if _, pull := end.(*proto.Pull); pull {
			if rec, ok := c.recvResponse(t).(*proto.Record); !ok || rec.Data[0] != int64(600<<10) {
				t.Fatalf("%T, want the row", rec)
			}
		}
		c.recvSuccess(t)
		for _, h := range append(held, c) {
			h.close(t)
		}
		waitInboundFree(t, srv, pool)
	}
}
