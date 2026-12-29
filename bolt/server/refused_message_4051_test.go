package server_test

// A message the server refuses before it is a request — too large, no memory for
// it, not decodable — leaves an authenticated session FAILED, so what the driver
// sent behind it is IGNORED and the connection goes on after RESET (rmp #4051).

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/config"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const (
	codeInvalidRequest = "Neo.ClientError.Request.Invalid"
	refusalPool        = 128 << 10
	refusalMax         = 64 << 10
)

// refusedRun is a RUN the server refuses with code.
type refusedRun struct {
	name string
	raw  []byte
	code string
	opts server.Options
}

func refusedRuns(t *testing.T) []refusedRun {
	t.Helper()
	run := func(v packstream.Value) []byte {
		return encoded(t, &proto.Run{Query: "RETURN 1", Parameters: map[string]packstream.Value{"p": v}, Extra: map[string]any{}})
	}
	ints := make([]packstream.Value, 5000)
	for i := range ints {
		ints[i] = int64(1)
	}
	// RUN "RETURN 1" {p: ...} {}, written by hand where the encoder refuses it.
	head := append([]byte{0xB3, proto.TagRun, 0x88}, "RETURN 1\xA1\x81p"...)
	nested := append(append(bytes.Clone(head), bytes.Repeat([]byte{0x91}, 140)...), 0x01, 0xA0)
	tooLarge := server.Options{MaxMessageBytes: refusalMax, MaxInboundDecodeBytes: refusalPool}
	other := server.Options{MaxInboundDecodeBytes: refusalPool}
	return []refusedRun{
		{"size", run(strings.Repeat("x", refusalMax)), codeInvalidRequest, tooLarge},
		{"pool, arriving", run(strings.Repeat("x", refusalPool+refusalPool/4)), codeInvalidRequest, other},
		{"pool, decoding", run(ints), codeInvalidRequest, other},
		{"nesting", nested, codeInvalidRequest, other},
		{"length beyond the message", append(bytes.Clone(head), 0xD2, 0, 1, 0, 0, 'x'), codeInvalidRequest, other},
		{"value cut", append(bytes.Clone(head), 0xC1, 0), codeInvalidRequest, other},
		{"unknown marker", append(bytes.Clone(head), 0xC7, 0xA0), codeInvalidRequest, other},
	}
}

// kindOf names a response; a FAILURE by its code.
func kindOf(msg any) string {
	switch m := msg.(type) {
	case *proto.Success:
		return "SUCCESS"
	case *proto.Ignored:
		return "IGNORED"
	case *proto.Failure:
		return m.Code
	default:
		return fmt.Sprintf("%T", msg)
	}
}

// TestRefusedMessage_LeavesTheSessionFailed sends each refused RUN in the
// pipelines drivers send, in one write, at every kind of version, and goes on with
// the same connection after RESET.
func TestRefusedMessage_LeavesTheSessionFailed(t *testing.T) {
	testfw.Begin(t)
	pull, discard := &proto.Pull{N: -1, QID: -1}, &proto.Discard{N: -1, QID: -1}
	begin := &proto.Begin{Extra: map[string]any{}}
	create := &proto.Run{Query: "CREATE (:Refused)", Parameters: map[string]any{}, Extra: map[string]any{}}
	refused := struct{}{} // stands for the refused RUN, whose answer is its code
	const no = "its code"
	pipelines := []struct {
		name string
		send []any
		want []string
	}{
		{"RUN+PULL", []any{refused, pull}, []string{no, "IGNORED"}},
		{"RUN+DISCARD", []any{refused, discard}, []string{no, "IGNORED"}},
		{"BEGIN+RUN+PULL", []any{begin, refused, pull}, []string{"SUCCESS", no, "IGNORED"}},
		{"RUN+PULL+COMMIT", []any{begin, create, pull, refused, pull, &proto.Commit{}},
			[]string{"SUCCESS", "SUCCESS", "SUCCESS", no, "IGNORED", "IGNORED"}},
		{"RUN+PULL twice", []any{refused, pull, refused, pull}, []string{no, "IGNORED", "IGNORED", "IGNORED"}},
	}
	for _, r := range refusedRuns(t) {
		srv, addr := startTestServerHandle(t, r.opts)
		for _, v := range [][2]uint8{{4, 4}, {5, 0}, {5, 1}, {5, 4}, {5, 6}} {
			c := openReady(t, addr, v[0], v[1])
			for _, p := range pipelines {
				at := fmt.Sprintf("Bolt %d.%d, %s, %s", v[0], v[1], r.name, p.name)
				var wire bytes.Buffer
				w := proto.NewChunkedWriter(&wire)
				for i, m := range p.send {
					if m == refused && r.name == "pool, arriving" && i > 0 && p.send[0] == any(begin) {
						// While it arrives this message takes the whole pool, and a
						// request before it may be the one refused. It is sent apart.
						if _, err := c.conn.Write(wire.Bytes()); err != nil {
							t.Fatal(err)
						}
						wire.Reset()
						for range i {
							c.recvSuccess(t)
						}
						p.want = p.want[i:]
					}
					raw := r.raw
					if m != refused {
						raw = encoded(t, m)
					}
					if err := w.WriteMessage(raw); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := c.conn.Write(wire.Bytes()); err != nil {
					t.Fatalf("%s: %v", at, err)
				}
				for i, want := range p.want {
					if want == no {
						want = r.code
					}
					raw, err := c.cr.ReadMessage()
					if err != nil {
						t.Fatalf("%s: response %d: %v, want %s", at, i, err, want)
					}
					msg, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(raw)))
					if err != nil {
						t.Fatal(err)
					}
					if got := kindOf(msg); got != want {
						t.Fatalf("%s: response %d is %s, want %s", at, i, got, want)
					}
				}
				// The refusal, not the RESET, ends the transaction.
				if n := len(srv.Transactions()); n != 0 {
					t.Errorf("%s: %d transactions open after the refusal", at, n)
				}
				c.sendRequest(t, &proto.Reset{})
				c.recvSuccess(t)
				c.run(t, "MATCH (n:Refused) RETURN count(n) AS n", nil)
				if rows, _ := c.pullAll(t); len(rows) != 1 || rows[0][0] != int64(0) {
					t.Errorf("%s: nodes of the rolled-back transaction: %v", at, rows)
				}
			}
			c.close(t)
		}
		waitInboundFree(t, srv, refusalPool)
	}
}

