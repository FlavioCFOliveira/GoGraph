package cacheconf

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Workload sizes of the short layer; testfw.AtLeast scales them with the
// multiplier.
const (
	scriptOps      = 300
	minWriteBacks  = 1000
	exhaustBound   = 2 * time.Second
	prefetchPages  = 24
	concurrentOps  = 400
	concurrentPage = 24
	firstPage      = 2 // pages 0 and 1 are the file header and meta page
	writeAheadLog  = 1 << 17
)

// Run runs the page-cache contract rows over the caches newCache builds.
// It must be called on the test goroutine.
func Run(t *testing.T, newCache Factory, caps Caps) {
	t.Helper()
	rows := []struct {
		name string
		fn   func(t *testing.T, env *testfw.Env, newCache Factory, caps Caps)
	}{
		{"model", runModel},
		{"write-back-on-eviction", runDirtyEviction},
		{"exhaustion", runExhaustion},
		{"random-victim", runRandomVictim},
		{"prefetch", runPrefetch},
		{"write-ahead", runWriteAhead},
		{"concurrent", runConcurrent},
		{"racing-write-backs", runRacingWriteBacks},
		{"validate", runValidate},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			env := testfw.Begin(t)
			row.fn(t, env, newCache, caps)
		})
	}
}

// opKind is one script operation.
type opKind uint8

const (
	opWrite opKind = iota
	opRead
	opPin
	opUnpin
	opWriteBack
	opFlush
)

func (k opKind) String() string {
	return [...]string{"write", "read", "pin", "unpin", "writeback", "flush"}[k]
}

// op is one step of a seeded script. seed fills a write's body; pick selects
// a pin to release or a frame to write back.
type op struct {
	kind opKind
	k    pagefile.FileKind
	page uint64
	seed uint64
	pick uint32
}

// genScript draws n operations over pages [firstPage, firstPage+pages) of
// both files.
func genScript(r *rand.Rand, n int, pages uint64) []op {
	s := make([]op, n)
	for i := range s {
		o := op{
			k:    testfw.Pick(r, kinds[:]),
			page: firstPage + r.Uint64N(pages),
			seed: r.Uint64(),
			pick: r.Uint32(),
		}
		switch x := r.IntN(100); {
		case x < 38:
			o.kind = opWrite
		case x < 75:
			o.kind = opRead
		case x < 84:
			o.kind = opPin
		case x < 93:
			o.kind = opUnpin
		case x < 99:
			o.kind = opWriteBack
		default:
			o.kind = opFlush
		}
		s[i] = o
	}
	return s
}

// bodyOf derives a write's body from its seed.
func bodyOf(seed uint64) [bodyWords]uint64 {
	var b [bodyWords]uint64
	r := rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15)) //nolint:gosec // G404: seeded test data, reproducible by design; not a secret.
	for i := range b {
		b[i] = r.Uint64()
	}
	return b
}

// pinned is a pin the script holds.
type pinned struct {
	f uint32
	b pagecache.Binding
}

