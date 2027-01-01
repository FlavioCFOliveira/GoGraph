package record_test

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestReclaimerRetriesFailedReads: a failed read ends a pass of the page reclaimer, not
// the reclaimer. It reports the failure while it lasts (rmp #3948).
func TestReclaimerRetriesFailedReads(t *testing.T) {
	ctx := t.Context()
	e := newEnv3949(ctx, t)
	r := e.cache.Reclaimer
	e.mergeFirstLeaf(ctx, t)
	var failing atomic.Bool
	failing.Store(true)
	record.SetReclaimPassFault(r, func() error {
		if failing.Load() {
			return fmt.Errorf("injected: %w", pagefile.ErrIOFailure)
		}
		return nil
	})
	must3940(t, r.Start(ctx))
	await := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timeout: %s; %+v, %v, %v", what, r.Stats(), r.Err(), r.Retrying())
			}
		}
	}
	await("the reclaimer reports the failure", func() bool { return errors.Is(r.Retrying(), pagefile.ErrIOFailure) })
	if err := r.Err(); err != nil {
		t.Errorf("a transient error stopped the reclaimer: %v", err)
	}
	failing.Store(false)
	await("the page is freed", func() bool { return r.Stats().Freed > 0 && r.Retrying() == nil })
}
