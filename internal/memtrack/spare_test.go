package memtrack

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSpare: spare memory is bounded, is given up before a statement is refused memory that it
// needs, and is no part of its peak.
func TestSpare(t *testing.T) {
	testfw.Begin(t)
	const unit = 1 << 20
	p := NewPool(0)
	_, s := begin(t, p, 0, 0, 8*unit)
	sp := NewSpare(s, 100*unit, 4)
	held := int64(0)
	sp.OnGiveUp(func() { sp.Release(held); held = 0 })
	if sp.Grow(2*unit + 1) {
		t.Error("more than a quarter of the limit was granted")
	}
	if !sp.Grow(2 * unit) {
		t.Fatal("a quarter of the limit was refused")
	}
	held = 2 * unit
	if s.Used() != 2*unit || s.Refused() != nil {
		t.Errorf("used %d, refusal %v", s.Used(), s.Refused())
	}
	var l Local
	l.Bind(s)
	if err := l.Grow(7 * unit); err != nil {
		t.Errorf("the statement was refused memory that spare memory held: %v", err)
	}
	if held != 0 || sp.Used() != 0 || sp.Grow(1) {
		t.Errorf("%d bytes held after the memory was given up, %d counted", held, sp.Used())
	}
	sp.OnGiveUp(func() { t.Error("called after the memory was given up") })
	if err := l.Grow(2 * unit); !errors.Is(err, ErrStatementExceeded) {
		t.Errorf("9 MiB of 8: %v", err)
	}
	if peak, _ := s.Finish(); peak != 7*unit {
		t.Errorf("peak %d, want that of the needed memory, %d", peak, 7*unit)
	}
	if p.Used() != 0 {
		t.Errorf("%d bytes of the pool are still reserved", p.Used())
	}
	sp.Release(0)

	free := NewSpare(nil, unit, 4)
	if !free.Grow(unit) || free.Grow(1) {
		t.Error("without an account the limit alone holds")
	}
}

// TestSparePool: spare memory leaves half of the pool to others.
func TestSparePool(t *testing.T) {
	testfw.Begin(t)
	p := NewPool(1000)
	_, s := begin(t, p, 0, 0, 0)
	defer s.Close()
	sp := NewSpare(s, 1000, 1)
	if sp.Grow(501) || !sp.Grow(500) || sp.Grow(1) {
		t.Errorf("%d of a pool of 1000 granted, want 500", sp.Used())
	}
	sp.Release(500)
	if p.Used() != 0 {
		t.Errorf("%d bytes reserved after the release", p.Used())
	}
}

// TestSpareConcurrent: of many draws that are refused at once, each finds the memory that was given
// up, so none fails that fits.
func TestSpareConcurrent(t *testing.T) {
	testfw.Begin(t)
	const draws, each = 8, 1 << 20
	for range 50 {
		p := NewPool(0)
		_, s := begin(t, p, 0, 0, draws*each)
		sp := NewSpare(s, draws*each, 2)
		var mu sync.Mutex
		held := int64(0)
		sp.OnGiveUp(func() {
			mu.Lock()
			defer mu.Unlock()
			sp.Release(held)
			held = 0
		})
		if !sp.Grow(4 * each) {
			t.Fatal("refused")
		}
		held = 4 * each
		var wg sync.WaitGroup
		for range draws {
			wg.Go(func() {
				var l Local
				l.Bind(s)
				if err := l.Grow(each); err != nil {
					t.Errorf("a draw that fits was refused: %v", err)
				}
			})
		}
		wg.Wait()
		s.Close()
	}
}

// holdSpare makes a statement of p that holds n spare bytes, and returns how to see what is left.
func holdSpare(t *testing.T, p *Pool, n int64) (s *Stmt, sp *Spare) {
	t.Helper()
	_, s = begin(t, p, 0, 0, 0)
	sp = NewSpare(s, n, 1)
	sp.OnGiveUp(func() { sp.Release(sp.Used()) })
	if !sp.Grow(n) {
		t.Fatalf("%d spare bytes were refused", n)
	}
	return s, sp
}

