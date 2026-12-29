package server_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// logText keeps what is written to a log.
type logText struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *logText) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logText) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.text.String(), s)
}

// brokenBackend refuses eve, and has lost its backend for bob.
type brokenBackend struct{}

func (brokenBackend) Authenticate(_, principal, _ string) (server.Identity, error) {
	switch principal {
	case "eve":
		return server.Identity{}, server.ErrAuthFailed
	case "bob":
		return server.Identity{}, errors.New("LDAP backend unreachable")
	}
	return server.Identity{Principal: principal}, nil
}

// TestFloodHidesNoServerFault_4141: a client that repeats what it can do wrong at will does not keep
// the cause of a server fault out of the log, the only place that has it.
func TestFloodHidesNoServerFault_4141(t *testing.T) {
	testfw.Begin(t)
	const (
		times = 80 // more than the burst of 64
		batch = "CALL { RETURN date('x') AS d } IN TRANSACTIONS RETURN d"
	)
	refusedLogin := func(t *testing.T, addr, who string) {
		t.Helper()
		c := newBoltTestClient(t, addr)
		defer c.close(t)
		c.negotiate(t)
		c.sendRequest(t, &proto.Hello{Extra: map[string]any{"scheme": "basic", "principal": who, "credentials": "x"}})
		c.recvFailure(t)
	}
	failing := func(t *testing.T, addr, query string, times int) {
		t.Helper()
		c := newBoltTestClient(t, addr)
		defer c.close(t)
		c.negotiate(t)
		c.sendRequest(t, &proto.Hello{Extra: map[string]any{"scheme": "basic", "principal": "alice", "credentials": "x"}})
		c.recvSuccess(t)
		for range times {
			c.sendRequest(t, &proto.Run{Query: query, Parameters: map[string]any{}, Extra: map[string]any{}})
			if _, ok := c.recvResponse(t).(*proto.Failure); !ok {
				c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
				c.recvFailure(t)
			}
			c.sendRequest(t, &proto.Reset{})
			c.recvSuccess(t)
		}
	}
	for _, tc := range []struct {
		name          string
		flood, victim func(t *testing.T, addr string)
		cause         string
	}{
		{
			"wrong passwords",
			func(t *testing.T, addr string) {
				for range times {
					refusedLogin(t, addr, "eve")
				}
			},
			func(t *testing.T, addr string) { refusedLogin(t, addr, "bob") },
			"LDAP backend unreachable",
		},
		{
			"CALL IN TRANSACTIONS",
			func(t *testing.T, addr string) { failing(t, addr, batch, times) },
			func(t *testing.T, addr string) {
				failing(t, addr, "CALL { RETURN boltboom() AS d } IN TRANSACTIONS RETURN d", 1)
			},
			"boltboom",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			log := &logText{}
			addr := startTestServer(t, server.Options{Auth: brokenBackend{}, Logger: slog.New(slog.NewTextHandler(log, nil))})
			tc.flood(t, addr)
			tc.victim(t, addr)
			if !log.has(tc.cause) {
				t.Errorf("the log does not say %q", tc.cause)
			}
		})
	}
}
