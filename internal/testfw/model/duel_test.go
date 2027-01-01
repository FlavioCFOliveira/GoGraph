package model

import (
	"strconv"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// duelSeeds is the number of seeded workloads TestDuel_RandomWorkloads runs.
const duelSeeds = 50

// duelOps is the minimum operation count of one workload (testfw.AtLeast).
const duelOps = 500

// duelWorkers bounds the seeds run at once: the race detector makes one seed
// cost seconds, and the host-safety cap of CLAUDE.md allows at most 8 workers.
const duelWorkers = 4

// TestDuel_RandomWorkloads applies 50 seeded randgen workloads of at least 500
// operations each to an in-memory paged graph with randomised options and to
// the model, failing on the first operation whose outcome differs, and
// asserts the engine equals the model after every commit, at the end, and —
// through a snapshot pinned at a random step and held until the next schema
// change or the end — at that older version (MVCC).
func TestDuel_RandomWorkloads(t *testing.T) {
	testfw.Begin(t)
	sem := make(chan struct{}, duelWorkers)
	var mu sync.Mutex
	failed := map[string]int{}
	ran := 0
	// The parallel subtests end before the parent's cleanups run.
	t.Cleanup(func() {
		if t.Failed() || ran < duelSeeds {
			return // a filtered or failed run proves no coverage
		}
		t.Logf("operations that failed as labelled, by class, over %d seeds: %v", ran, failed)
		for _, c := range []string{"node not found", "relationship not found", "node has relationships",
			"constraint violation", "CreateConstraint constraint violation"} {
			if failed[c] == 0 {
				t.Errorf("no workload exercised an expected %q failure: the duel is vacuous for it", c)
			}
		}
	})
	for s := range duelSeeds {
		t.Run("seed="+strconv.Itoa(s), func(t *testing.T) {
			env := testfw.Begin(t)
			env.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := env.Rand()
			ctx := t.Context()
			g := openEngine(t, env)
			m := New[string, int64]()
			d := NewDriver(m, g)
			w := workload(r, testfw.AtLeast(r, duelOps))
			pinAt := r.IntN(len(w))
			var pinned *paged.Snapshot
			var pinnedV uint64
			// release compares the pinned snapshot with its model version and
			// ends it. A schema change waits for every older snapshot to end
			// (paged.Graph.CreateIndex, CreateConstraint), so it runs first.
			release := func() bool {
				if pinned == nil {
					return true
				}
				ok := AssertEqual(ctx, t, m, pinnedV, g, pinned)
				g.EndRead(pinned)
				pinned = nil
				return ok
			}
			defer func() {
				if pinned != nil {
					g.EndRead(pinned)
				}
			}()
			for i := range w {
				if w[i].DDL != nil && !release() {
					t.FailNow()
				}
				if err := d.Apply(ctx, &w[i]); err != nil {
					t.Fatalf("step %d of %d: %v", i, len(w), err)
				}
				if committed(&w[i]) && !assertNow(t, m, g, d.Acked()) {
					t.FailNow()
				}
				if i == pinAt {
					pinned, pinnedV = g.BeginRead(), d.Acked()
				}
			}
			if !release() {
				t.FailNow()
			}
			assertNow(t, m, g, d.Acked())
			mu.Lock()
			ran++
			for c, n := range d.failed {
				failed[c] += n
			}
			mu.Unlock()
		})
	}
}
