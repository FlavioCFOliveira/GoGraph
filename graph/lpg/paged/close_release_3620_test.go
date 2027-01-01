package paged_test

import (
	"context"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// TestCloseReleasesBuffersAtTheNextCollection_3620 proves that a closed store
// leaves none of its large buffers reachable: after Close, ONE collection
// frees its WAL ring. In the race build the page-cache arena is Go memory, which a
// late reader may still use, so it goes with the last reference to the store: at
// the SECOND collection, when the pools below have let go of it (rmp #4010).
//
// The store objects embed sync.Pools, which the runtime keeps reachable for
// one collection after their last use (the victim generation), together with
// the objects they cache. Before rmp #3620 the WAL ring
// (pagedLog.ring), the frames aliased by a reused pagecache.LogBuffer and by
// pooled B+tree cursors and page edits were reachable that way, so every
// store closed since the previous collection was marked live: the heap goal
// (twice the marked heap) then held whatever size store churn had reached.
// The collector is off while the stores are used, so they all close before
// the one measured collection, as under a slow GC pace.
func TestCloseReleasesBuffersAtTheNextCollection_3620(t *testing.T) {
	const (
		stores = 4
		ring   = 32 << 20 // WAL ring per store, Go heap in every build
		cache  = 32 << 20 // page-cache arena per store, Go heap in the race build
	)
	ctx := context.Background()
	a, b := strings.Repeat("k", 5000)+"a", strings.Repeat("k", 5000)+"b"
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	func() {
		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		for i := range stores {
			// Keys longer than record.MaxUserKeyShortBytes (4,031) are looked up in
			// the user-key B+tree by a range scan through a pooled cursor,
			// which stops at the next key's entry; every write logs its page
			// changes (full-page images on a fresh store).
			g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()},
				&paged.Options{PageCacheBytes: cache, WALBufferBytes: ring})
			if err != nil {
				t.Fatalf("store %d: OpenInMemory: %v", i, err)
			}
			for _, n := range []string{a, b} {
				if err := g.AddNode(n); err != nil {
					t.Fatalf("store %d: AddNode: %v", i, err)
				}
			}
			if err := g.AddEdge(a, b, 7); err != nil {
				t.Fatalf("store %d: AddEdge: %v", i, err)
			}
			if ok, err := g.HasEdge(ctx, a, b); err != nil || !ok {
				t.Fatalf("store %d: HasEdge = %v, %v; want true, nil", i, ok, err)
			}
			if err := g.Close(ctx); err != nil {
				t.Fatalf("store %d: Close: %v", i, err)
			}
		}
	}()
	runtime.GC()
	if raceEnabled {
		runtime.GC()
	}
	runtime.ReadMemStats(&ms)
	var retained uint64
	if ms.HeapAlloc > base {
		retained = ms.HeapAlloc - base
	}
	t.Logf("retained after one collection: %d KiB for %d closed stores", retained>>10, stores)
	// One ring per store (and one arena under -race) is the old retention; a
	// closed store keeps only its small bookkeeping (measured ~4.5 MiB, mostly
	// the commit-status table).
	if limit := uint64(stores) * ring / 4; retained > limit {
		t.Fatalf("%d MiB still reachable one collection after closing %d stores (limit %d MiB): closed stores keep their buffers",
			retained>>20, stores, limit>>20)
	}
}
