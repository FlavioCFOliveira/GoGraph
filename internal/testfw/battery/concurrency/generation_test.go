package concurrency

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/generation"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// genRun is the shared state of one Publisher run.
type genRun struct {
	p            *generation.Publisher[float64]
	pool         []*csr.CSR[float64]
	known        map[*csr.CSR[float64]]bool // read-only once the run starts
	closeStarted atomic.Bool
	closeDone    atomic.Bool
	anyPublished atomic.Bool
	published    [][]*generation.Generation[float64] // goroutine i writes only [i]
}

// read is one reader operation: Acquire, check, read, Release, check.
func (s *genRun) read() error {
	done := s.closeDone.Load()
	gen := s.p.Acquire()
	if gen == nil {
		if !s.closeStarted.Load() {
			return errors.New("Acquire returned nil before Close started")
		}
		return nil
	}
	if done {
		s.p.Release(gen)
		return errors.New("Acquire returned a generation after Close returned")
	}
	c := gen.CSR()
	if !s.known[c] {
		s.p.Release(gen)
		return errors.New("Acquire returned a generation holding a CSR that was never published")
	}
	if rc := gen.Refcount(); rc < 1 {
		s.p.Release(gen)
		return fmt.Errorf("refcount %d while the generation is held", rc)
	}
	_ = c.Size() // a read of the held snapshot, checked by the race detector
	s.p.Release(gen)
	if rc := gen.Refcount(); rc < 0 {
		return fmt.Errorf("refcount %d after Release", rc)
	}
	return nil
}

func (s *genRun) reader(_ context.Context, g *stress.Goroutine) error {
	for range g.Ops {
		if g.Stopped() {
			return nil
		}
		if err := s.read(); err != nil {
			return err
		}
	}
	return nil
}

func (s *genRun) publisher(_ context.Context, g *stress.Goroutine) error {
	var mine []*generation.Generation[float64]
	defer func() { s.published[g.Index] = mine }()
	for range g.Ops {
		if g.Stopped() {
			return nil
		}
		done := s.closeDone.Load()
		c := s.pool[g.Rand.IntN(len(s.pool))]
		gen, err := s.p.Publish(c)
		switch {
		case err == nil:
			if done {
				return errors.New("Publish succeeded after Close returned")
			}
			if gen == nil || gen.CSR() != c {
				return errors.New("Publish returned a generation not holding the published CSR")
			}
			mine = append(mine, gen)
			s.anyPublished.Store(true)
		case errors.Is(err, generation.ErrClosed):
			if !s.closeStarted.Load() {
				return errors.New("Publish returned ErrClosed before Close started")
			}
		default:
			return fmt.Errorf("Publish: %w", err)
		}
	}
	return nil
}

// closer reads for half its operations, closes the publisher once a generation
// was published, then keeps reading to check the post-close contract.
func (s *genRun) closer(_ context.Context, g *stress.Goroutine) error {
	for i := range g.Ops {
		if g.Stopped() {
			return nil
		}
		if i == g.Ops/2 {
			for !s.anyPublished.Load() {
				if g.Stopped() {
					return nil
				}
				runtime.Gosched()
			}
			s.closeStarted.Store(true)
			s.p.Close()
			s.closeDone.Store(true)
		}
		if err := s.read(); err != nil {
			return err
		}
	}
	return nil
}

// TestPublisherPinPublishClose runs concurrent Acquire/Release, Publish and
// Close on one generation.Publisher at every level. Goroutines run, in
// round-robin order, reader, publisher, closer, reader; level 1 has a reader
// only and the test closes the publisher afterwards. Afterwards every
// generation's refcount must be zero, Acquire must return nil and Publish
// ErrClosed.
func TestPublisherPinPublishClose(t *testing.T) {
	env := testfw.Begin(t)
	ops := testfw.AtLeast(env.Rand(), 2000)
	for _, level := range stress.Levels(env) {
		t.Run(fmt.Sprintf("level=%d", level), func(t *testing.T) {
			env := testfw.Begin(t)
			s := &genRun{known: map[*csr.CSR[float64]]bool{}, published: make([][]*generation.Generation[float64], level)}
			for i := range 6 {
				a := adjlist.New[int, float64](adjlist.Config{})
				for e := range i + 1 {
					if err := a.AddEdge(e, e+1, 1); err != nil {
						t.Fatalf("AddEdge: %v", err)
					}
				}
				c := csr.BuildFromAdjList(a)
				s.pool = append(s.pool, c)
				s.known[c] = true
			}
			s.p = generation.New(s.pool[0])
			initial := s.p.Current()
			stress.Run(t, env, stress.Config{
				Workers: []stress.Worker{s.reader, s.publisher, s.closer, s.reader},
				Ops:     ops,
				Levels:  []int{level},
			})
			s.p.Close() // idempotent; the only Close at level 1
			if gen := s.p.Acquire(); gen != nil {
				s.p.Release(gen)
				t.Fatal("Acquire returned a generation after Close")
			}
			if _, err := s.p.Publish(s.pool[0]); !errors.Is(err, generation.ErrClosed) {
				t.Fatalf("Publish after Close: %v, want ErrClosed", err)
			}
			gens := []*generation.Generation[float64]{initial}
			for _, mine := range s.published {
				gens = append(gens, mine...)
			}
			if level >= 2 && len(gens) == 1 {
				t.Fatal("no generation was published: the run proves nothing about concurrent publication")
			}
			for i, gen := range gens {
				if rc := gen.Refcount(); rc != 0 {
					t.Fatalf("generation %d of %d has refcount %d after every reader finished", i, len(gens), rc)
				}
			}
		})
	}
}
