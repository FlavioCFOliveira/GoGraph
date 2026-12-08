package contention

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/sim"
)

// holdConnections opens n connections to srv at once, completes every
// handshake while all of them stay open, then closes them; it returns how many
// were refused.
func holdConnections(t *testing.T, srv *sim.SimServer, n int) int {
	t.Helper()
	clients := make([]*sim.WireClient, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			c, err := srv.Dial()
			if err == nil {
				if err = c.Connect(context.Background()); err != nil {
					err = errors.Join(err, c.Close())
					c = nil
				}
			}
			clients[i], errs[i] = c, err
		})
	}
	wg.Wait()
	refused := 0
	for i, c := range clients {
		if errs[i] != nil {
			refused++
			continue
		}
		if err := c.Close(); err != nil {
			t.Errorf("close connection %d: %v", i, err)
		}
	}
	return refused
}

// TestSharedSimServerHoldsBeyondTopRung: the server every workload shares
// among its workers accepts more concurrent connections than the ladder's top
// rung (1024), where the server default refuses the 1025th. Without the cap,
// observatory/all.bench failed dst-concurrent-bolt at 1024 workers with
// "sim: handshake read: EOF" (rmp #3276).
func TestSharedSimServerHoldsBeyondTopRung(t *testing.T) {
	const top = 1024
	def, err := sim.NewSimServer(sim.SimEngineForServer(), clock.Real(), sim.WithLogger(sim.DiscardLogger()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := def.Close(); err != nil {
			t.Error(err)
		}
	}()
	if refused := holdConnections(t, def, top+1); refused != 1 {
		t.Fatalf("control: the default server refused %d of %d concurrent connections, want 1", refused, top+1)
	}
	srv, err := newSharedSimServer()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	}()
	if refused := holdConnections(t, srv, 2*top); refused != 0 {
		t.Fatalf("the shared server refused %d of %d concurrent connections", refused, 2*top)
	}
}