// runScript applies script to c, checking every read against m (which it
// updates on writes), and returns one hash per read of the observed page.
func runScript(t *testing.T, h *harness, c *Cache, script []op, m model, maxPins int) []uint64 {
	t.Helper()
	var hist history
	var pins []pinned
	var obs []uint64
	var dst [pageWords]uint64
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("cacheconf: "+format+"\n%s", append(args, &hist)...)
	}
	for i, o := range script {
		hist.add("#%d %s %s page %d", i, o.kind, o.k, o.page)
		switch o.kind {
		case opWrite:
			body := bodyOf(o.seed)
			lsn, err := write(h.ctx, c, h.gate, o.k, o.page, &body)
			if err != nil {
				fail("write: %v", err)
			}
			m[pageKey{o.k, o.page}] = pageImg{lsn: lsn, body: body}
		case opRead:
			if err := readPage(h.ctx, c, o.k, o.page, &dst); err != nil {
				fail("ReadPage(%s, %d): %v", o.k, o.page, err)
			}
			want, written := m[pageKey{o.k, o.page}]
			if d := diffPage(o.k, &dst, want, written); d != "" {
				fail("ReadPage(%s, %d): %s", o.k, o.page, d)
			}
			obs = append(obs, hashPage(&dst))
		case opPin:
			if len(pins) >= maxPins {
				continue
			}
			f, ok, err := pin(h.ctx, c, o.k, o.page)
			if err != nil {
				fail("pin: %v", err)
			}
			if ok {
				pins = append(pins, pinned{f, pagecache.MakeBinding(uint8(o.k), o.page)})
			}
		case opUnpin:
			if len(pins) == 0 {
				continue
			}
			j := int(o.pick) % len(pins)
			p := pins[j]
			if got := c.Frames.Binding(p.f); got != p.b || c.Frames.State(p.f).FrameState() != pagecache.FrameBound {
				fail("frame %d pinned for (file %d, page %d) now holds (file %d, page %d) in state %d: a pinned frame was evicted",
					p.f, p.b.File(), p.b.Page(), got.File(), got.Page(), c.Frames.State(p.f).FrameState())
			}
			c.Frames.Unpin(p.f)
			pins = slices.Delete(pins, j, j+1)
		case opWriteBack:
			f := o.pick % c.Frames.NumFrames()
			if err := c.Pager.WriteBack(h.ctx, f); err != nil {
				fail("WriteBack(frame %d): %v", f, err)
			}
		case opFlush:
			if err := flush(h.ctx, c); err != nil {
				fail("flush: %v", err)
			}
		}
	}
	for _, p := range pins {
		if got := c.Frames.Binding(p.f); got != p.b {
			fail("frame %d pinned for page %d was evicted (now page %d)", p.f, p.b.Page(), got.Page())
		}
		c.Frames.Unpin(p.f)
	}
	if n := c.Frames.Census().Pinned; n != 0 {
		fail("%d frames pinned after every pin was released", n)
	}
	return obs
}

// hashPage hashes a page image with its checksum field masked.
func hashPage(w *[pageWords]uint64) uint64 {
	hs := fnv.New64a()
	var b [8]byte
	for i, x := range w {
		if i == 1 {
			x >>= 32
		}
		binary.LittleEndian.PutUint64(b[:], x)
		_, _ = hs.Write(b[:]) // hash.Hash.Write never returns an error
	}
	return hs.Sum64()
}

// finish flushes c and compares the file bytes with m.
func finish(t *testing.T, h *harness, c *Cache, m model) {
	t.Helper()
	if err := flush(h.ctx, c); err != nil {
		t.Fatalf("cacheconf: final flush: %v", err)
	}
	if err := h.checkFiles(m); err != nil {
		t.Fatalf("cacheconf: after the final flush: %v", err)
	}
}

// runModel is the random-sequence row against the byte model.
func runModel(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	cfg := drawConfig(r, 1, 48)
	h := newHarness(t, env, newCache, 0)
	c := h.open(cfg)
	pages := min(uint64(cfg.Frames)*3+4, 64)
	m := model{}
	runScript(t, h, c, genScript(r, testfw.AtLeast(r, scriptOps), pages), m, (int(cfg.Frames)-1)/2)
	finish(t, h, c, m)
}

// runDirtyEviction writes four times as many pages as the cache holds,
// without explicit write-back, then reads every one back.
func runDirtyEviction(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	cfg := drawConfig(r, 1, 6)
	h := newHarness(t, env, newCache, 0)
	c := h.open(cfg)
	m := model{}
	n := 4 * int(cfg.Frames)
	for i := range n {
		k := kinds[i%len(kinds)]
		p := firstPage + uint64(i/len(kinds))
		body := bodyOf(r.Uint64())
		lsn, err := write(h.ctx, c, h.gate, k, p, &body)
		if err != nil {
			t.Fatalf("cacheconf: write: %v", err)
		}
		m[pageKey{k, p}] = pageImg{lsn: lsn, body: body}
	}
	var dst [pageWords]uint64
	for key, want := range m {
		if err := readPage(h.ctx, c, key.k, key.p, &dst); err != nil {
			t.Fatalf("cacheconf: ReadPage(%s, %d): %v", key.k, key.p, err)
		}
		if d := diffPage(key.k, &dst, want, true); d != "" {
			t.Fatalf("cacheconf: ReadPage(%s, %d) after eviction pressure: %s", key.k, key.p, d)
		}
	}
	if st := c.Pager.Stats(); st.PagesWritten == 0 {
		t.Fatalf("cacheconf: %d dirty pages over %d frames and no page written back (stats %+v)", n, cfg.Frames, st)
	}
	finish(t, h, c, m)
}

