package kernel_test

// read_ahead_4227_test.go — the scan ring and the read-ahead of label scans (rmp #4227).

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// aheadOf returns the read-ahead of a kernel.
var aheadOf = readseam.Func[func(*kernel.Kernel) *readahead.Source](readseam.KernelSource)

// wideGraph is a graph whose nodes fill about one page for each eleven of them: a few of label
// Hot, then many of label Wide, a third of them with label Third too.
type wideGraph struct {
	g                *pGraph
	hot, wide, third []uint64
}

func openWide(t *testing.T, cacheBytes int64, nodes int) *wideGraph {
	t.Helper()
	g, err := paged.OpenInMemory(t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: cacheBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	w := &wideGraph{g: g}
	ctx := t.Context()
	// Two values, because one of this size would lie in a chain and not in the body.
	half := value.StringValue(strings.Repeat("x", 600))
	pad := []paged.Property{{Key: "pad", Value: half}, {Key: "pad2", Value: half}}
	const batch = 1000
	for from := 0; from < nodes; from += batch {
		var hot, wide, third []uint64
		if err := g.Update(ctx, func(tx *pTx) error {
			hot, wide, third = hot[:0], wide[:0], third[:0]
			for i := from; i < min(from+batch, nodes); i++ {
				labels := []string{"Wide", "Third"}
				switch {
				case i < 20:
					labels = []string{"Hot"}
				case i%3 != 0:
					labels = labels[:1]
				}
				id, err := tx.CreateNode(ctx, labels, pad)
				if err != nil {
					return err
				}
				switch {
				case i < 20:
					hot = append(hot, id)
				case i%3 == 0:
					wide, third = append(wide, id), append(third, id)
				default:
					wide = append(wide, id)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		w.hot, w.wide, w.third = append(w.hot, hot...), append(w.wide, wide...), append(w.third, third...)
	}
	for _, ids := range [][]uint64{w.hot, w.wide, w.third} {
		slices.Sort(ids)
	}
	awaitPurge(t, g)
	waitPagerQuiet(t, g.Components().Pager)
	return w
}

// scan returns the ids of a scan of the labels, whole for one that hands on the properties, and
// stops after limit ids when limit is not 0.
func (w *wideGraph) scan(t *testing.T, whole bool, limit int, from, to uint64, labels ...string) []uint64 {
	t.Helper()
	ctx := t.Context()
	s := w.g.BeginRead()
	defer w.g.EndRead(s)
	snap := snapOf(t, w.g, s)
	toks := make([]uint32, len(labels))
	for i, l := range labels {
		tok, err := w.g.Tokens().Create(ctx, record.TokenLabel, l)
		if err != nil {
			t.Fatal(err)
		}
		toks[i] = tok
	}
	c := w.g.Kernel().LabelScanCursor()
	defer c.Close()
	if len(toks) == 1 {
		c.InitLabel(ctx, snap, toks[0], from, to)
	} else {
		c.InitLabels(ctx, snap, toks, from, to)
	}
	if whole {
		c.ReadWhole()
	}
	var ids []uint64
	for (limit == 0 || len(ids) < limit) && c.Next() {
		if whole {
			if b, ok := c.PropBlock(); !ok || len(b) < 1200 {
				t.Fatalf("node %d: a property block of %d bytes, %t", c.ID(), len(b), ok)
			}
		}
		ids = append(ids, c.ID())
	}
	if err := c.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func hints(s pagecache.PrefetcherStats) uint64 { return s.Requests + s.DroppedQueueFull } //nolint:gocritic // hugeParam: a test helper for the result of Stats

// smallCache is a cache of 128 frames, about a tenth of the pages of manyNodes nodes.
const (
	smallCache = 2 << 20
	manyNodes  = 12000
)

// TestLabelScanReadsAhead_4227: over a cache of a tenth of the store, scans of one label and of a
// conjunction, whole or not and over ranges, return what they return without read-ahead, and the
// prefetcher reads pages for them.
func TestLabelScanReadsAhead_4227(t *testing.T) {
	testfw.Begin(t)
	w := openWide(t, smallCache, manyNodes)
	pf := w.g.Components().Prefetch
	src := aheadOf(w.g.Kernel())
	if !src.Crowded() {
		t.Fatal("the store fits in the cache: the test proves nothing")
	}
	mid := w.wide[len(w.wide)/2]
	cut := func(ids []uint64, from, to uint64) []uint64 {
		return slices.DeleteFunc(slices.Clone(ids), func(id uint64) bool { return id < from || (to != 0 && id >= to) })
	}
	for _, on := range []bool{false, true} {
		src.SwitchForTest(on, on)
		before := pf.Stats()
		for _, whole := range []bool{false, true} {
			for _, r := range [][2]uint64{{0, 0}, {0, mid}, {mid, 0}, {mid - 700, mid + 701}} {
				if got := w.scan(t, whole, 0, r[0], r[1], "Wide"); !slices.Equal(got, cut(w.wide, r[0], r[1])) {
					t.Fatalf("on %t, whole %t, range %v: %d ids of Wide, want %d", on, whole, r, len(got), len(cut(w.wide, r[0], r[1])))
				}
				if got := w.scan(t, whole, 0, r[0], r[1], "Third", "Wide"); !slices.Equal(got, cut(w.third, r[0], r[1])) {
					t.Fatalf("on %t, whole %t, range %v: %d ids of Third and Wide", on, whole, r, len(got))
				}
			}
		}
		if after := pf.Stats(); (hints(after) > hints(before)) != on || (after.Pages > before.Pages) != on {
			t.Errorf("read-ahead on %t: %d hints, %d pages read ahead", on, hints(after)-hints(before), after.Pages-before.Pages)
		}
	}
}

// TestLabelScanStopsReadAhead_4227: a scan that stops after a few nodes has hinted few pages.
func TestLabelScanStopsReadAhead_4227(t *testing.T) {
	testfw.Begin(t)
	w := openWide(t, smallCache, manyNodes)
	pf := w.g.Components().Prefetch
	for _, limit := range []int{1, 2, 5} {
		w.scan(t, true, 0, w.wide[len(w.wide)/2], 0, "Wide") // the first pages are absent now
		before := pf.Stats()
		w.scan(t, true, limit, 0, 0, "Wide")
		// The first node only shows that its pages are absent. After it, at most eight pages
		// are hinted beyond those that the scan has reached.
		most := uint64(0)
		if limit > 1 {
			most = uint64(8 + 2*limit)
		}
		if n := hints(pf.Stats()) - hints(before); n > most {
			t.Errorf("a scan of %d nodes hinted %d pages", limit, n)
		}
	}
}

// TestLabelScanLeavesTheCache_4227: a label scan of ten times the cache leaves the pages of
// another working set resident, as a scan of all nodes does.
func TestLabelScanLeavesTheCache_4227(t *testing.T) {
	testfw.Begin(t)
	w := openWide(t, smallCache, manyNodes)
	pager := w.g.Components().Pager
	pc := w.g.Kernel().PropertyCursor()
	defer pc.Close()
	s := w.g.BeginRead()
	defer w.g.EndRead(s)
	snap := snapOf(t, w.g, s)
	readHot := func() uint64 {
		before := pager.Stats().Faults
		for range 8 {
			for _, id := range w.hot {
				if ok, err := pc.InitNode(t.Context(), snap, id); err != nil || !ok {
					t.Fatalf("node %d: %t, %v", id, ok, err)
				}
			}
		}
		return pager.Stats().Faults - before
	}
	evictions := func() uint64 { return w.g.Components().Evictor.Stats().Passes }
	// The load leaves pages that count as often used as the hot ones. The evictor takes frames in passes, one for
	// some scans; the first passes make the others cold.
	for start := evictions(); evictions() < start+2; {
		readHot()
		scanIDs(t, w.g, snap, 0, 0)
	}
	for _, scan := range []struct {
		name string
		run  func()
	}{
		{"all nodes", func() { scanIDs(t, w.g, snap, 0, 0) }},
		{"label", func() { w.scan(t, false, 0, 0, 0, "Wide") }},
		{"label, whole", func() { w.scan(t, true, 0, 0, 0, "Wide") }},
	} {
		// Until the evictor has made a pass: a scan that needs none shows nothing.
		for start, more := evictions(), true; more; {
			readHot()
			scan.run()
			if n := readHot(); n != 0 {
				t.Errorf("after a scan (%s), %d pages of the other nodes were read again", scan.name, n)
			}
			more = evictions() == start && !t.Failed()
		}
	}
}

// TestNoReadAheadInMemory_4227: a store that fits in its cache hints nothing, and its pages stay.
func TestNoReadAheadInMemory_4227(t *testing.T) {
	testfw.Begin(t)
	w := openWide(t, 64<<20, 3000)
	pf, pager := w.g.Components().Prefetch, w.g.Components().Pager
	faults := pager.Stats().Faults
	// The first scan reads the page of the relationships, of which there are none. No page is read again.
	const most = 1
	for range 3 {
		if got := w.scan(t, false, 0, 0, 0, "Wide"); !slices.Equal(got, w.wide) {
			t.Fatalf("%d ids, want %d", len(got), len(w.wide))
		}
		s := w.g.BeginRead()
		scanIDs(t, w.g, snapOf(t, w.g, s), 0, 0)
		w.g.EndRead(s)
	}
	if n := hints(pf.Stats()); n != 0 {
		t.Errorf("%d hints over a store that fits in the cache", n)
	}
	if n := pager.Stats().Faults - faults; n > most {
		t.Errorf("%d page faults over a store that fits in the cache", n)
	}
}
