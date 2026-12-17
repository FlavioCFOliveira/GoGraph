package kernel_test

// probe_concurrency_test.go — the node probes' header fast path (task 3604)
// keeps snapshot isolation while a writer rewrites the probed nodes: a reader
// at a fixed snapshot always sees that snapshot's existence and labels, and a
// reader at a fresh snapshot gets from Kernel.NodeExists and ExistsWithLabel
// what Single and HasLabel report at the same snapshot.

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

func TestNodeProbes_SnapshotStableUnderConcurrentWriter(t *testing.T) {
	t.Parallel()
	const (
		nodes   = 16
		rounds  = 40
		readers = 4
	)
	g := openGraph(t)
	ctx := t.Context()
	setup, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]uint64, 0, nodes)
	for i := range nodes {
		labels := []string{"A"}
		if i%2 == 0 {
			labels = append(labels, "B")
		}
		id, err := setup.CreateNode(ctx, labels, bigBody("s"))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := setup.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	b := labelToken(t, g, "B")
	old, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(context.Background()) }() // read-only
	s0 := old.Snapshot()

	var wg sync.WaitGroup
	done := make(chan struct{})
	errs := make(chan error, readers+1)
	wg.Go(func() {
		defer close(done)
		for r := range rounds {
			tx, err := g.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			for i, id := range ids {
				if (i+r)%2 == 0 {
					_, err = tx.AddLabel(ctx, id, "B")
				} else {
					_, err = tx.RemoveLabel(ctx, id, "B")
				}
				if err == nil {
					err = tx.SetNodeProperty(ctx, id, "k0", value.StringValue(fmt.Sprintf("r%d", r)))
				}
				if err == nil && r == rounds-1 && i%2 == 1 {
					err = tx.DeleteNode(ctx, id)
				}
				if err != nil {
					_ = tx.Rollback(context.Background()) // the failure is reported below
					errs <- err
					return
				}
			}
			if err := tx.Commit(ctx); err != nil {
				errs <- err
				return
			}
		}
	})
	for range readers {
		wg.Go(func() {
			k := g.Kernel()
			for {
				select {
				case <-done:
					return
				default:
				}
				for i, id := range ids {
					if err := probeAt(ctx, k, s0, id, b, true, i%2 == 0); err != nil {
						errs <- fmt.Errorf("fixed snapshot: %w", err)
						return
					}
				}
				r, err := g.Begin(ctx)
				if err != nil {
					errs <- err
					return
				}
				s := r.Snapshot()
				for _, id := range ids {
					if err := agreeAt(ctx, k, s, id, b); err != nil {
						_ = r.Rollback(context.Background()) // read-only
						errs <- fmt.Errorf("fresh snapshot: %w", err)
						return
					}
				}
				_ = r.Rollback(context.Background()) // read-only
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for i, id := range ids {
		if err := probeAt(ctx, g.Kernel(), s0, id, b, true, i%2 == 0); err != nil {
			t.Fatalf("fixed snapshot after the writer: %v", err)
		}
	}
	now, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = now.Rollback(context.Background()) }() // read-only
	for i, id := range ids {
		// The last round added B where (i+rounds-1) is even and deleted odd i.
		if err := probeAt(ctx, g.Kernel(), now.Snapshot(), id, b, i%2 == 0, i%2 == 0 && (i+rounds-1)%2 == 0); err != nil {
			t.Fatalf("after the writer: %v", err)
		}
	}
}

// probeAt checks Kernel.NodeExists and NodeCursor.ExistsWithLabel on id at s
// against the expected existence and label.
func probeAt(ctx context.Context, k *kernel.Kernel, s mvcc.Snapshot, id uint64, label uint32, exists, has bool) error {
	got, err := k.NodeExists(ctx, s, id)
	if err != nil {
		return fmt.Errorf("node %d: Kernel.NodeExists: %w", id, err)
	}
	if got != exists {
		return fmt.Errorf("node %d: Kernel.NodeExists = %v; want %v", id, got, exists)
	}
	nc := k.NodeCursor()
	defer nc.Close()
	e, h, err := nc.ExistsWithLabel(ctx, s, id, label)
	if err != nil {
		return fmt.Errorf("node %d: ExistsWithLabel: %w", id, err)
	}
	if e != exists || h != has {
		return fmt.Errorf("node %d: ExistsWithLabel = %v, %v; want %v, %v", id, e, h, exists, has)
	}
	return nil
}

// agreeAt checks that Kernel.NodeExists and ExistsWithLabel report on id at s
// what Single and HasLabel report.
func agreeAt(ctx context.Context, k *kernel.Kernel, s mvcc.Snapshot, id uint64, label uint32) error {
	nc := k.NodeCursor()
	defer nc.Close()
	exists, err := nc.Single(ctx, s, id)
	if err != nil {
		return err
	}
	has := false
	if exists {
		if has, err = nc.HasLabel(label); err != nil {
			return err
		}
	}
	return probeAt(ctx, k, s, id, label, exists, has)
}