// acceptCounter counts the connections it accepted.
type acceptCounter struct {
	net.Listener
	n atomic.Int64
}

func (l *acceptCounter) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

// TestRefusedMessage_DriverRetriesOnTheSameConnection fills the pool from another
// connection, so that the first attempt of a managed transaction of the official
// driver is refused, and empties it before the second: that one succeeds, on the
// connection of the first.
func TestRefusedMessage_DriverRetriesOnTheSameConnection(t *testing.T) {
	testfw.Begin(t)
	// The text needs 812 KiB while it arrives, more than fits beside the open result.
	const pool = 1400 << 10
	srv, err := server.NewServer(newEngine(t), server.Options{Auth: server.NoAuthHandler{}, MaxInboundDecodeBytes: pool})
	if err != nil {
		t.Fatal(err)
	}
	ln := &acceptCounter{Listener: listen(t)}
	serveCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(serveCtx, ln) }()
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	driver, err := neo4j.NewDriverWithContext("bolt://"+addr, neo4j.NoAuth(), func(c *config.Config) { c.MaxConnectionPoolSize = 1 })
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.VerifyConnectivity(ctx); err != nil {
		t.Fatal(err)
	}
	holder := openReady(t, addr, 5, 4)
	holder.run(t, "UNWIND range(1, 100) AS i RETURN i, size($s) AS n", map[string]any{"s": strings.Repeat("x", 300<<10)})
	before := ln.n.Load()

	text := strings.Repeat("y", 300<<10)
	attempts := 0
	session := driver.NewSession(ctx, neo4j.SessionConfig{})
	got, err := session.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		attempts++
		if attempts == 2 {
			_ = holder.conn.Close()
			waitInboundFree(t, srv, pool)
		}
		res, err := tx.Run(ctx, "CREATE (n:Retried {len: size($s)}) RETURN n.len AS n", map[string]any{"s": text})
		if err != nil {
			return nil, err
		}
		rec, err := res.Single(ctx)
		if err != nil {
			return nil, err
		}
		return rec.Values[0], nil
	})
	if err != nil || got != int64(len(text)) {
		t.Errorf("the managed transaction: %v, %v", got, err)
	}
	if attempts != 2 {
		t.Errorf("%d attempts, want 2: one refused and one more", attempts)
	}
	if n := ln.n.Load() - before; n != 0 {
		t.Errorf("the driver opened %d further connections", n)
	}
	if err := session.Close(ctx); err != nil {
		t.Error(err)
	}
	if err := driver.Close(ctx); err != nil {
		t.Error(err)
	}
	stop()
	if err := waitServe(t, done); err != nil {
		t.Error(err)
	}
}
