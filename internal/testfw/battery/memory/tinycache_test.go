package memory_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

const (
	// tinyCacheRatio is how many times the 64-page cache the store must
	// outgrow (sprint 382 larger-than-RAM criterion).
	tinyCacheRatio = 16
	// blobBytes is the size of one padding value: one page of out-of-line
	// property data.
	blobBytes = 16 << 10
	// blobBatch is the number of padding nodes one transaction writes.
	blobBatch = 32
)

// tinyCacheTune sets the smallest page cache the engine accepts, 64 frames.
// The drawn eviction reserve is clamped to what 64 frames admit (at most half
// the frames, paged.Options.Validate).
func tinyCacheTune(o *paged.Options) {
	o.PageCacheBytes = paged.MinPageCacheBytes
	frames := int(paged.MinPageCacheBytes / pagefile.PageSize)
	o.EvictionReserve = min(o.EvictionReserve, frames/2)
}

// TestTinyCacheStore: a model-checked store with a 64-page cache receives
// padding nodes holding 16 KiB values until its data files hold at least
// sixteen times the cache, then a random workload of writes, deletes,
// rollbacks and schema changes; it equals the model through every read
// surface (all of it read through the cache), its cache faulted and evicted,
// and no operation returned ErrCacheExhausted. The storetest epilogue then
// crashes, recovers and checks it with storecheck.
func TestTinyCacheStore(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env, storetest.WithModel(), storetest.WithTune(tinyCacheTune))
		g, m := s.Graph(), s.Model()
		frames := int64(g.Components().Frames.NumFrames())
		if frames*pagefile.PageSize != paged.MinPageCacheBytes {
			t.Fatalf("the cache has %d frames, want %d", frames, paged.MinPageCacheBytes/pagefile.PageSize)
		}
		target := uint64(tinyCacheRatio * frames)
		chunk := randgen.String(r, randgen.ASCII, 64)
		blobs := 0
		for dataPages(g) < target {
			mtx := m.Begin()
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for range blobBatch {
				v := fmt.Sprintf("%08d", blobs)
				v += strings.Repeat(chunk+"|", blobBytes/(len(chunk)+1)+1)[:blobBytes-len(v)]
				props := []paged.Property{{Key: "blob", Value: value.StringValue(v)}}
				id, err := tx.CreateNode(ctx, []string{"Pad"}, props)
				if err != nil {
					t.Fatalf("padding node %d: %v", blobs, err)
				}
				if err := mtx.CreateNode(id, []string{"Pad"}, props); err != nil {
					t.Fatal(err)
				}
				blobs++
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("padding commit at %d nodes: %v", blobs, err)
			}
			s.Ack(mtx.Commit())
		}
		d := storetest.Driver(s)
		w := randgen.Workload(r, randgen.WorkloadSpec{Txs: testfw.AtLeast(r, 30), RollbackProb: 0.2, DDLProb: 0.05, MaxValueBytes: 512})
		if err := d.Run(ctx, w); err != nil {
			t.Fatalf("workload: %v", err)
		}
		snap := g.BeginRead()
		ok := model.AssertEqual(ctx, t, m, d.Acked(), g, snap)
		g.EndRead(snap)
		if !ok {
			t.Fatalf("the store differs from model version %d", d.Acked())
		}
		c := g.Components()
		ps, es := c.Pager.Stats(), c.Evictor.Stats()
		if ps.Faults == 0 || es.Evictions+es.CooperativeEvictions+es.Reclaims == 0 {
			t.Fatalf("faults %d, evictions %d+%d+%d: the workload did not exceed the cache", ps.Faults, es.Evictions, es.CooperativeEvictions, es.Reclaims)
		}
		if es.Exhausted != 0 {
			t.Fatalf("ErrCacheExhausted returned %d times", es.Exhausted)
		}
		env.AddNote(fmt.Sprintf("memory.tinycache pages=%d frames=%d blobs=%d faults=%d evictions=%d",
			dataPages(g), frames, blobs, ps.Faults, es.Evictions+es.CooperativeEvictions+es.Reclaims))
		if err := s.Close(ctx); err != nil {
			t.Fatalf("close: %v", err)
		}
	})
}

// dataPages returns the pages the store's space-mapped data files hold.
func dataPages(g *paged.Graph[string, int64]) uint64 {
	var n uint64
	for _, a := range g.Components().Allocs {
		if a != nil {
			n += a.Extent()
		}
	}
	return n
}
