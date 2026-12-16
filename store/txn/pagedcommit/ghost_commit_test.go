package pagedcommit_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestCommitOps_CancelledCommitIsNeverAGhost: a CommitOps whose context ends
// while the commit is in flight either reports the commit and it is present,
// or reports an error and nothing of it is present. Before the fix, a commit
// that was durable and published while only its wait for visibility was cut
// short by the context returned the context's error: the caller was told a
// committed transaction failed (a ghost commit; example 37 row D19 measured 4
// at 64 writers). Concurrent writers over a store with a randomised fsync
// latency keep commits published out of timestamp order, which is what makes
// the visibility wait block; each commit's context is cancelled at a random
// point inside about two fsyncs.
func TestCommitOps_CancelledCommitIsNeverAGhost(t *testing.T) {
	t.Parallel()
	const (
		writers = 64
		rounds  = 8
		maxWait = 10 * time.Millisecond
	)
	dir := filepath.Join(t.TempDir(), "db")
	popts := pagedOptions()
	popts.SyncLatency = wal.NewSyncLatency(3488, time.Millisecond, 5*time.Millisecond)
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[string, int64]{
		Codec: storeOptions().Codec, WeightCodec: storeOptions().WeightCodec,
	}, popts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := o.CloseCtx(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	e := newEnv(t, o.Paged())

	type outcome struct {
		key string
		err error
	}
	results := make([][]outcome, writers)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 3488)) //nolint:gosec // G404: a seeded, reproducible cancellation schedule paired with the seeded SyncLatency, not a secret
			for r := range rounds {
				key := fmt.Sprintf("w%02d-r%d", w, r)
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rng.Int64N(int64(maxWait))))
				err := e.b.CommitOps(ctx, []pOp{opAddNode(key), opProp(key, "p", 1)})
				cancel()
				results[w] = append(results[w], outcome{key, err})
			}
		})
	}
	wg.Wait()

	g := o.Paged()
	ctx := t.Context()
	snap := newest(g)
	var ghosts, lost, committed int
	for _, rs := range results {
		for _, r := range rs {
			_, present, err := g.UserKeys().Resolve(ctx, r.key, snap, nil)
			if err != nil {
				t.Fatalf("resolve %s: %v", r.key, err)
			}
			switch {
			case r.err != nil && present:
				ghosts++
				if ghosts <= 4 {
					t.Errorf("ghost commit: %s is present although CommitOps returned %v", r.key, r.err)
				}
			case r.err == nil && !present:
				lost++
				t.Errorf("lost commit: %s is absent although CommitOps returned nil", r.key)
			case r.err == nil:
				committed++
			}
		}
	}
	if ghosts > 0 {
		t.Errorf("%d ghost commits of %d", ghosts, writers*rounds)
	}
	if committed == 0 {
		t.Fatalf("no commit succeeded: every context ended too early, the test exercised nothing")
	}
	t.Logf("%d committed, %d refused, of %d", committed, writers*rounds-committed-lost, writers*rounds)
}
