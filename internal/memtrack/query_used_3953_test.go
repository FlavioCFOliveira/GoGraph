package memtrack

import (
	"context"
	"runtime"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestQueryUsedDuringAccountChange: query memory is what open statements hold.
// It was computed as the pool's usage less the metadata accounts', so an
// account halfway through a reservation or a release showed up as query memory
// (rmp #3953: a transaction buffer whose charge a GC cleanup was returning).
// The test stops between the two steps of [Account.Reserve] and
// [Account.Release] by making them itself.
func TestQueryUsedDuringAccountChange(t *testing.T) {
	testfw.Begin(t)
	const buffer, reserved = 32680, 1 << 20
	b, err := NewBudget(8<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account("a")
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string, want int64) {
		t.Helper()
		if got := b.QueryUsed(); got != want {
			t.Errorf("%s: query memory %d bytes, want %d", when, got, want)
		}
	}
	halves := func(state string, want int64) {
		t.Helper()
		if !b.pool.tryReserve(buffer) { // Reserve, first step
			t.Fatal("the pool refused the reservation")
		}
		check(state+", in the middle of Account.Reserve", want)
		a.used.Add(buffer)
		check(state+", account charged", want)
		a.used.Add(-buffer) // Release, first step
		check(state+", in the middle of Account.Release", want)
		b.pool.release(buffer)
		check(state+", account released", want)
	}
	halves("no statement", 0)
	_, s, err := b.Pool().Begin(context.Background(), reserved, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	halves("one statement", reserved)
	s.Close()
	halves("statement closed", 0)
}

// TestQueryUsedCountsStatements: query memory follows every way a statement
// takes and returns memory: admission at once, from the queue and withdrawn,
// growth past the reservation, a chunk given back, Close and Finish.
func TestQueryUsedCountsStatements(t *testing.T) {
	testfw.Begin(t)
	b, err := NewBudget(3<<20, 1<<20) // 2 MiB shared
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string, want int64) {
		t.Helper()
		if got, pool := b.QueryUsed(), b.Pool().Used(); got != want || pool != want {
			t.Errorf("%s: query memory %d, pool %d, want %d", when, got, pool, want)
		}
	}
	ctx := context.Background()
	_, s1, err := b.Pool().Begin(ctx, 1<<20, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	check("admitted at once", 1<<20)
	got, err := s1.grab(1<<20+4096, 0)
	if err != nil || got != 1<<20+4096 {
		t.Fatalf("grab: %d, %v", got, err)
	}
	check("grown past the reservation", 1<<20+4096)
	if _, err := s1.grab(2<<20, 0); err == nil {
		t.Fatal("a grab beyond the pool was granted")
	}
	check("growth refused", 1<<20+4096)
	s1.giveBack(1<<20 + 4096)
	check("growth given back", 1<<20)

	// A statement that waits is not counted until it is admitted.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := b.Pool().Begin(cctx, 2<<20, 1<<40, 0); err == nil {
		t.Fatal("a statement beyond the pool was admitted")
	}
	check("a queued statement withdrawn", 1<<20)
	admitted := make(chan *Stmt)
	go func() {
		_, s2, err := b.Pool().Begin(ctx, 2<<20, 1<<40, 0)
		if err != nil {
			t.Errorf("queued Begin: %v", err)
		}
		admitted <- s2
	}()
	for b.Pool().Waiting() == 0 { // until the goroutine above has queued itself
		runtime.Gosched()
	}
	check("a statement queued", 1<<20)
	s1.Close()
	s1.Close() // idempotent
	s2 := <-admitted
	check("admitted from the queue", 2<<20)
	if s2 != nil {
		if _, refused := s2.Finish(); refused != nil {
			t.Errorf("refusal of a statement that drew nothing: %v", refused)
		}
		s2.Close()
	}
	check("all closed", 0)
}

// TestQueryUsedUnderAccountLoad: no reading of query memory, the published
// gauge's source, sees the accounts' changes while no statement is open.
func TestQueryUsedUnderAccountLoad(t *testing.T) {
	testfw.Begin(t)
	const accounts, rounds, reads = 4, 20_000, 20_000
	b, err := NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range accounts {
		a, err := b.Account(string(rune('a' + i)))
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			for range rounds {
				if err := a.Reserve(32680); err != nil {
					t.Error(err)
					return
				}
				a.Release(32680)
			}
		})
	}
	wrong := 0
	for range reads {
		if b.QueryUsed() != 0 {
			wrong++
		}
	}
	wg.Wait()
	if wrong != 0 {
		t.Errorf("%d of %d readings report query memory, with no statement open", wrong, reads)
	}
}