// TestSpareCostsOthersNothing: a draw, an admission with and without a wait, and a reservation of
// metadata that need more than the spare memory of other statements leaves get it back.
func TestSpareCostsOthersNothing(t *testing.T) {
	testfw.Begin(t)
	const total, spare, need = 1000, 400, 700
	for name, take := range map[string]func(t *testing.T, b *Budget) error{
		"draw": func(t *testing.T, b *Budget) error {
			_, s := begin(t, b.Pool(), 0, 0, 0)
			defer s.Close()
			_, err := s.grab(need, need)
			return err
		},
		"optional draw": func(t *testing.T, b *Budget) error {
			_, s := begin(t, b.Pool(), 0, 0, 0)
			defer s.Close()
			if !s.tryGrab(need) {
				return ErrPoolExhausted
			}
			return nil
		},
		"admission that may not wait": func(_ *testing.T, b *Budget) error {
			_, s, err := b.Pool().Begin(context.Background(), need, -1, 0)
			if err == nil {
				s.Close()
			}
			return err
		},
		"admission": func(t *testing.T, b *Budget) error {
			_, s, err := b.Pool().Begin(context.Background(), need, time.Second, 0)
			if err == nil {
				if s.AdmissionWait() > 500*time.Millisecond {
					t.Errorf("waited %v", s.AdmissionWait())
				}
				s.Close()
			}
			return err
		},
		"metadata": func(_ *testing.T, b *Budget) error {
			a, err := b.Account("test")
			if err != nil {
				return err
			}
			defer a.Release(need)
			return a.Reserve(need)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, err := NewBudget(total+1, 1)
			if err != nil {
				t.Fatal(err)
			}
			s, sp := holdSpare(t, b.Pool(), spare)
			if err := take(t, b); err != nil {
				t.Errorf("%d of %d bytes: %v", need, total, err)
			}
			if sp.Used() != 0 || s.Used() != 0 || s.Refused() != nil || b.Pool().Refused() != 0 {
				t.Errorf("%d spare bytes left, %d used, refusals %v and %d", sp.Used(), s.Used(), s.Refused(), b.Pool().Refused())
			}
			s.Close()
			if b.Pool().Used() != 0 {
				t.Errorf("%d bytes are still reserved", b.Pool().Used())
			}
		})
	}
}

// TestNoSpareWhileOneWaits: a statement that waits for memory that is needed elsewhere gets what is
// freed; no spare takes it first.
func TestNoSpareWhileOneWaits(t *testing.T) {
	testfw.Begin(t)
	p := NewPool(1000)
	_, busy := begin(t, p, 450, 0, 0) // less than half: a spare would find room
	_, s := begin(t, p, 0, 0, 0)
	defer s.Close()
	admitted := make(chan error, 1)
	go func() {
		_, w, err := p.Begin(context.Background(), 600, time.Minute, 0)
		if err == nil {
			w.Close()
		}
		admitted <- err
	}()
	for p.Waiting() == 0 {
		time.Sleep(time.Millisecond)
	}
	sp := NewSpare(s, 1000, 1)
	if sp.Grow(1) {
		t.Error("a spare took memory while a statement waits")
	}
	busy.Close()
	if err := <-admitted; err != nil {
		t.Error(err)
	}
	if !sp.Grow(1) {
		t.Error("nobody waits, and the spare is refused")
	}
	claimed := p.reclaim()
	sp = NewSpare(s, 1000, 1)
	if sp.Grow(1) {
		t.Error("a spare took memory that was freed for another")
	}
	claimed()
	if !sp.Grow(1) {
		t.Error("the reclaim is over, and the spare is refused")
	}
	if n := len(p.spares.list); n != 1 {
		t.Errorf("%d spares are registered, want 1", n)
	}
	s.Close()
	if n := len(p.spares.list); n != 0 {
		t.Errorf("%d spares are registered after the end of the statement", n)
	}
}

// TestSpareReclaimedByMany: statements keep spare memory, draw what they need, are admitted and end, all
// at once. Their needs fit together, so none is refused.
func TestSpareReclaimedByMany(t *testing.T) {
	testfw.Begin(t)
	const workers, need, rounds = 8, 1 << 20, 300
	p := NewPool(2 * workers * need) // one need admitted and one drawn by each
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range rounds {
				_, s, err := p.Begin(context.Background(), need, -1, 0)
				if err != nil {
					t.Errorf("admission: %v", err)
					return
				}
				var mu sync.Mutex // the lock of the owner
				held := int64(0)
				sp := NewSpare(s, 8*need, 1)
				sp.OnGiveUp(func() {
					mu.Lock()
					defer mu.Unlock()
					sp.Release(held)
					held = 0
				})
				for range 20 {
					mu.Lock()
					if sp.Grow(need / 2) {
						held += need / 2
					}
					mu.Unlock()
				}
				var l Local
				l.Bind(s)
				if err := l.Grow(2 * need); err != nil {
					t.Errorf("a draw that fits: %v", err)
				}
				l.Close()
				s.Close()
			}
		})
	}
	wg.Wait()
	if p.Used() != 0 || len(p.spares.list) != 0 || p.spares.claims.Load() != 0 {
		t.Errorf("%d bytes, %d spares and %d claims are left", p.Used(), len(p.spares.list), p.spares.claims.Load())
	}
}
