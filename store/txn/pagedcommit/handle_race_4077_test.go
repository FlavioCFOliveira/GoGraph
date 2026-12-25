package pagedcommit_test

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestHandleRace_4077: writers name relationships of the pair (a, b) by handles they read a moment
// ago, while others delete those and create relationships of (c, d), which get their ids. The pair
// is checked at the snapshot of the write: none of (c, d) is ever changed.
func TestHandleRace_4077(t *testing.T) {
	env := testfw.Begin(t)
	e := openEnv(t)
	enough := int64(60) // ids used again: how soon purge frees them depends on the host
	if testfw.Layer() != testfw.Short {
		enough = 3000
	}
	limit := time.Now().Add(time.Minute)
	const slots = 512 // ids come back some rounds later
	var handles [slots]atomic.Uint64
	var wg sync.WaitGroup
	var written, gone, reused atomic.Int64
	stop := make(chan struct{})
	for range 3 {
		wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				h := handles[n%slots].Load()
				if h == 0 {
					continue
				}
				err := e.b.CommitOps(t.Context(), []pOp{opEdgePropH("a", "b", h, "mark", 1)})
				switch {
				case err == nil:
					written.Add(1)
				case errors.Is(err, paged.ErrRelNotFound):
					gone.Add(1)
				default:
					t.Errorf("handle %d: %v", h, err)
					return
				}
			}
		})
	}
	seen := map[uint64]bool{}
	for n := 0; reused.Load() < enough && time.Now().Before(limit); n++ {
		s := &handles[n%slots]
		var id uint64
		if err := e.b.CommitOpsCreated(t.Context(), []pOp{opEdgeH("a", "b", 1, 11)}, func(_, r uint64) { id = r }); err != nil {
			t.Error(err)
			break
		}
		seen[id] = true
		s.Store(id)
		if err := e.b.CommitOps(t.Context(), []pOp{opRemoveEdgeH("a", "b", id)}); err != nil {
			t.Error(err)
			break
		}
		if err := e.b.CommitOpsCreated(t.Context(), []pOp{opEdgeH("c", "d", 1, 12), opEdgePropH("c", "d", 12, "own", 1)}, func(_, r uint64) {
			if seen[r] {
				reused.Add(1)
			}
		}); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	wg.Wait()
	env.Logf("%d writes, %d refused, %d ids used again", written.Load(), gone.Load(), reused.Load())
	if reused.Load() < enough {
		t.Errorf("only %d ids were used again: the test shows too little", reused.Load())
	}
	for _, line := range readState(t, e.g).lines {
		if strings.HasPrefix(line, "R c") && !strings.HasSuffix(line, "{own=i1}") {
			t.Fatalf("WRONG DATA WRITTEN: %s", line)
		}
	}
}