// runExhaustion pins every frame and requires the next fault to fail with
// ErrCacheExhausted within exhaustBound.
func runExhaustion(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	cfg := drawConfig(r, 1, 8)
	h := newHarness(t, env, newCache, 0)
	c := h.open(cfg)
	k := kinds[0]
	var pins []uint32
	page := uint64(firstPage)
	for ; c.Frames.Census().Pinned < int64(c.Frames.NumFrames()); page++ {
		if page > firstPage+uint64(16*cfg.Frames)+64 {
			t.Fatalf("cacheconf: could not pin all %d frames (pinned %d)", cfg.Frames, c.Frames.Census().Pinned)
		}
		f, ok, err := pin(h.ctx, c, k, page)
		if err != nil {
			t.Fatalf("cacheconf: pin: %v", err)
		}
		if ok {
			pins = append(pins, f)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), exhaustBound)
	defer cancel()
	start := time.Now()
	_, err := c.Pager.Fault(ctx, k, page+1)
	elapsed := time.Since(start)
	if !errors.Is(err, pagecache.ErrCacheExhausted) {
		t.Fatalf("cacheconf: Fault with all %d frames pinned: error %v after %v, want pagecache.ErrCacheExhausted", cfg.Frames, err, elapsed)
	}
	if elapsed >= exhaustBound {
		t.Fatalf("cacheconf: ErrCacheExhausted after %v, want under %v", elapsed, exhaustBound)
	}
	env.Logf("exhaustion reported after %v", elapsed)
	for _, f := range pins {
		c.Frames.Unpin(f)
	}
	if _, err := c.Pager.Fault(h.ctx, k, page+1); err != nil {
		t.Fatalf("cacheconf: Fault after every pin was released: %v", err)
	}
}

// runRandomVictim runs one script under CLOCK and under a random victim
// choice and requires identical observations.
func runRandomVictim(t *testing.T, env *testfw.Env, newCache Factory, caps Caps) {
	if !caps.RandomVictim {
		t.Log("cacheconf: random-victim not claimed (Caps.RandomVictim); row not applicable")
		return
	}
	r := env.Rand()
	cfg := drawConfig(r, 1, 16)
	pages := uint64(cfg.Frames)*3 + 4
	script := genScript(r, testfw.AtLeast(r, scriptOps), pages)
	maxPins := (int(cfg.Frames) - 1) / 2

	h1 := newHarness(t, env, newCache, 0)
	c1 := h1.open(cfg)
	m1 := model{}
	obs1 := runScript(t, h1, c1, script, m1, maxPins)
	finish(t, h1, c1, m1)

	var mu sync.Mutex
	pr := env.Fork()
	var picks atomic.Int64
	cfg2 := cfg
	cfg2.VictimPick = func(cand []uint32) uint32 {
		picks.Add(1)
		mu.Lock()
		defer mu.Unlock()
		return cand[pr.IntN(len(cand))]
	}
	h2 := newHarness(t, env, newCache, 0)
	c2 := h2.open(cfg2)
	m2 := model{}
	obs2 := runScript(t, h2, c2, script, m2, maxPins)
	finish(t, h2, c2, m2)

	if picks.Load() == 0 && pages > uint64(cfg.Frames) {
		t.Fatalf("cacheconf: Caps.RandomVictim claimed but the victim hook was never consulted (%d pages over %d frames)", pages, cfg.Frames)
	}
	if !slices.Equal(obs1, obs2) {
		i := 0
		for i < min(len(obs1), len(obs2)) && obs1[i] == obs2[i] {
			i++
		}
		t.Fatalf("cacheconf: the random victim policy observed different pages from CLOCK: first difference at read %d of %d/%d", i, len(obs1), len(obs2))
	}
	env.Logf("random victim: %d picks", picks.Load())
}

