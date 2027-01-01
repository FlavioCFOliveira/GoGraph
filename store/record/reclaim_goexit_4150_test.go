package record_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// reclaimExit4150 ends the worker of the page reclaimer where it reports a pass that it repeats.
type reclaimExit4150 struct{}

func (reclaimExit4150) IncCounter(name string, _ uint64) {
	if name == "store.record.reclaim.retries" {
		runtime.Goexit()
	}
}
func (reclaimExit4150) ObserveLatency(string, time.Duration) {}
func (reclaimExit4150) SetGauge(string, float64)             {}

// TestReclaimerEndedByTheHost_4150: the metrics backend ends the goroutine of the page reclaimer. Err,
// which Health of the store reads, tells of it, and Close ends.
func TestReclaimerEndedByTheHost_4150(t *testing.T) {
	ctx := t.Context()
	e := newEnv3949(ctx, t)
	r := e.cache.Reclaimer
	record.SetReclaimPassFault(r, func() error { return fmt.Errorf("injected: %w", pagefile.ErrIOFailure) })
	metrics.SetBackend(reclaimExit4150{})
	defer metrics.SetBackend(nil)
	must3940(t, r.Start(ctx))
	for deadline := time.Now().Add(20 * time.Second); r.Stats().Running; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the worker was not ended")
		}
	}
	if err := r.Err(); err == nil || !strings.Contains(err.Error(), "runtime.Goexit") {
		t.Errorf("Err = %v, want it to name runtime.Goexit", err)
	}
	if err := r.Close(ctx); err == nil {
		t.Error("Close = nil, want the error of the worker")
	}
}
