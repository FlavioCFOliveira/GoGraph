package server_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// logSize counts what is written to a log.
type logSize struct {
	mu             sync.Mutex
	records, bytes int
}

func (l *logSize) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records++
	l.bytes += len(p)
	return len(p), nil
}

// allButEve admits every client but eve.
type allButEve struct{}

func (allButEve) Authenticate(_, principal, _ string) (server.Identity, error) {
	if principal == "eve" {
		return server.Identity{}, server.ErrAuthFailed
	}
	return server.Identity{Principal: principal}, nil
}

// malformedWire is a chunked message whose only byte is no structure.
var malformedWire = []byte{0, 1, 0xFF, 0, 0}

// TestClientsCannotFillTheLog_4129 repeats, as fast as they are answered, the things a client
// can do that the server logs. The log stays within a fixed number of records of a fixed size.
func TestClientsCannotFillTheLog_4129(t *testing.T) {
	testfw.Begin(t)
	const (
		conns = 200
		// 64 records of each kind, and 1 more each second.
		burst = 64
	)
	// drain reads what the server still sends until it closes the connection.
	drain := func(c *boltTestClient) {
		_, _ = io.Copy(io.Discard, c.conn) // a reset is an end too
		_ = c.conn.Close()
	}
	name := strings.Repeat("a", 8<<10)
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, addr string)
	}{
		{"malformed before the login", func(t *testing.T, addr string) {
			for range conns {
				c := newBoltTestClient(t, addr)
				c.negotiate(t)
				// The server can close first, and then both fail.
				_, _ = c.conn.Write(bytes.Repeat(malformedWire, 10))
				_ = c.conn.(*net.TCPConn).CloseWrite()
				drain(c)
			}
		}},
		{"malformed after the login", func(t *testing.T, addr string) {
			c := openReady(t, addr, 5, 0)
			go func() { _, _ = c.conn.Write(bytes.Repeat(malformedWire, 10*conns)) }()
			for range 10 * conns {
				if _, err := c.cr.ReadMessage(); err != nil {
					t.Fatal(err)
				}
			}
			c.close(t)
		}},
		{"no Bolt at all", func(t *testing.T, addr string) {
			for range conns {
				nc, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = nc.Write(make([]byte, 20))
				_, _ = io.Copy(io.Discard, nc)
				_ = nc.Close()
			}
		}},
		{"wrong passwords", func(t *testing.T, addr string) {
			for range conns {
				c := newBoltTestClient(t, addr)
				c.negotiate(t)
				c.sendRequest(t, &proto.Hello{Extra: map[string]any{"scheme": "basic", "principal": "eve", "credentials": "x"}})
				c.recvFailure(t)
				drain(c)
			}
		}},
		{"statements with a long unknown name", func(t *testing.T, addr string) {
			c := openReady(t, addr, 5, 0)
			for range conns {
				c.sendRequest(t, &proto.Run{Query: "RETURN " + name, Parameters: map[string]any{}, Extra: map[string]any{}})
				c.recvFailure(t)
				c.sendRequest(t, &proto.Reset{})
				c.recvSuccess(t)
			}
			c.close(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &logSize{}
			addr := startTestServer(t, server.Options{Auth: allButEve{}, Logger: slog.New(slog.NewTextHandler(log, nil))})
			start := time.Now()
			tc.do(t, addr)
			log.mu.Lock()
			defer log.mu.Unlock()
			most := 2*burst + 2*int(time.Since(start)/time.Second) + 5 // two kinds, and the start of the server
			if log.records > most || log.bytes > most*2048 {
				t.Errorf("%d records of %d bytes together, want at most %d of 2 KiB each", log.records, log.bytes, most)
			}
			if log.records < burst {
				t.Errorf("only %d records", log.records)
			}
		})
	}
}

// TestMalformedBeforeLogin_4129: before the login, where the states of Bolt allow one message
// alone, a malformed one is answered and ends the connection.
func TestMalformedBeforeLogin_4129(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	hello := &proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}}
	for _, state := range []string{"NEGOTIATION", "AUTHENTICATION", "after LOGOFF"} {
		t.Run(state, func(t *testing.T) {
			var c *boltTestClient
			if state == "after LOGOFF" {
				c = openReady(t, addr, 5, 4)
				c.sendRequest(t, &proto.Logoff{})
				c.recvSuccess(t)
			} else {
				c = newBoltTestClient(t, addr)
				c.negotiateVersion(t, 5, 4)
			}
			defer c.close(t)
			if state == "AUTHENTICATION" {
				c.sendRequest(t, hello)
				c.recvSuccess(t)
			}
			if _, err := c.conn.Write(malformedWire); err != nil {
				t.Fatal(err)
			}
			if f := c.recvFailure(t); f.Code != codeInvalidRequest {
				t.Errorf("FAILURE %q, want %q", f.Code, codeInvalidRequest)
			}
			if err := c.conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.cr.ReadMessage(); !errors.Is(err, io.EOF) {
				t.Errorf("after the FAILURE: %s, want the end of the connection", fmt.Sprint(err))
			}
		})
	}
}