// runPrefetch writes pages, then reads them back through a BulkRead ring of a
// cold cache after one prefetch hint per page.
func runPrefetch(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	h := newHarness(t, env, newCache, 0)
	warm := h.open(drawConfig(r, 1, 16))
	m := model{}
	k := testfw.Pick(r, kinds[:])
	for i := range prefetchPages {
		p := firstPage + uint64(i)
		body := bodyOf(r.Uint64())
		lsn, err := write(h.ctx, warm, h.gate, k, p, &body)
		if err != nil {
			t.Fatalf("cacheconf: write: %v", err)
		}
		m[pageKey{k, p}] = pageImg{lsn: lsn, body: body}
	}
	if err := flush(h.ctx, warm); err != nil {
		t.Fatalf("cacheconf: flush: %v", err)
	}
	cfg := Config{Frames: 64, Prefetch: true, PrefetchWorkers: testfw.IntBetween(r, 1, pagecache.MaxPrefetchWorkers),
		WriteBackWorkers: r.IntN(pagecache.MaxWriteBackWorkers + 1), MaxConcurrentIO: testfw.Pick(r, []int{0, 2, 8})}
	cold := h.open(cfg)
	ring, err := pagecache.NewRing(&pagecache.RingConfig{Pager: cold.Pager, Evictor: cold.Evictor, Strategy: pagecache.BulkRead, Prefetcher: cold.Prefetcher})
	if err != nil {
		t.Fatalf("cacheconf: NewRing: %v", err)
	}
	defer ring.Close()
	processed := func(s pagecache.PrefetcherStats) uint64 {
		return s.Pages + s.Resident + s.DroppedNoFrame + s.DroppedNoIO + s.DroppedQueueFull + s.Errors
	}
	var dst [pageWords]uint64
	for i := range prefetchPages {
		p := firstPage + uint64(i)
		before := processed(cold.Prefetcher.Stats())
		if ring.Prefetch(k, p, 1) {
			deadline := time.Now().Add(opTimeout)
			for processed(cold.Prefetcher.Stats()) == before {
				if time.Now().After(deadline) {
					t.Fatalf("cacheconf: prefetch hint for page %d never processed (stats %+v)", p, cold.Prefetcher.Stats())
				}
				time.Sleep(100 * time.Microsecond)
			}
		}
		if _, err := ring.Fault(h.ctx, k, p); err != nil {
			t.Fatalf("cacheconf: Ring.Fault(%s, %d): %v", k, p, err)
		}
		if err := readPage(h.ctx, cold, k, p, &dst); err != nil {
			t.Fatalf("cacheconf: ReadPage(%s, %d): %v", k, p, err)
		}
		if d := diffPage(k, &dst, m[pageKey{k, p}], true); d != "" {
			t.Fatalf("cacheconf: page %d of %s read after prefetch: %s (prefetch stats %+v)", p, k, d, cold.Prefetcher.Stats())
		}
	}
	if st := cold.Prefetcher.Stats(); st.Pages == 0 {
		t.Fatalf("cacheconf: no page was read by the prefetcher over %d hints (stats %+v)", prefetchPages, st)
	}
}

