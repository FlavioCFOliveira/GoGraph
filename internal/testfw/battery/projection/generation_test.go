package projection_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/generation"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// genCSR returns a small random weighted CSR whose arc count is size, so a
// reader can tell which publication it holds.
func genCSR(r *rand.Rand, size int) *csr.CSR[int64] {
	return randomCSR(r, 16, size, func(r *rand.Rand) int64 { return r.Int64() })
}

// TestGenerationStress: at every published concurrency level, readers,
// publishers and one closer share a Publisher. A reader that acquires a
// generation sees a refcount of at least one and a well-formed CSR until it
// releases it; Acquire returns nil only once Close has begun; Publish fails
// only with ErrClosed, and only after Close has begun. After the level,
// Acquire returns nil and Publish returns ErrClosed.
func TestGenerationStress(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, level := range stress.Levels(env) {
		pub := generation.New(genCSR(r, 8))
		var closing atomic.Bool
		var acquired, published atomic.Int64
		pubCSRs := make([]*csr.CSR[int64], 64)
		for i := range pubCSRs {
			pubCSRs[i] = genCSR(r, 1+i%32)
		}
		reader := func(_ context.Context, g *stress.Goroutine) error {
			for range g.Ops {
				if g.Stopped() {
					return nil
				}
				gen := pub.Acquire()
				if gen == nil {
					if !closing.Load() {
						return errors.New("Acquire returned nil before Close")
					}
					return nil
				}
				if rc := gen.Refcount(); rc < 1 {
					pub.Release(gen)
					return fmt.Errorf("a held generation has refcount %d", rc)
				}
				if err := gen.CSR().Validate(); err != nil {
					pub.Release(gen)
					return fmt.Errorf("a held generation's CSR: %w", err)
				}
				pub.Release(gen)
				acquired.Add(1)
			}
			return nil
		}
		publisher := func(_ context.Context, g *stress.Goroutine) error {
			for i := range g.Ops {
				if g.Stopped() {
					return nil
				}
				if _, err := pub.Publish(pubCSRs[(g.Index+i)%len(pubCSRs)]); err != nil {
					if errors.Is(err, generation.ErrClosed) && closing.Load() {
						return nil
					}
					return fmt.Errorf("Publish: %w", err)
				}
				published.Add(1)
			}
			return nil
		}
		closer := func(ctx context.Context, g *stress.Goroutine) error {
			if err := reader(ctx, g); err != nil {
				return err
			}
			closing.Store(true)
			pub.Close()
			return nil
		}
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{reader, publisher, reader, closer},
			Ops:     testfw.AtLeast(r, 4000),
			Levels:  []int{level},
		})
		if !closing.Load() {
			closing.Store(true)
			pub.Close()
		}
		if gen := pub.Acquire(); gen != nil {
			t.Fatalf("level %d: Acquire after Close returned a generation", level)
		}
		if _, err := pub.Publish(genCSR(r, 4)); !errors.Is(err, generation.ErrClosed) {
			t.Fatalf("level %d: Publish after Close: %v, want ErrClosed", level, err)
		}
		pub.Close()
		env.Logf("level %d: %d acquisitions, %d publications", level, acquired.Load(), published.Load())
	}
}

// TestGenerationErrors: PublishWithDrain while the previous generation is
// held returns ErrDrainTimeout after its timeout, and succeeds once the
// holder releases; an unpinned publisher refuses PublishPinned and a pinned
// one Publish and PublishWithDrain, with ErrPinMismatch; PublishPinned at the
// build snapshot of a store succeeds; both refuse with ErrClosed after Close.
func TestGenerationErrors(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()

	pub := generation.New(genCSR(r, 4))
	held := pub.Acquire()
	if _, err := pub.PublishWithDrain(genCSR(r, 5), 20*time.Millisecond); !errors.Is(err, generation.ErrDrainTimeout) {
		t.Fatalf("PublishWithDrain while held: %v, want ErrDrainTimeout", err)
	}
	pub.Release(held)
	held = pub.Acquire()
	done := make(chan error, 1)
	next := genCSR(r, 6)
	go func() {
		_, err := pub.PublishWithDrain(next, 0)
		done <- err
	}()
	time.Sleep(5 * time.Millisecond)
	pub.Release(held)
	if err := <-done; err != nil {
		t.Fatalf("PublishWithDrain once released: %v", err)
	}
	if _, err := pub.PublishPinned(genCSR(r, 7), 1); !errors.Is(err, generation.ErrPinMismatch) {
		t.Fatalf("PublishPinned on an unpinned publisher: %v, want ErrPinMismatch", err)
	}
	pub.Close()
	if _, err := pub.Publish(genCSR(r, 8)); !errors.Is(err, generation.ErrClosed) {
		t.Fatalf("Publish after Close: %v, want ErrClosed", err)
	}

	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	p := pin(t, g)
	ts := p.snap.StartTS()
	pinnedPub := generation.NewPinned(genCSR(r, 4), g.Components().Horizon, ts)
	if _, err := pinnedPub.Publish(genCSR(r, 5)); !errors.Is(err, generation.ErrPinMismatch) {
		t.Fatalf("Publish on a pinned publisher: %v, want ErrPinMismatch", err)
	}
	if _, err := pinnedPub.PublishWithDrain(genCSR(r, 5), time.Second); !errors.Is(err, generation.ErrPinMismatch) {
		t.Fatalf("PublishWithDrain on a pinned publisher: %v, want ErrPinMismatch", err)
	}
	if _, err := pinnedPub.PublishPinned(genCSR(r, 6), ts); err != nil {
		t.Fatalf("PublishPinned at the build snapshot: %v", err)
	}
	pinnedPub.Close()
	if _, err := pinnedPub.PublishPinned(genCSR(r, 7), ts); !errors.Is(err, generation.ErrClosed) {
		t.Fatalf("PublishPinned after Close: %v, want ErrClosed", err)
	}
	p.done()
	closeStore(ctx, t, s)
}
