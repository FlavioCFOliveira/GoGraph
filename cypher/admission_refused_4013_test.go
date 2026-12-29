package cypher

// admission_refused_4013_test.go — rmp #4013: idle explicit transactions that hold
// every write slot of the store no longer make the other writers wait without an error.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

func TestIdleWritersRefuseOthersWithATypedError(t *testing.T) {
	testfw.Begin(t).Parallel()
	const streams = 2
	e, o := lockOrderStore(t, streams)
	// Reached only when nothing refuses the writers.
	ctx, cancel := context.WithTimeout(context.Background(), 4*paged.DefaultAdmissionWait)
	defer cancel()
	idle := make([]*ExplicitTx, streams)
	for i := range idle {
		var err error
		if idle[i], err = e.BeginTx(ctx); err != nil {
			t.Fatal(err)
		}
		if err := lockOrderExec(idle[i], "CREATE (:H)"); err != nil {
			t.Fatal(err)
		}
	}
	late, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Health(); err != nil {
		t.Errorf("Health before any refusal: %v", err)
	}
	auto, explicit := make(chan error, 1), make(chan error, 1)
	start := time.Now()
	go func() { auto <- writeGateExec(ctx, e, lockOrderEntry, "CREATE (:W)") }()
	go func() { explicit <- lockOrderExec(late, "CREATE (:W)") }()
	for name, err := range map[string]error{"autocommit write": <-auto, "first write of an explicit transaction": <-explicit} {
		if !errors.Is(err, store.ErrNoWriteSlot) {
			t.Errorf("%s: %v after %v, want ErrNoWriteSlot", name, err, time.Since(start).Round(time.Millisecond))
		}
	}
	if err := o.Health(); !errors.Is(err, store.ErrWritesRefused) || !strings.Contains(err.Error(), "write admission") {
		t.Errorf("Health = %v, want ErrWritesRefused for the write admission", err)
	}
	// One idle transaction ends: the refused one goes on, and commits.
	if err := idle[0].Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := o.Health(); err != nil {
		t.Errorf("Health with a free slot: %v", err)
	}
	if err := lockOrderExec(late, "CREATE (:W)"); err != nil {
		t.Errorf("the refused statement, run again: %v", err)
	}
	if err := errors.Join(late.Commit(), idle[1].Commit()); err != nil {
		t.Error(err)
	}
	if n := writeGateCount(t, e); n != 1 {
		t.Errorf("%d nodes, want the one of the explicit transaction", n)
	}
}
