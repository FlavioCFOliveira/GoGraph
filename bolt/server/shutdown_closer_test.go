package server_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestServerShutdown_TearsDownOwnedCloser proves the bolt.Server adoption of
// the composed store.DB closer: a Server constructed with Options.Closer tears
// the whole durability stack down — in the crash-safe order — when Shutdown
// drains, leaving NO leaked engine goroutine (goleak) and a closed WAL
// (a subsequent Append is rejected).
//
// Before this change Server.Shutdown drained connections only and never touched
// the store and WAL, so the store's goroutines outlived the server. The assertion is that Shutdown now teardowns the owned closer.
//
// Not parallel: goleak.IgnoreCurrent snapshots the goroutine set at call time,
// so a parallel sibling's in-flight goroutines would pollute the snapshot. The
// snapshot is taken BEFORE the store is opened, so the engine's
// goroutines are in-scope for the leak check: if Shutdown failed to stop
// them, the VerifyNone below would fail.
func TestServerShutdown_TearsDownOwnedCloser(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	// Full durable stack: a paged store, whose engine owns the WAL and its
	// own goroutines (checkpointer, evictor, purge, ...), and a Cypher engine
	// over it. The store's composed DB is handed to the server as its Closer.
	o, err := store.Open(t.TempDir(), store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { // close before the directory is removed (rmp #3095)
		if err := o.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	eng := cypher.NewEngineWithOpened(o)
	wlog := o.WAL()
	db := o.DB

	srv, err := server.NewServer(eng, server.Options{
		ConnTimeout: 5 * time.Second,
		Auth:        server.NoAuthHandler{},
		Closer:      db,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	addr := startServeBackground(t, srv)

	// Drive one real authenticated write so the engine/store/WAL path is live
	// and the engine has committed frames.
	c := newBoltTestClient(t, addr)
	c.negotiate(t)
	c.hello(t)
	c.run(t, `CREATE (a:Person {name: 'alice'})-[:KNOWS]->(b:Person {name: 'bob'})`, nil)
	c.pullAll(t)
	c.goodbye(t)
	c.close(t)

	// Graceful shutdown: drains the (now-idle) connection set, then closes the
	// owned store.DB — running the paged engine's shutdown.
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// The WAL is closed by the owned closer: a subsequent append is rejected.
	if err := wlog.Append([]byte("after-shutdown")); !errors.Is(err, wal.ErrWriterClosed) {
		t.Fatalf("wal.Append after Shutdown = %v; want wal.ErrWriterClosed", err)
	}
	// goleak.VerifyNone (deferred) confirms the engine's goroutines are gone.
}

// startServeBackground starts srv.Serve on a fresh 127.0.0.1 listener in a
// background goroutine and returns the dial address. A t.Cleanup drains the
// Serve goroutine so the test binary's goleak gate stays clean even if the test
// fails before Shutdown.
func startServeBackground(t *testing.T, srv *server.Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	serveCtx, serveCancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(serveCtx, ln) }()
	t.Cleanup(func() {
		serveCancel()
		select {
		case err := <-serveErr:
			if err != nil {
				t.Errorf("Serve returned %v at teardown, want nil", err)
			}
		case <-time.After(5 * time.Second):
		}
	})
	// Give the accept loop a moment to enter Accept.
	time.Sleep(10 * time.Millisecond)
	return addr
}
