//go:build nightly

package memory_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	// nightlyCacheBytes is the page cache of the nightly store: 4 MiB, 256
	// frames.
	nightlyCacheBytes = 4 << 20
	// nightlyVersions is the number of versions of the padding values.
	nightlyVersions = 4
	// nightlyNumbered is the base count of labelled, numbered nodes the index
	// covers.
	nightlyNumbered = 20_000
)

// nightlyBlob is the padding value of node index i holding regenerated value
// val: blobBytes bytes, a pure function of (i, val), so the store is checked
// against model.Regen without any per-node model.
func nightlyBlob(i uint64, val int64) string {
	head := fmt.Sprintf("%08d:%020d|", i, val)
	fill := strconv.FormatInt(val, 36) + "."
	return head + strings.Repeat(fill, (blobBytes-len(head))/len(fill)+1)[:blobBytes-len(head)]
}

// verifyPadding checks, at the newest committed snapshot of g, that the :Pad
// nodes are exactly n nodes holding the distinct indexes 0..n−1 and, each, the
// value of version v of rg.
func verifyPadding(ctx context.Context, t testing.TB, g *paged.Graph[string, int64], rg model.Regen, n, v uint64) {
	t.Helper()
	tok, ok, err := g.Tokens().Lookup(ctx, record.TokenLabel, "Pad")
	if err != nil || !ok {
		t.Fatalf("label Pad: %v", err)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	rv, ok := g.PagedView(snap).(*paged.ReadView[string, int64])
	if !ok {
		t.Fatal("no paged read view")
	}
	lc := g.Kernel().LabelScanCursor()
	defer lc.Close()
	seen := make([]bool, n)
	var count uint64
	lc.InitLabel(ctx, rv.Snapshot(), tok, 0, 0)
	for lc.Next() {
		props, err := rv.NodePropertiesOf(ctx, graph.NodeID(lc.ID()))
		if err != nil {
			t.Fatalf("version %d: node %d: %v", v, lc.ID(), err)
		}
		iv, _ := props["i"].Int64()
		if iv < 0 || uint64(iv) >= n || seen[iv] {
			t.Fatalf("version %d: node %d holds index %d (outside [0, %d) or repeated)", v, lc.ID(), iv, n)
		}
		i := uint64(iv)
		seen[i] = true
		count++
		if got, _ := props["blob"].String(); got != nightlyBlob(i, rg.Value(i, v)) {
			t.Fatalf("version %d: node %d (index %d) holds a stale or torn value (last written at version %d)", v, lc.ID(), i, rg.LastWrite(i, v))
		}
	}
	if err := lc.Err(); err != nil {
		t.Fatalf("version %d: label scan: %v", v, err)
	}
	if count != n {
		t.Fatalf("version %d: %d :Pad nodes, want %d", v, count, n)
	}
}

// TestLargerThanRAMNightly is the larger-than-RAM scenario of
// internal/largerthanram under engcfg-drawn options: a store on the
// operating-system backend (the RAM drive when TMPDIR points there) with a
// 4 MiB page cache receives 16 KiB padding values until its data files hold
// sixteen times the cache; the values are rewritten in four versions
// (model.Regen decides which node a version rewrites and with what), each
// version verified node by node after a process crash and recovery; labelled
// numbered nodes are added and an index on the number is built through the
// cache; readers at each published level up to the host cap of eight seek
// random numbers (exactly their node) concurrently. The cache faults and
// evicts and never returns ErrCacheExhausted.
func TestLargerThanRAMNightly(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(storetest.BackendOS),
		storetest.WithTune(func(o *paged.Options) {
			o.PageCacheBytes = nightlyCacheBytes
			o.EvictionReserve = min(o.EvictionReserve, int(nightlyCacheBytes/pagefile.PageSize)/2)
		}))
	g := s.Graph()
	frames := uint64(g.Components().Frames.NumFrames())
	rg := model.NewRegen(r.Uint64())
	var ids []uint64 // ids[i]: node of padding index i
	for dataPages(g) < tinyCacheRatio*frames {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for range blobBatch {
				i := len(ids)
				id, err := tx.CreateNode(ctx, []string{"Pad"}, []paged.Property{
					{Key: "i", Value: value.Int64Value(int64(i))},
					{Key: "blob", Value: value.StringValue(nightlyBlob(uint64(i), rg.Value(uint64(i), 1)))},
				})
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			return nil
		}); err != nil {
			t.Fatalf("padding at %d nodes: %v", len(ids), err)
		}
	}
	n := uint64(len(ids))
	for v := uint64(1); v <= nightlyVersions; v++ {
		if v > 1 {
			for lo := uint64(0); lo < n; lo += blobBatch {
				if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
					for i := lo; i < min(lo+blobBatch, n); i++ {
						if rg.Written(i, v) {
							if err := tx.SetNodeProperty(ctx, ids[i], "blob", value.StringValue(nightlyBlob(i, rg.Value(i, v)))); err != nil {
								return err
							}
						}
					}
					return nil
				}); err != nil {
					t.Fatalf("version %d from %d: %v", v, lo, err)
				}
			}
		}
		s.Crash(storetest.CrashProcess)
		if err := s.Reopen(ctx); err != nil {
			t.Fatalf("reopen after version %d: %v", v, err)
		}
		g = s.Graph()
		verifyPadding(ctx, t, g, rg, n, v)
	}
	numbered := int64(testfw.AtLeast(r, nightlyNumbered))
	for lo := int64(0); lo < numbered; lo += 1000 {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for i := lo; i < min(lo+1000, numbered); i++ {
				if _, err := tx.CreateNode(ctx, []string{"Num"}, []paged.Property{{Key: "i", Value: value.Int64Value(i)}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("numbered nodes from %d: %v", lo, err)
		}
	}
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "num_i", Token: "Num", PropKey: "i", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("CreateIndex through the cache: %v", err)
	}
	tok, _, err := g.Tokens().Lookup(ctx, record.TokenLabel, "Num")
	if err != nil {
		t.Fatal(err)
	}
	pk, _, err := g.Tokens().Lookup(ctx, record.TokenPropKey, "i")
	if err != nil {
		t.Fatal(err)
	}
	reader := func(ctx context.Context, gr *stress.Goroutine) error {
		snap := g.BeginRead()
		defer g.EndRead(snap)
		rv, ok := g.PagedView(snap).(*paged.ReadView[string, int64])
		if !ok {
			return errors.New("no paged read view")
		}
		k := g.Kernel()
		idx, ok := k.FindIndex(rv.Snapshot(), index.EntityNode, tok, pk)
		if !ok {
			return errors.New("the numbered index is not usable")
		}
		sc := k.IndexSeekCursor()
		defer sc.Close()
		for range gr.Ops {
			if gr.Stopped() {
				return nil
			}
			want := gr.Rand.Int64N(numbered)
			sc.SeekEqual(ctx, rv.Snapshot(), idx, value.Int64Value(want))
			hits := 0
			for sc.Next() {
				hits++
				pv, _, err := rv.NodePropertyOf(ctx, graph.NodeID(sc.ID()), "i")
				if err != nil {
					return err
				}
				if got, _ := pv.Int64(); got != want {
					return fmt.Errorf("seek of %d returned node %d holding %d", want, sc.ID(), got)
				}
			}
			if err := sc.Err(); err != nil {
				return err
			}
			if hits != 1 {
				return fmt.Errorf("seek of %d returned %d nodes", want, hits)
			}
		}
		return nil
	}
	var levels []int
	for _, l := range stress.Levels(env) {
		if l <= stress.MaxShortLevel {
			levels = append(levels, l)
		}
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{reader}, Ops: testfw.AtLeast(r, 20000), Levels: levels})
	verifyPadding(ctx, t, g, rg, n, nightlyVersions)
	c := g.Components()
	ps, es := c.Pager.Stats(), c.Evictor.Stats()
	if ps.Faults == 0 || es.Evictions+es.CooperativeEvictions+es.Reclaims == 0 {
		t.Fatalf("faults %d, evictions %d+%d+%d: the store did not exceed the cache", ps.Faults, es.Evictions, es.CooperativeEvictions, es.Reclaims)
	}
	if es.Exhausted != 0 {
		t.Fatalf("ErrCacheExhausted returned %d times", es.Exhausted)
	}
	env.AddNote(fmt.Sprintf("memory.nightly pages=%d frames=%d padding=%d numbered=%d faults=%d", dataPages(g), frames, n, numbered, ps.Faults))
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}