// runWriteAhead drives at least minWriteBacks page write-backs and checks the
// WAL-before-data rule on each, then the faultfs ordered log.
func runWriteAhead(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	cfg := drawConfig(r, 2, 8)
	h := newHarness(t, env, newCache, writeAheadLog)
	c := h.open(cfg)
	m := model{}
	const pages = 32
	for ops := 0; h.probe.checked.Load() < minWriteBacks; ops++ {
		if ops > 40*minWriteBacks {
			t.Fatalf("cacheconf: only %d write-backs after %d operations", h.probe.checked.Load(), ops)
		}
		k := testfw.Pick(r, kinds[:])
		p := firstPage + r.Uint64N(pages)
		body := bodyOf(r.Uint64())
		lsn, err := write(h.ctx, c, h.gate, k, p, &body)
		if err != nil {
			t.Fatalf("cacheconf: write: %v", err)
		}
		m[pageKey{k, p}] = pageImg{lsn: lsn, body: body}
		if r.IntN(2) == 0 {
			if err := c.Pager.WriteBack(h.ctx, r.Uint32N(c.Frames.NumFrames())); err != nil {
				t.Fatalf("cacheconf: WriteBack: %v", err)
			}
		}
	}
	finish(t, h, c, m)
	checked := h.probe.checked.Load()
	if n, msg := h.probe.violation(); n > 0 {
		t.Fatalf("%s (%d of %d write-backs)", msg, n, checked)
	}
	log := h.ctl.Log()
	if len(log) >= writeAheadLog {
		t.Fatalf("cacheconf: the faultfs log overflowed (%d operations); raise writeAheadLog", len(log))
	}
	walSyncs, dataWrites := 0, 0
	for _, o := range log {
		switch {
		case o.Kind == faultfs.KindSync && o.Path == "wal/gate.log":
			walSyncs++
		case o.Kind == faultfs.KindWrite && o.Path != "wal/gate.log":
			dataWrites++
			if walSyncs == 0 {
				t.Fatalf("cacheconf: data-page write %v precedes every WAL fsync in the ordered log", o)
			}
		}
	}
	t.Logf("cacheconf: write-ahead rule checked on %d page write-backs (%d in the faultfs log, %d WAL fsyncs; %v)", checked, dataWrites, walSyncs, cfg)
}

// mix is the check word stored beside a concurrent page's counter.
func mix(k pagefile.FileKind, p, n uint64) uint64 {
	return (n+1)*0x9E3779B97F4A7C15 ^ uint64(k)<<56 ^ p
}

