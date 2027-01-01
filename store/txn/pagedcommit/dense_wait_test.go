package pagedcommit_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// TestUpdate_WaitsOutInFlightDenseMove: a bounded writer that makes a hub's
// relationship type dense holds that dense version in flight; a second writer
// adding a relationship to the hub is refused by the dense adjacency store
// with an *mvcc.Conflict naming the first writer, so paged.Graph.Update waits
// it out and re-runs instead of returning a bare serialization conflict
// (task 3498, coordinator request). Both commit; every relationship is there.
func TestUpdate_WaitsOutInFlightDenseMove(t *testing.T) {
	t.Parallel()
	const (
		committed = 100 // inline: below the dense threshold of the type
		inFlight  = 200 // committed+inFlight is above it
	)
	e := openEnv(t)
	g := e.g
	ctx := t.Context()
	var hub uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		var err error
		if hub, _, err = tx.MergeNode(ctx, "hub"); err != nil {
			return err
		}
		return addInbound(ctx, tx, hub, "s", committed)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	moved, release := make(chan struct{}), make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		first := true
		aDone <- g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			if err := addInbound(ctx, tx, hub, "a", inFlight); err != nil {
				return err
			}
			if first {
				first = false
				close(moved)
				<-release
			}
			return nil
		})
	}()
	select {
	case <-moved:
	case err := <-aDone:
		t.Fatalf("writer A ended before its dense move: %v", err)
	}
	bDone := make(chan error, 1)
	go func() {
		bDone <- g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return addInbound(ctx, tx, hub, "b", 1) })
	}()
	// B must be waiting on A, not refused: give it time to be refused.
	select {
	case err := <-bDone:
		close(release)
		t.Fatalf("writer B ended while A held the hub's dense version: %v (writer A: %v)", err, <-aDone)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-aDone; err != nil {
		t.Fatalf("writer A: %v", err)
	}
	if err := <-bDone; err != nil {
		t.Fatalf("writer B: %v", err)
	}
	if st := readState(t, g); st.rels != committed+inFlight+1 {
		t.Fatalf("relationships = %d, want %d", st.rels, committed+inFlight+1)
	}
}

// addInbound creates n nodes keyed prefix-i, each with one relationship to
// hub.
func addInbound(ctx context.Context, tx *paged.Tx[string, int64], hub uint64, prefix string, n int) error {
	for i := range n {
		src, _, err := tx.MergeNode(ctx, fmt.Sprintf("%s-%d", prefix, i))
		if err != nil {
			return err
		}
		if _, err := tx.CreateRel(ctx, src, hub, paged.DefaultRelType, 0, nil); err != nil {
			return err
		}
	}
	return nil
}
