package undo

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPacedWritersEndWithTheWorker: the writers that wait are let go when the worker ends, none waits
// for a worker that has ended, and one goes on by itself after two passes that purge nothing.
func TestPacedWritersEndWithTheWorker(t *testing.T) {
	testfw.Begin(t)
	status, err := mvcc.NewCommitStatus(mvcc.CommitStatusConfig{Streams: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer status.Close()
	p := &Purger{
		s:     &Store{spaceLimit: 1}, // half of nothing is used
		clock: new(mvcc.Clock), horizon: new(mvcc.Horizon), status: status,
		wake: make(chan struct{}, 1),
	}
	p.clock.PublishCommitTS(p.clock.NextCommitTS()) // which no pass has come to
	p.running.Store(true)
	wait := func() chan error {
		out := make(chan error, 1)
		go func() { out <- p.park(context.Background()) }()
		for end := time.Now().Add(30 * time.Second); p.waiting.Load() != 1; time.Sleep(20 * time.Microsecond) {
			if time.Now().After(end) {
				t.Fatal("the writer does not wait")
			}
		}
		return out
	}
	ended := func(out chan error, what string) {
		t.Helper()
		select {
		case err := <-out:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the writer still waits", what)
		}
		if n := p.waiting.Load(); n != 0 {
			t.Fatalf("%s: %d writers in the list", what, n)
		}
	}

	out := wait()
	p.freePaced()
	if p.waiting.Load() != 1 {
		t.Fatal("the writer was let go although purge is behind")
	}
	p.reached.Add(2)
	p.freePaced()
	ended(out, "two passes that purge nothing")

	out = wait()
	p.reached.Add(2)
	p.txs.Add(1)
	p.freePaced()
	if p.waiting.Load() != 1 {
		t.Fatal("the writer was let go although purge moves on")
	}
	p.running.Store(false)
	p.freePaced()
	ended(out, "the end of the worker")
	ended(func() chan error { o := make(chan error, 1); o <- p.park(context.Background()); return o }(), "no worker")
}
