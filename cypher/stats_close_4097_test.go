package cypher

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRefreshStatisticsUnderClose_4097: callers go on refreshing the statistics while the store
// closes. They are refused, and Close does not wait for more than what had begun.
func TestRefreshStatisticsUnderClose_4097(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	if _, err := e.RunInTxAny(t.Context(), "UNWIND range(1, 500) AS i CREATE (:B {v: i})", nil); err != nil {
		t.Fatal(err)
	}
	pg := pagedGraphOf(g)
	var ended atomic.Bool
	var late atomic.Int64 // refreshes that began after Close did, and worked
	var wg sync.WaitGroup
	for i := range 8 {
		refresh := e.RefreshStatistics
		if i%2 == 1 {
			refresh = e.RefreshStatisticsLocked
		}
		wg.Go(func() {
			for !ended.Load() {
				closing := pg.Components().Closing()
				err := refresh(t.Context())
				if closing && err == nil {
					late.Add(1)
				}
				if err != nil && !errors.Is(err, lpg.ErrClosed) {
					t.Errorf("refresh: %v", err)
					return
				}
			}
		})
	}
	time.Sleep(20 * time.Millisecond) // they are at work
	closed := make(chan error, 1)
	go func() { closed <- g.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the callers hold Close back")
	}
	ended.Store(true)
	wg.Wait()
	if n := late.Load(); n != 0 {
		t.Errorf("%d refreshes began after Close did, and worked", n)
	}
	if err := e.RefreshStatistics(t.Context()); !errors.Is(err, lpg.ErrClosed) {
		t.Errorf("after Close: %v", err)
	}
}