// runConcurrent drives overlapping pages from several goroutines: each
// increment is a latched read-modify-write of a counter, each read checks
// that the page is not torn, and no increment may be lost.
func runConcurrent(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	cfg := drawConfig(r, 12, 24)
	h := newHarness(t, env, newCache, 0)
	dr := env.Fork()
	var dmu sync.Mutex
	h.gate.delay = func() {
		dmu.Lock()
		d := time.Duration(0)
		if dr.IntN(8) == 0 {
			d = time.Duration(dr.IntN(200)) * time.Microsecond
		}
		dmu.Unlock()
		if d > 0 {
			time.Sleep(d)
		}
	}
	c := h.open(cfg)
	var counts [len(kinds) * concurrentPage]atomic.Uint64
	keyOf := func(i int) (pagefile.FileKind, uint64) {
		return kinds[i%len(kinds)], firstPage + uint64(i/len(kinds)) //nolint:gosec // G115: i indexes counts, non-negative.
	}
	worker := func(ctx context.Context, g *stress.Goroutine) error {
		var dst [pageWords]uint64
		for range g.Ops {
			if g.Stopped() {
				return nil
			}
			i := g.Rand.IntN(len(counts))
			k, p := keyOf(i)
			switch x := g.Rand.IntN(10); {
			case x < 5:
				var f uint32
				err := retryExhausted(func() error {
					var err error
					f, err = c.Pager.LatchExclusive(ctx, k, p)
					return err
				})
				if err != nil {
					return fmt.Errorf("LatchExclusive(%s, %d): %w", k, p, err)
				}
				var w [2]uint64
				c.Arena.CopyWords(f, bodyFirst, w[:])
				if (w[0] != 0 || w[1] != 0) && w[1] != mix(k, p, w[0]) {
					c.Frames.ExclusiveRelease(f)
					return fmt.Errorf("%s page %d under X: counter %d with check %#x, want %#x", k, p, w[0], w[1], mix(k, p, w[0]))
				}
				c.Frames.MarkDirty(f, h.gate.insertPos())
				lsn := h.gate.append()
				hdr := pagefile.PageHeader{LSN: lsn, Type: pageType(k), FormatVersion: pagefile.PageFormatVersion}.Words()
				c.Arena.StoreWords(f, 0, hdr[:])
				c.Arena.StoreWords(f, bodyFirst, []uint64{w[0] + 1, mix(k, p, w[0]+1)})
				c.Frames.ExclusiveRelease(f)
				counts[i].Add(1)
			case x < 8:
				if err := readPage(ctx, c, k, p, &dst); err != nil {
					return fmt.Errorf("ReadPage(%s, %d): %w", k, p, err)
				}
				n, chk := dst[bodyFirst], dst[bodyFirst+1]
				if (n != 0 || chk != 0) && chk != mix(k, p, n) {
					return fmt.Errorf("ReadPage(%s, %d): torn page: counter %d with check %#x", k, p, n, chk)
				}
			case x < 9:
				f, ok, err := pin(ctx, c, k, p)
				if err != nil {
					return err
				}
				if ok {
					if got := c.Frames.Binding(f); got != pagecache.MakeBinding(uint8(k), p) {
						c.Frames.Unpin(f)
						return fmt.Errorf("pinned frame %d of %s page %d rebound to page %d", f, k, p, got.Page())
					}
					c.Frames.Unpin(f)
				}
			default:
				if err := c.Pager.WriteBack(ctx, g.Rand.Uint32N(c.Frames.NumFrames())); err != nil {
					return fmt.Errorf("WriteBack: %w", err)
				}
			}
		}
		return nil
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(r, concurrentOps), Levels: stress.Levels(env)})
	m := model{}
	var dst [pageWords]uint64
	for i := range counts {
		k, p := keyOf(i)
		if err := readPage(h.ctx, c, k, p, &dst); err != nil {
			t.Fatalf("cacheconf: ReadPage(%s, %d): %v", k, p, err)
		}
		want := counts[i].Load()
		if dst[bodyFirst] != want {
			t.Fatalf("cacheconf: %s page %d counter %d, want %d increments: an update was lost", k, p, dst[bodyFirst], want)
		}
		if want > 0 {
			var img pageImg
			img.lsn = dst[0]
			img.body[0], img.body[1] = want, mix(k, p, want)
			m[pageKey{k, p}] = img
		}
	}
	finish(t, h, c, m)
}

// runValidate checks the optimistic-version semantics of FrameTable.Validate
// on a resident page.
func runValidate(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	r := env.Rand()
	h := newHarness(t, env, newCache, 0)
	c := h.open(drawConfig(r, 2, 8))
	k := testfw.Pick(r, kinds[:])
	p := firstPage + r.Uint64N(8)
	body := bodyOf(r.Uint64())
	if _, err := write(h.ctx, c, h.gate, k, p, &body); err != nil {
		t.Fatalf("cacheconf: write: %v", err)
	}
	b := pagecache.MakeBinding(uint8(k), p)
	f, ok, err := pin(h.ctx, c, k, p)
	if err != nil || !ok {
		t.Fatalf("cacheconf: pin: ok=%v err=%v", ok, err)
	}
	defer c.Frames.Unpin(f)
	v, ok := c.Frames.OptimisticBegin(f, b)
	if !ok {
		t.Fatalf("cacheconf: OptimisticBegin on a pinned, bound, unlatched frame failed")
	}
	if other := pagecache.MakeBinding(uint8(k), p+1000); func() bool { _, ok := c.Frames.OptimisticBegin(f, other); return ok }() {
		t.Fatalf("cacheconf: OptimisticBegin accepted frame %d for a page it does not hold", f)
	}
	// Metadata changes that must not invalidate a reader.
	if !c.Frames.Pin(f) {
		t.Fatalf("cacheconf: second pin refused")
	}
	c.Frames.Unpin(f)
	c.Frames.Touch(f)
	if err := c.Frames.SharedAcquire(h.ctx, f); err != nil {
		t.Fatalf("cacheconf: SharedAcquire: %v", err)
	}
	if !c.Frames.Validate(f, v) {
		c.Frames.SharedRelease(f)
		t.Fatalf("cacheconf: Validate refused across a pin, a touch and a shared latch")
	}
	c.Frames.SharedRelease(f)
	if !c.Frames.Validate(f, v) {
		t.Fatalf("cacheconf: Validate refused after the shared latch was released")
	}
	// An exclusive latch invalidates while held and after release.
	if err := c.Frames.ExclusiveAcquire(h.ctx, f); err != nil {
		t.Fatalf("cacheconf: ExclusiveAcquire: %v", err)
	}
	held := c.Frames.Validate(f, v)
	c.Frames.ExclusiveRelease(f)
	if held {
		t.Fatalf("cacheconf: Validate accepted a section while the exclusive latch was held")
	}
	if c.Frames.Validate(f, v) {
		t.Fatalf("cacheconf: Validate accepted a section across an exclusive latch")
	}
	v2, ok := c.Frames.OptimisticBegin(f, b)
	if !ok || !c.Frames.Validate(f, v2) {
		t.Fatalf("cacheconf: a fresh optimistic section after the release does not validate")
	}
}

// runRacingWriteBacks runs two write-backs of one frame with a change
// between their copies: the first copies version 1 and waits for the WAL, the
// page is changed to version 2, the second writes version 2 and cleans the
// frame, then the first completes. A clean frame must match its file page
// (storage format §15.1: DIRTY is cleared only if the page did not change
// since the copy that reached the disk), so the file must hold version 2
// unless the frame is still dirty.
func runRacingWriteBacks(t *testing.T, env *testfw.Env, newCache Factory, _ Caps) {
	testfw.AwaitsFix(t, "rmp #3729: Pager.WriteBack lets a stale concurrent write-back overwrite a newer page after the frame was cleaned (fix task to be opened)")
	r := env.Rand()
	h := newHarness(t, env, newCache, 0)
	c := h.open(Config{Frames: 8, Reserve: 1, WriteBackWorkers: 1})
	k := testfw.Pick(r, kinds[:])
	p := firstPage + r.Uint64N(8)
	b1 := bodyOf(r.Uint64())
	if _, err := write(h.ctx, c, h.gate, k, p, &b1); err != nil {
		t.Fatalf("cacheconf: write version 1: %v", err)
	}
	f, ok, err := pin(h.ctx, c, k, p)
	if err != nil || !ok {
		t.Fatalf("cacheconf: pin: ok=%v err=%v", ok, err)
	}
	defer c.Frames.Unpin(f)
	sp := &stallPoint{entered: make(chan struct{}), release: make(chan struct{})}
	h.gate.stall.Store(sp)
	first := make(chan error, 1)
	go func() { first <- c.Pager.WriteBack(h.ctx, f) }()
	select {
	case <-sp.entered:
	case <-time.After(opTimeout):
		close(sp.release)
		t.Fatalf("cacheconf: the first write-back never reached the WAL gate")
	}
	b2 := bodyOf(r.Uint64())
	l2, err := write(h.ctx, c, h.gate, k, p, &b2)
	if err != nil {
		close(sp.release)
		t.Fatalf("cacheconf: write version 2: %v", err)
	}
	if err := c.Pager.WriteBack(h.ctx, f); err != nil {
		close(sp.release)
		t.Fatalf("cacheconf: second write-back: %v", err)
	}
	close(sp.release)
	if err := <-first; err != nil {
		t.Fatalf("cacheconf: first write-back: %v", err)
	}
	dirty := c.Frames.State(f).Dirty()
	if !dirty {
		for _, kk := range kinds {
			if err := c.Pager.SyncFile(kk); err != nil {
				t.Fatalf("cacheconf: SyncFile: %v", err)
			}
		}
		if err := h.checkFiles(model{{k, p}: {lsn: l2, body: b2}}); err != nil {
			t.Fatalf("cacheconf: two concurrent write-backs of one frame left the frame clean and the file stale (a later eviction loses version 2, LSN %d): %v", l2, err)
		}
	}
	finish(t, h, c, model{{k, p}: {lsn: l2, body: b2}})
}
